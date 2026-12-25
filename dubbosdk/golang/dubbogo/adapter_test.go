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

package dubbogo_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/bootstrap"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/config/memory"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/model"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/xds"
	sdkagent "github.com/apache/dubbo-kubernetes/dubbosdk/golang"
	"github.com/apache/dubbo-kubernetes/dubbosdk/golang/dubbogo"
	"github.com/apache/dubbo-kubernetes/pkg/config/host"
	"github.com/apache/dubbo-kubernetes/pkg/config/mesh"
	"github.com/apache/dubbo-kubernetes/pkg/config/mesh/meshwatcher"
	"github.com/apache/dubbo-kubernetes/pkg/config/protocol"
	"github.com/apache/dubbo-kubernetes/pkg/config/schema/collections"
	"github.com/apache/dubbo-kubernetes/pkg/kube/krt"
	"github.com/apache/dubbo-kubernetes/pkg/security"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

type staticSD struct {
	services []*model.Service
}

func (s staticSD) Services() []*model.Service { return s.services }
func (s staticSD) GetService(h host.Name) *model.Service {
	for _, svc := range s.services {
		if svc.Hostname == h {
			return svc
		}
	}
	return nil
}
func (s staticSD) GetProxyServiceTargets(*model.Proxy) []model.ServiceTarget { return nil }

type spiffeAuth struct{ id string }

func (spiffeAuth) AuthenticatorType() string { return "mtls-test" }
func (a spiffeAuth) Authenticate(security.AuthContext) (*security.Caller, error) {
	return &security.Caller{Identities: []string{a.id}}, nil
}

func generateTestPKI(t *testing.T, dir string) (caCert *x509.Certificate, caKey *ecdsa.PrivateKey, caPEM []byte) {
	t.Helper()
	var err error
	caKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "dubbo-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, "root-cert.pem"), caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return caCert, caKey, caPEM
}

func issueWorkloadCert(t *testing.T, caCert *x509.Certificate, caKey *ecdsa.PrivateKey, cn, spiffeURI string, certOut, keyOut string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	uri, err := url.Parse(spiffeURI)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost", "dubbod.dubbo-system.svc", "order.shop.svc.cluster.local"},
		URIs:         []*url.URL{uri},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certOut, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyOut, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDubboGoClosedLoopMTLSWithRealDubbodAndCertRotation(t *testing.T) {
	pkiDir := t.TempDir()
	caCert, caKey, caPEM := generateTestPKI(t, pkiDir)
	rootPath := filepath.Join(pkiDir, "root-cert.pem")

	// Provision certs for dubbod, provider workload, and consumer workload.
	dubbodCert := filepath.Join(pkiDir, "dubbod-cert.pem")
	dubbodKey := filepath.Join(pkiDir, "dubbod-key.pem")
	issueWorkloadCert(t, caCert, caKey, "dubbod", "spiffe://cluster.local/ns/dubbo-system/sa/dubbod", dubbodCert, dubbodKey)

	providerCert := filepath.Join(pkiDir, "provider-cert.pem")
	providerKey := filepath.Join(pkiDir, "provider-key.pem")
	issueWorkloadCert(t, caCert, caKey, "order-provider", "spiffe://cluster.local/ns/shop/sa/order", providerCert, providerKey)

	consumerCert := filepath.Join(pkiDir, "consumer-cert.pem")
	consumerKey := filepath.Join(pkiDir, "consumer-key.pem")
	issueWorkloadCert(t, caCert, caKey, "caller-v1", "spiffe://cluster.local/ns/shop/sa/caller", consumerCert, consumerKey)

	// 1. Start real mTLS HTTP/2 Triple backend server.
	providerCM, err := sdkagent.NewCertificateManager(providerCert, providerKey, rootPath)
	if err != nil {
		t.Fatalf("provider CertificateManager: %v", err)
	}
	defer providerCM.Close()
	providerTLS := dubbogo.NewTLSProvider(providerCM)

	backendMux := http.NewServeMux()
	backendMux.HandleFunc("/org.apache.dubbo.OrderService/Create", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "missing mTLS peer cert", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/grpc+proto")
		_, _ = io.WriteString(w, "peer="+r.TLS.PeerCertificates[0].Subject.CommonName)
	})
	backendSrv := &http.Server{Handler: backendMux, TLSConfig: providerTLS.ServerTLSConfig()}
	if err := http2.ConfigureServer(backendSrv, &http2.Server{}); err != nil {
		t.Fatalf("http2.ConfigureServer: %v", err)
	}
	backendRawLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("backend listen: %v", err)
	}
	backendPort := backendRawLis.Addr().(*net.TCPAddr).Port
	backendTLSLis := tls.NewListener(backendRawLis, providerTLS.ServerTLSConfig())
	go func() { _ = backendSrv.Serve(backendTLSLis) }()
	defer backendSrv.Close()

	// 2. Start real dubbod mTLS DiscoveryServer serving the backend service.
	hostname := host.Name("order.shop.svc.cluster.local")
	svc := &model.Service{
		Hostname:       hostname,
		DefaultAddress: "10.96.10.20",
		Ports: model.PortList{{
			Name:     "tri",
			Port:     backendPort,
			Protocol: protocol.HTTP2,
		}},
		Attributes: model.ServiceAttributes{Name: "order", Namespace: "shop"},
	}

	env := model.NewEnvironment()
	env.ConfigStore = memory.Make(collections.DubboGatewayAPI())
	env.ServiceDiscovery = staticSD{services: []*model.Service{svc}}
	env.Watcher = meshwatcher.ConfigAdapter(krt.NewStatic(&meshwatcher.MeshConfigResource{
		MeshConfig: mesh.DefaultMeshConfig(),
	}, true))
	env.Init()
	env.EndpointIndex.UpdateServiceEndpoints(model.ShardKey{}, string(hostname), "shop", []*model.DubboEndpoint{{
		Addresses:       []string{"127.0.0.1"},
		EndpointPort:    uint32(backendPort),
		ServicePortName: "tri",
		HealthStatus:    model.Healthy,
		LbWeight:        1,
		Namespace:       "shop",
	}}, true)
	push := model.NewPushContext()
	push.InitContext(env, nil, nil)
	env.SetPushContext(push)

	ds := xds.NewDiscoveryServer(env, nil)
	ds.Authenticators = []security.Authenticator{spiffeAuth{id: "spiffe://cluster.local/ns/shop/sa/caller"}}
	ds.Authorize = func(*model.Proxy, []string) error { return nil }
	bootstrap.InitGenerators(ds)
	stop := make(chan struct{})
	defer close(stop)
	ds.Start(stop)
	ds.CachesSynced()

	dubbodKeyPair, err := tls.LoadX509KeyPair(dubbodCert, dubbodKey)
	if err != nil {
		t.Fatal(err)
	}
	rootPool := x509.NewCertPool()
	rootPool.AppendCertsFromPEM(caPEM)
	dubbodGRPC := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{dubbodKeyPair},
		ClientCAs:    rootPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS12,
	})))
	ds.Register(dubbodGRPC)
	dubbodLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = dubbodGRPC.Serve(dubbodLis) }()
	defer dubbodGRPC.Stop()

	// 3. Boot consumer Dubbo-go DiscoveryAdapter + TLSProvider over mTLS ADS.
	consumerCM, err := sdkagent.NewCertificateManager(consumerCert, consumerKey, rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer consumerCM.Close()

	cfg := sdkagent.BootstrapConfig{
		XDSServerURI:   dubbodLis.Addr().String(),
		NodeID:         "inherent~127.0.0.1~caller.shop~shop.svc.cluster.local",
		Namespace:      "shop",
		TrustDomain:    "cluster.local",
		TLSEnabled:     true,
		CertChainPath:  consumerCert,
		PrivateKeyPath: consumerKey,
		RootCertPath:   rootPath,
	}
	xdsClient := sdkagent.NewTripleXdsClient(cfg, consumerCM)
	defer xdsClient.Close()

	serviceDomain := strings.Join([]string{"order.shop.svc.cluster.local", itoa(backendPort)}, ":")
	adapter := dubbogo.NewDiscoveryAdapter(xdsClient)
	notified := make(chan []dubbogo.ServiceInstance, 4)
	adapter.Subscribe(serviceDomain, func(_ string, instances []dubbogo.ServiceInstance) {
		if len(instances) > 0 {
			select {
			case notified <- instances:
			default:
			}
		}
	})

	watchCtx, watchCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer watchCancel()
	go func() { _ = xdsClient.WatchADS(watchCtx, serviceDomain) }()

	var instances []dubbogo.ServiceInstance
	select {
	case instances = <-notified:
	case <-watchCtx.Done():
		t.Fatalf("timed out waiting for DiscoveryAdapter mTLS ADS notification")
	}
	if len(instances) != 1 || instances[0].Host != "127.0.0.1" || instances[0].Port != backendPort {
		t.Fatalf("unexpected discovered instances: %+v", instances)
	}

	// 4. Invoke discovered backend over mTLS HTTP/2 Triple with caller-v1 cert.
	ep, ok := adapter.SelectEndpoint(serviceDomain, "/org.apache.dubbo.OrderService/Create")
	if !ok {
		t.Fatalf("SelectEndpoint returned false")
	}
	consumerTLS := dubbogo.NewTLSProvider(consumerCM)
	httpClient := consumerTLS.NewHTTP2Client("order.shop.svc.cluster.local")

	callBackend := func(wantPeer string) {
		t.Helper()
		resp, err := httpClient.Post("https://"+ep.Address()+"/org.apache.dubbo.OrderService/Create", "application/grpc+proto", nil)
		if err != nil {
			t.Fatalf("mTLS HTTP/2 call failed: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || string(body) != "peer="+wantPeer {
			t.Fatalf("backend response status=%d body=%q, want 200 peer=%s", resp.StatusCode, string(body), wantPeer)
		}
	}
	callBackend("caller-v1")

	// 5. Rotate consumer certificate on disk, hot-reload, and verify new peer identity on next connection.
	issueWorkloadCert(t, caCert, caKey, "caller-v2", "spiffe://cluster.local/ns/shop/sa/caller", consumerCert, consumerKey)
	reloaded, err := consumerCM.ReloadIfChanged()
	if err != nil || !reloaded {
		t.Fatalf("ReloadIfChanged() = (%v, %v), want (true, nil)", reloaded, err)
	}
	httpClient = consumerTLS.NewHTTP2Client("order.shop.svc.cluster.local")
	callBackend("caller-v2")
}

func itoa(n int) string {
	return (&net.TCPAddr{Port: n}).String()[1:]
}
