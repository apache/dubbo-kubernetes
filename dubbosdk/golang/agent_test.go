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

package sdkagent

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadBootstrapConfig(t *testing.T) {
	dir := t.TempDir()
	bsFile := filepath.Join(dir, "triple-bootstrap.json")
	raw := `{
  "xds_servers": [{
    "server_uri": "dubbod.dubbo-system.svc:26012",
    "channel_creds": [{
      "type": "tls",
      "config": {
        "certificate_file": "/etc/dubbo/proxy/cert-chain.pem",
        "private_key_file": "/etc/dubbo/proxy/key.pem",
        "ca_certificate_file": "/etc/dubbo/proxy/root-cert.pem"
      }
    }]
  }],
  "node": {"id": "inherent~10.0.0.8~order.shop~shop.svc.cluster.local"}
}`
	if err := os.WriteFile(bsFile, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"DUBBO_SDK_AGENT_BOOTSTRAP": bsFile,
		"POD_NAMESPACE":             "shop",
	}
	cfg, err := LoadBootstrapConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadBootstrapConfig() error = %v", err)
	}
	if cfg.XDSServerURI != "dubbod.dubbo-system.svc:26012" {
		t.Fatalf("XDSServerURI = %q", cfg.XDSServerURI)
	}
	if cfg.NodeID != "inherent~10.0.0.8~order.shop~shop.svc.cluster.local" {
		t.Fatalf("NodeID = %q", cfg.NodeID)
	}
	if !cfg.TLSEnabled || cfg.RootCertPath != "/etc/dubbo/proxy/root-cert.pem" {
		t.Fatalf("unexpected TLS config: %+v", cfg)
	}
}

func TestCertificateManagerHotReload(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert-chain.pem")
	keyPath := filepath.Join(dir, "key.pem")
	rootPath := filepath.Join(dir, "root-cert.pem")

	writeSelfSigned(t, "workload-v1", certPath, keyPath, rootPath)
	cm, err := NewCertificateManager(certPath, keyPath, rootPath)
	if err != nil {
		t.Fatalf("NewCertificateManager() error = %v", err)
	}
	defer cm.Close()

	if cm.ReloadCount() != 1 {
		t.Fatalf("ReloadCount = %d, want 1", cm.ReloadCount())
	}
	if changed, err := cm.ReloadIfChanged(); err != nil || changed {
		t.Fatalf("ReloadIfChanged unchanged = (%v, %v), want (false, nil)", changed, err)
	}
	if cm.TLSConfig() == nil {
		t.Fatalf("expected non-nil TLSConfig")
	}

	writeSelfSigned(t, "workload-v2", certPath, keyPath, rootPath)
	if changed, err := cm.ReloadIfChanged(); err != nil || !changed {
		t.Fatalf("ReloadIfChanged rotated = (%v, %v), want (true, nil)", changed, err)
	}
	if cm.ReloadCount() != 2 {
		t.Fatalf("ReloadCount = %d, want 2", cm.ReloadCount())
	}
}

func TestTripleXdsClientSyncAndWeightedRouting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
  "version_info": "v12",
  "routes": {
    "order.shop.svc.cluster.local": [
      {"path_prefix": "/org.apache.dubbo.OrderService/", "cluster": "outbound|50051||order.shop.svc.cluster.local", "weight": 100}
    ]
  },
  "endpoints": {
    "outbound|50051||order.shop.svc.cluster.local": [
      {"host": "10.0.0.1", "port": 50051, "weight": 2, "healthy": true},
      {"host": "10.0.0.2", "port": 50051, "weight": 1, "healthy": true},
      {"host": "10.0.0.3", "port": 50051, "weight": 5, "healthy": false}
    ]
  }
}`))
	}))
	defer srv.Close()

	agent := StartFailOpen(func(k string) string {
		if k == "XDS_ADDRESS" {
			return srv.URL
		}
		return ""
	}, false)
	if agent == nil {
		t.Fatalf("StartFailOpen returned nil")
	}
	defer agent.Close()

	if !agent.XDSClient.SyncOnce() || !agent.XDSClient.Connected() {
		t.Fatalf("expected successful xDS sync")
	}
	if agent.XDSClient.Snapshot().Version != "v12" {
		t.Fatalf("version = %q, want v12", agent.XDSClient.Snapshot().Version)
	}

	hits := map[string]int{}
	for i := 0; i < 6; i++ {
		ep, ok := agent.ResolveEndpoint("order.shop.svc.cluster.local", "/org.apache.dubbo.OrderService/Create")
		if !ok {
			t.Fatalf("ResolveEndpoint failed")
		}
		if ep.Host == "10.0.0.3" {
			t.Fatalf("selected unhealthy endpoint")
		}
		hits[ep.Address()]++
	}
	if hits["10.0.0.1:50051"] != 4 || hits["10.0.0.2:50051"] != 2 {
		t.Fatalf("unexpected weighted distribution: %+v", hits)
	}
}

func writeSelfSigned(t *testing.T, cn, certOut, keyOut, rootOut string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		IsCA:         true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certOut, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootOut, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyOut, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
}
