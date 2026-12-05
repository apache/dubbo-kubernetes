// Licensed to the Apache Software Foundation (ASF) under one or more
// contributor license agreements.  See the NOTICE file distributed with
// this work for additional information regarding copyright ownership.
// The ASF licenses this file to You under the Apache License, Version 2.0
// (the "License"); you may not use this file except in compliance with
// the License.  You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tracing

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestTraceParentRoundTrip(t *testing.T) {
	raw := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	sc, ok := ParseTraceParent(raw)
	if !ok {
		t.Fatalf("ParseTraceParent(%q) failed", raw)
	}
	if !sc.Sampled {
		t.Fatalf("expected sampled=true")
	}
	if got := sc.FormatTraceParent(); got != raw {
		t.Fatalf("FormatTraceParent() = %q, want %q", got, raw)
	}
	if _, ok := ParseTraceParent("invalid"); ok {
		t.Fatalf("expected invalid traceparent to fail")
	}
}

func TestProviderSpanPropagationAndInterceptors(t *testing.T) {
	exp := NewInMemoryExporter()
	tp, err := NewProvider(Config{
		Enabled:       true,
		ServiceName:   "dubbod",
		SamplingRate:  1.0,
		BatchSize:     1,
		FlushInterval: 20 * time.Millisecond,
	}, exp)
	if err != nil {
		t.Fatalf("NewProvider() failed: %v", err)
	}
	prev := Global()
	SetGlobal(tp)
	defer SetGlobal(prev)

	parentHeader := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	inCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(TraceParentHeader, parentHeader))

	interceptor := UnaryServerInterceptor()
	_, err = interceptor(inCtx, "req", &grpc.UnaryServerInfo{FullMethod: "/dubbo.v1.CA/CreateCertificate"}, func(ctx context.Context, req any) (any, error) {
		_, child := StartSpan(ctx, "ca.sign")
		child.SetAttribute("ca.signer", "default")
		child.End()
		return "ok", nil
	})
	if err != nil {
		t.Fatalf("unary interceptor returned error: %v", err)
	}

	_, err = interceptor(context.Background(), "req", &grpc.UnaryServerInfo{FullMethod: "/dubbo.v1.CA/Fail"}, func(ctx context.Context, req any) (any, error) {
		return nil, errors.New("boom")
	})
	if err == nil {
		t.Fatalf("expected error from failing handler")
	}

	if err := tp.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() failed: %v", err)
	}

	spans := exp.Spans()
	if len(spans) != 3 {
		t.Fatalf("exported spans = %d, want 3", len(spans))
	}
	var sawChild, sawError bool
	for _, sp := range spans {
		if sp.Name == "ca.sign" {
			sawChild = true
			if len(sp.ParentSpanId) != 8 {
				t.Fatalf("expected parent span id on child span")
			}
		}
		if sp.Name == "/dubbo.v1.CA/Fail" && sp.Status.GetCode() == tracepb.Status_STATUS_CODE_ERROR {
			sawError = true
		}
	}
	if !sawChild || !sawError {
		t.Fatalf("missing expected spans: sawChild=%v sawError=%v", sawChild, sawError)
	}
}

type mockOTLPTraceServer struct {
	coltracepb.UnimplementedTraceServiceServer
	mu       sync.Mutex
	requests []*coltracepb.ExportTraceServiceRequest
}

func (m *mockOTLPTraceServer) Export(_ context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	m.mu.Unlock()
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

func TestOTLPGRPCExporterEndToEnd(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	mock := &mockOTLPTraceServer{}
	coltracepb.RegisterTraceServiceServer(srv, mock)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	tp, err := NewProvider(Config{
		Enabled:        true,
		ServiceName:    "dubbod",
		ServiceVersion: "0.5.0",
		OTLPEndpoint:   lis.Addr().String(),
		Insecure:       true,
		SamplingRate:   1.0,
		BatchSize:      1,
		FlushInterval:  20 * time.Millisecond,
	}, nil)
	if err != nil {
		t.Fatalf("NewProvider() failed: %v", err)
	}

	_, span := tp.StartSpan(context.Background(), "xds.push")
	span.SetAttribute("xds.type_url", "type.googleapis.com/listener.v1.Listener")
	span.End()

	if err := tp.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() failed: %v", err)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.requests) == 0 {
		t.Fatalf("expected OTLP ExportTraceServiceRequest to reach mock collector")
	}
	rs := mock.requests[0].GetResourceSpans()
	if len(rs) != 1 || len(rs[0].GetScopeSpans()) != 1 || len(rs[0].GetScopeSpans()[0].GetSpans()) != 1 {
		t.Fatalf("unexpected OTLP payload structure: %+v", rs)
	}
	if got := rs[0].GetScopeSpans()[0].GetSpans()[0].GetName(); got != "xds.push" {
		t.Fatalf("exported span name = %q, want xds.push", got)
	}
}
