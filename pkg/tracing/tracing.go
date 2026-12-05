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
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apache/dubbo-kubernetes/pkg/log"
	"github.com/apache/dubbo-kubernetes/pkg/monitoring"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	TraceParentHeader = "traceparent"
	defaultBatchSize  = 128
	defaultQueueSize  = 2048
	defaultFlushEvery = 5 * time.Second
)

var (
	spansCreatedTotal = monitoring.NewSum(
		"dubbod_tracing_spans_created_total",
		"Total number of sampled tracing spans created by dubbod.",
	)
	spansExportedTotal = monitoring.NewSum(
		"dubbod_tracing_spans_exported_total",
		"Total number of tracing spans exported via OTLP.",
	)
	spansDroppedTotal = monitoring.NewSum(
		"dubbod_tracing_spans_dropped_total",
		"Total number of tracing spans dropped due to queue pressure or export errors.",
	)
)

type Config struct {
	Enabled        bool
	ServiceName    string
	ServiceVersion string
	OTLPEndpoint   string
	Insecure       bool
	SamplingRate   float64
	BatchSize      int
	QueueSize      int
	FlushInterval  time.Duration
	Attributes     map[string]string
}

type SpanContext struct {
	TraceID [16]byte
	SpanID  [8]byte
	Sampled bool
}

func (sc SpanContext) IsValid() bool {
	return !isZeroBytes(sc.TraceID[:]) && !isZeroBytes(sc.SpanID[:])
}

func (sc SpanContext) TraceIDHex() string {
	return hex.EncodeToString(sc.TraceID[:])
}

func (sc SpanContext) SpanIDHex() string {
	return hex.EncodeToString(sc.SpanID[:])
}

func (sc SpanContext) FormatTraceParent() string {
	flag := "00"
	if sc.Sampled {
		flag = "01"
	}
	return fmt.Sprintf("00-%s-%s-%s", sc.TraceIDHex(), sc.SpanIDHex(), flag)
}

func ParseTraceParent(raw string) (SpanContext, bool) {
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) != 4 || parts[0] != "00" || len(parts[1]) != 32 || len(parts[2]) != 16 || len(parts[3]) != 2 {
		return SpanContext{}, false
	}
	tid, err := hex.DecodeString(parts[1])
	if err != nil || len(tid) != 16 || isZeroBytes(tid) {
		return SpanContext{}, false
	}
	sid, err := hex.DecodeString(parts[2])
	if err != nil || len(sid) != 8 || isZeroBytes(sid) {
		return SpanContext{}, false
	}
	flags, err := hex.DecodeString(parts[3])
	if err != nil || len(flags) != 1 {
		return SpanContext{}, false
	}
	var sc SpanContext
	copy(sc.TraceID[:], tid)
	copy(sc.SpanID[:], sid)
	sc.Sampled = (flags[0] & 0x01) == 1
	return sc, true
}

type Exporter interface {
	ExportSpans(ctx context.Context, resource *resourcepb.Resource, spans []*tracepb.Span) error
	Shutdown(ctx context.Context) error
}

type OTLPGRPCExporter struct {
	conn   *grpc.ClientConn
	client coltracepb.TraceServiceClient
}

func NewOTLPGRPCExporter(endpoint string, useInsecure bool) (*OTLPGRPCExporter, error) {
	target := strings.TrimSpace(endpoint)
	target = strings.TrimPrefix(target, "http://")
	target = strings.TrimPrefix(target, "https://")
	if target == "" {
		return nil, fmt.Errorf("empty OTLP endpoint")
	}
	var opts []grpc.DialOption
	if useInsecure {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("create OTLP gRPC client for %q: %w", target, err)
	}
	return &OTLPGRPCExporter{
		conn:   conn,
		client: coltracepb.NewTraceServiceClient(conn),
	}, nil
}

func (e *OTLPGRPCExporter) ExportSpans(ctx context.Context, resource *resourcepb.Resource, spans []*tracepb.Span) error {
	if len(spans) == 0 {
		return nil
	}
	req := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: resource,
			ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: &commonpb.InstrumentationScope{
					Name: "github.com/apache/dubbo-kubernetes/pkg/tracing",
				},
				Spans: spans,
			}},
		}},
	}
	_, err := e.client.Export(ctx, req)
	return err
}

func (e *OTLPGRPCExporter) Shutdown(ctx context.Context) error {
	if e.conn != nil {
		return e.conn.Close()
	}
	return nil
}

type InMemoryExporter struct {
	mu    sync.Mutex
	spans []*tracepb.Span
}

func NewInMemoryExporter() *InMemoryExporter {
	return &InMemoryExporter{}
}

func (e *InMemoryExporter) ExportSpans(_ context.Context, _ *resourcepb.Resource, spans []*tracepb.Span) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.spans = append(e.spans, spans...)
	return nil
}

func (e *InMemoryExporter) Shutdown(_ context.Context) error { return nil }

func (e *InMemoryExporter) Spans() []*tracepb.Span {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]*tracepb.Span, len(e.spans))
	copy(out, e.spans)
	return out
}

type Span struct {
	provider     *TracerProvider
	ctx          SpanContext
	parentSpanID [8]byte
	name         string
	kind         tracepb.Span_SpanKind
	startTime    time.Time
	mu           sync.Mutex
	attrs        map[string]string
	statusCode   tracepb.Status_StatusCode
	statusMsg    string
	ended        bool
}

func (s *Span) SpanContext() SpanContext {
	if s == nil {
		return SpanContext{}
	}
	return s.ctx
}

func (s *Span) SetAttribute(key, value string) {
	if s == nil || !s.ctx.Sampled || key == "" {
		return
	}
	s.mu.Lock()
	if s.attrs == nil {
		s.attrs = make(map[string]string)
	}
	s.attrs[key] = value
	s.mu.Unlock()
}

func (s *Span) RecordError(err error) {
	if s == nil || !s.ctx.Sampled || err == nil {
		return
	}
	s.mu.Lock()
	s.statusCode = tracepb.Status_STATUS_CODE_ERROR
	s.statusMsg = err.Error()
	if s.attrs == nil {
		s.attrs = make(map[string]string)
	}
	s.attrs["error.message"] = err.Error()
	s.mu.Unlock()
}

func (s *Span) End() {
	if s == nil || s.provider == nil || !s.ctx.Sampled {
		return
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	endTime := time.Now()
	attrs := make([]*commonpb.KeyValue, 0, len(s.attrs))
	for k, v := range s.attrs {
		attrs = append(attrs, stringKV(k, v))
	}
	pbSpan := &tracepb.Span{
		TraceId:           append([]byte(nil), s.ctx.TraceID[:]...),
		SpanId:            append([]byte(nil), s.ctx.SpanID[:]...),
		Name:              s.name,
		Kind:              s.kind,
		StartTimeUnixNano: uint64(s.startTime.UnixNano()),
		EndTimeUnixNano:   uint64(endTime.UnixNano()),
		Attributes:        attrs,
		Status: &tracepb.Status{
			Code:    s.statusCode,
			Message: s.statusMsg,
		},
	}
	if !isZeroBytes(s.parentSpanID[:]) {
		pbSpan.ParentSpanId = append([]byte(nil), s.parentSpanID[:]...)
	}
	s.mu.Unlock()
	s.provider.enqueue(pbSpan)
}

type TracerProvider struct {
	enabled      bool
	samplingRate float64
	batchSize    int
	flushEvery   time.Duration
	resource     *resourcepb.Resource
	exporter     Exporter
	queue        chan *tracepb.Span
	stopCh       chan struct{}
	doneCh       chan struct{}
	closed       atomic.Bool
}

var (
	globalMu       sync.RWMutex
	globalProvider = NewNoopProvider()
)

func Global() *TracerProvider {
	globalMu.RLock()
	defer globalMu.RUnlock()
	return globalProvider
}

func SetGlobal(tp *TracerProvider) {
	if tp == nil {
		tp = NewNoopProvider()
	}
	globalMu.Lock()
	globalProvider = tp
	globalMu.Unlock()
}

func NewNoopProvider() *TracerProvider {
	return &TracerProvider{enabled: false}
}

func NewProvider(cfg Config, exporter Exporter) (*TracerProvider, error) {
	if !cfg.Enabled {
		return NewNoopProvider(), nil
	}
	if exporter == nil {
		var err error
		exporter, err = NewOTLPGRPCExporter(cfg.OTLPEndpoint, cfg.Insecure)
		if err != nil {
			return nil, err
		}
	}
	serviceName := strings.TrimSpace(cfg.ServiceName)
	if serviceName == "" {
		serviceName = "dubbod"
	}
	rate := cfg.SamplingRate
	if math.IsNaN(rate) || rate < 0 {
		rate = 0
	} else if rate > 1 {
		rate = 1
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}
	queueSize := cfg.QueueSize
	if queueSize <= 0 {
		queueSize = defaultQueueSize
	}
	flushEvery := cfg.FlushInterval
	if flushEvery <= 0 {
		flushEvery = defaultFlushEvery
	}

	resAttrs := []*commonpb.KeyValue{
		stringKV("service.name", serviceName),
	}
	if cfg.ServiceVersion != "" {
		resAttrs = append(resAttrs, stringKV("service.version", cfg.ServiceVersion))
	}
	for k, v := range cfg.Attributes {
		resAttrs = append(resAttrs, stringKV(k, v))
	}

	tp := &TracerProvider{
		enabled:      true,
		samplingRate: rate,
		batchSize:    batchSize,
		flushEvery:   flushEvery,
		resource:     &resourcepb.Resource{Attributes: resAttrs},
		exporter:     exporter,
		queue:        make(chan *tracepb.Span, queueSize),
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	go tp.runExporterLoop()
	return tp, nil
}

func (tp *TracerProvider) Enabled() bool {
	return tp != nil && tp.enabled
}

func (tp *TracerProvider) StartSpan(ctx context.Context, name string, kind ...tracepb.Span_SpanKind) (context.Context, *Span) {
	if tp == nil || !tp.enabled {
		return ctx, &Span{}
	}
	spanKind := tracepb.Span_SPAN_KIND_INTERNAL
	if len(kind) > 0 {
		spanKind = kind[0]
	}
	var sc SpanContext
	var parentID [8]byte
	if parent, ok := SpanContextFromContext(ctx); ok && parent.IsValid() {
		sc.TraceID = parent.TraceID
		sc.SpanID = randomSpanID()
		sc.Sampled = parent.Sampled
		parentID = parent.SpanID
	} else {
		sc.TraceID = randomTraceID()
		sc.SpanID = randomSpanID()
		sc.Sampled = shouldSample(sc.TraceID, tp.samplingRate)
	}
	span := &Span{
		provider:     tp,
		ctx:          sc,
		parentSpanID: parentID,
		name:         name,
		kind:         spanKind,
		startTime:    time.Now(),
		statusCode:   tracepb.Status_STATUS_CODE_OK,
	}
	if sc.Sampled {
		spansCreatedTotal.Increment()
	}
	return ContextWithSpanContext(ctx, sc), span
}

func (tp *TracerProvider) enqueue(span *tracepb.Span) {
	if tp == nil || !tp.enabled || tp.closed.Load() {
		return
	}
	select {
	case tp.queue <- span:
	default:
		spansDroppedTotal.Increment()
	}
}

func (tp *TracerProvider) runExporterLoop() {
	defer close(tp.doneCh)
	ticker := time.NewTicker(tp.flushEvery)
	defer ticker.Stop()

	batch := make([]*tracepb.Span, 0, tp.batchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		exportCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := tp.exporter.ExportSpans(exportCtx, tp.resource, batch)
		cancel()
		if err != nil {
			spansDroppedTotal.Record(float64(len(batch)))
			log.Debugf("OTLP trace export failed (dropping %d spans): %v", len(batch), err)
		} else {
			spansExportedTotal.Record(float64(len(batch)))
		}
		batch = batch[:0]
	}

	for {
		select {
		case span := <-tp.queue:
			batch = append(batch, span)
			if len(batch) >= tp.batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-tp.stopCh:
			for {
				select {
				case span := <-tp.queue:
					batch = append(batch, span)
					if len(batch) >= tp.batchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

func (tp *TracerProvider) Shutdown(ctx context.Context) error {
	if tp == nil || !tp.enabled {
		return nil
	}
	if !tp.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(tp.stopCh)
	select {
	case <-tp.doneCh:
	case <-ctx.Done():
		return ctx.Err()
	}
	if tp.exporter != nil {
		return tp.exporter.Shutdown(ctx)
	}
	return nil
}

func StartSpan(ctx context.Context, name string, kind ...tracepb.Span_SpanKind) (context.Context, *Span) {
	return Global().StartSpan(ctx, name, kind...)
}

type spanContextKey struct{}

func ContextWithSpanContext(ctx context.Context, sc SpanContext) context.Context {
	return context.WithValue(ctx, spanContextKey{}, sc)
}

func SpanContextFromContext(ctx context.Context) (SpanContext, bool) {
	if ctx == nil {
		return SpanContext{}, false
	}
	sc, ok := ctx.Value(spanContextKey{}).(SpanContext)
	return sc, ok
}

func extractIncomingSpanContext(ctx context.Context) context.Context {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ctx
	}
	vals := md.Get(TraceParentHeader)
	if len(vals) == 0 {
		return ctx
	}
	if sc, valid := ParseTraceParent(vals[0]); valid {
		return ContextWithSpanContext(ctx, sc)
	}
	return ctx
}

func UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		tp := Global()
		if !tp.Enabled() {
			return handler(ctx, req)
		}
		ctx = extractIncomingSpanContext(ctx)
		ctx, span := tp.StartSpan(ctx, info.FullMethod, tracepb.Span_SPAN_KIND_SERVER)
		span.SetAttribute("rpc.system", "grpc")
		span.SetAttribute("rpc.method", info.FullMethod)
		resp, err := handler(ctx, req)
		if err != nil {
			span.RecordError(err)
			span.SetAttribute("rpc.grpc.status_code", status.Code(err).String())
		} else {
			span.SetAttribute("rpc.grpc.status_code", codes.OK.String())
		}
		span.End()
		return resp, err
	}
}

type wrappedServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (w *wrappedServerStream) Context() context.Context { return w.ctx }

func StreamServerInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		tp := Global()
		if !tp.Enabled() {
			return handler(srv, ss)
		}
		ctx := extractIncomingSpanContext(ss.Context())
		ctx, span := tp.StartSpan(ctx, info.FullMethod, tracepb.Span_SPAN_KIND_SERVER)
		span.SetAttribute("rpc.system", "grpc")
		span.SetAttribute("rpc.method", info.FullMethod)
		err := handler(srv, &wrappedServerStream{ServerStream: ss, ctx: ctx})
		if err != nil {
			span.RecordError(err)
			span.SetAttribute("rpc.grpc.status_code", status.Code(err).String())
		} else {
			span.SetAttribute("rpc.grpc.status_code", codes.OK.String())
		}
		span.End()
		return err
	}
}

func shouldSample(traceID [16]byte, rate float64) bool {
	if rate <= 0 {
		return false
	}
	if rate >= 1 {
		return true
	}
	low := binary.BigEndian.Uint64(traceID[8:])
	threshold := uint64(rate * float64(math.MaxUint64))
	return low < threshold
}

func randomTraceID() [16]byte {
	var id [16]byte
	for isZeroBytes(id[:]) {
		_, _ = rand.Read(id[:])
	}
	return id
}

func randomSpanID() [8]byte {
	var id [8]byte
	for isZeroBytes(id[:]) {
		_, _ = rand.Read(id[:])
	}
	return id
}

func isZeroBytes(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func stringKV(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{
		Key: k,
		Value: &commonpb.AnyValue{
			Value: &commonpb.AnyValue_StringValue{StringValue: v},
		},
	}
}
