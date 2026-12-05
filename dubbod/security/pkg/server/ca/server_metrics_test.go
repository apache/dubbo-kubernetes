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

package ca

import (
	"context"
	"errors"
	"testing"
	"time"

	pkica "github.com/apache/dubbo-kubernetes/dubbod/security/pkg/pki/ca"
	"github.com/apache/dubbo-kubernetes/dubbod/security/pkg/pki/util"
	"github.com/apache/dubbo-kubernetes/pkg/security"
	"github.com/apache/dubbo-kubernetes/pkg/tracing"
	pb "github.com/dubml/api/security/v1alpha3"
)

type stubCA struct {
	signErr error
}

func (s *stubCA) Sign(_ []byte, _ pkica.CertOpts) ([]byte, error) {
	if s.signErr != nil {
		return nil, s.signErr
	}
	return []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"), nil
}

func (s *stubCA) SignWithCertChain(_ []byte, _ pkica.CertOpts) ([]string, error) {
	return nil, s.signErr
}

func (s *stubCA) GetCAKeyCertBundle() *util.KeyCertBundle {
	return &util.KeyCertBundle{}
}

type stubAuthenticator struct {
	caller *security.Caller
	err    error
}

func (a *stubAuthenticator) Authenticate(_ security.AuthContext) (*security.Caller, error) {
	return a.caller, a.err
}

func (a *stubAuthenticator) AuthenticatorType() string { return "stub" }

func TestCreateCertificateEmitsTracingSpan(t *testing.T) {
	exp := tracing.NewInMemoryExporter()
	tp, err := tracing.NewProvider(tracing.Config{
		Enabled:       true,
		ServiceName:   "dubbod",
		SamplingRate:  1.0,
		BatchSize:     1,
		FlushInterval: 20 * time.Millisecond,
	}, exp)
	if err != nil {
		t.Fatalf("NewProvider() failed: %v", err)
	}
	prev := tracing.Global()
	tracing.SetGlobal(tp)
	defer tracing.SetGlobal(prev)

	srv, err := New(&stubCA{}, time.Hour, []security.Authenticator{
		&stubAuthenticator{caller: &security.Caller{Identities: []string{"spiffe://cluster.local/ns/default/sa/app"}}},
	})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	if _, err := srv.CreateCertificate(context.Background(), &pb.DubboCertificateRequest{Csr: "csr"}); err != nil {
		t.Fatalf("CreateCertificate() failed: %v", err)
	}

	failSrv, _ := New(&stubCA{signErr: errors.New("sign failed")}, time.Hour, []security.Authenticator{
		&stubAuthenticator{caller: &security.Caller{Identities: []string{"spiffe://cluster.local/ns/default/sa/app"}}},
	})
	if _, err := failSrv.CreateCertificate(context.Background(), &pb.DubboCertificateRequest{Csr: "csr"}); err == nil {
		t.Fatalf("expected signing error")
	}

	if err := tp.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() failed: %v", err)
	}
	spans := exp.Spans()
	if len(spans) != 2 {
		t.Fatalf("exported spans = %d, want 2", len(spans))
	}
	if spans[0].Name != "ca.create_certificate" {
		t.Fatalf("span[0].Name = %q, want ca.create_certificate", spans[0].Name)
	}
}
