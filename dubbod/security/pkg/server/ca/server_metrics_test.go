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
	"github.com/apache/dubbo-kubernetes/pkg/monitoring"
	"github.com/apache/dubbo-kubernetes/pkg/security"
	pb "github.com/dubml/api/security/v1alpha3"
	dto "github.com/prometheus/client_model/go"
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

func metricCounterValue(t *testing.T, metricName, labelName, labelVal string) float64 {
	t.Helper()
	families, err := monitoring.GetRegistry().Gather()
	if err != nil {
		t.Fatalf("Gather() failed: %v", err)
	}
	for _, fam := range families {
		if fam.GetName() != metricName {
			continue
		}
		for _, m := range fam.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == labelName && lp.GetValue() == labelVal {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func metricHistogramCount(t *testing.T, metricName string) uint64 {
	t.Helper()
	families, err := monitoring.GetRegistry().Gather()
	if err != nil {
		t.Fatalf("Gather() failed: %v", err)
	}
	for _, fam := range families {
		if fam.GetName() == metricName && fam.GetType() == dto.MetricType_HISTOGRAM && len(fam.GetMetric()) > 0 {
			return fam.GetMetric()[0].GetHistogram().GetSampleCount()
		}
	}
	return 0
}

func TestCreateCertificateRecordsPrometheusMetrics(t *testing.T) {
	beforeSuccess := metricCounterValue(t, "dubbod_ca_csr_requests_total", "result", "success")
	beforeSignErr := metricCounterValue(t, "dubbod_ca_csr_requests_total", "result", "sign_error")
	beforeAuthErr := metricCounterValue(t, "dubbod_ca_csr_requests_total", "result", "auth_error")
	beforeLatencyCount := metricHistogramCount(t, "dubbod_ca_csr_latency_seconds")

	okSrv, err := New(&stubCA{}, time.Hour, []security.Authenticator{
		&stubAuthenticator{caller: &security.Caller{Identities: []string{"spiffe://cluster.local/ns/default/sa/app"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := okSrv.CreateCertificate(context.Background(), &pb.DubboCertificateRequest{Csr: "csr"}); err != nil {
		t.Fatalf("CreateCertificate success path failed: %v", err)
	}

	failSignSrv, _ := New(&stubCA{signErr: errors.New("sign failed")}, time.Hour, []security.Authenticator{
		&stubAuthenticator{caller: &security.Caller{Identities: []string{"spiffe://cluster.local/ns/default/sa/app"}}},
	})
	if _, err := failSignSrv.CreateCertificate(context.Background(), &pb.DubboCertificateRequest{Csr: "csr"}); err == nil {
		t.Fatalf("expected signing error")
	}

	failAuthSrv, _ := New(&stubCA{}, time.Hour, []security.Authenticator{
		&stubAuthenticator{err: errors.New("bad token")},
	})
	if _, err := failAuthSrv.CreateCertificate(context.Background(), &pb.DubboCertificateRequest{Csr: "csr"}); err == nil {
		t.Fatalf("expected auth error")
	}

	if got := metricCounterValue(t, "dubbod_ca_csr_requests_total", "result", "success") - beforeSuccess; got != 1 {
		t.Fatalf("success counter delta = %v, want 1", got)
	}
	if got := metricCounterValue(t, "dubbod_ca_csr_requests_total", "result", "sign_error") - beforeSignErr; got != 1 {
		t.Fatalf("sign_error counter delta = %v, want 1", got)
	}
	if got := metricCounterValue(t, "dubbod_ca_csr_requests_total", "result", "auth_error") - beforeAuthErr; got != 1 {
		t.Fatalf("auth_error counter delta = %v, want 1", got)
	}
	if got := metricHistogramCount(t, "dubbod_ca_csr_latency_seconds") - beforeLatencyCount; got != 3 {
		t.Fatalf("latency sample count delta = %d, want 3", got)
	}
}
