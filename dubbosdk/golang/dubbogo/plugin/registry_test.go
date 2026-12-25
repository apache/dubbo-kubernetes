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

package plugin_test

import (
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
	"strconv"
	"sync"
	"testing"
	"time"

	"dubbo.apache.org/dubbo-go/v3/common"
	"dubbo.apache.org/dubbo-go/v3/common/extension"
	"dubbo.apache.org/dubbo-go/v3/registry"
	dubbotls "dubbo.apache.org/dubbo-go/v3/tls"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/bootstrap"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/config/memory"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/model"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/xds"
	sdkagent "github.com/apache/dubbo-kubernetes/dubbosdk/golang"
	"github.com/apache/dubbo-kubernetes/dubbosdk/golang/dubbogo"
	plugin "github.com/apache/dubbo-kubernetes/dubbosdk/golang/dubbogo/plugin"
	"github.com/apache/dubbo-kubernetes/pkg/config/host"
	"github.com/apache/dubbo-kubernetes/pkg/config/mesh"
	"github.com/apache/dubbo-kubernetes/pkg/config/mesh/meshwatcher"
	"github.com/apache/dubbo-kubernetes/pkg/config/protocol"
	"github.com/apache/dubbo-kubernetes/pkg/config/schema/collections"
	"github.com/apache/dubbo-kubernetes/pkg/kube/krt"
	"github.com/apache/dubbo-kubernetes/pkg/security"
)

type staticSD struct{ services []*model.Service }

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

type staticAuth struct{}

func (staticAuth) Authenticate(security.AuthContext) (*security.Caller, error) {
	return &security.Caller{Identities: []string{"spiffe://cluster.local/ns/shop/sa/go-client"}}, nil
}
func (staticAuth) AuthenticatorType() string { return "static" }

type recordingNotifyListener struct {
	mu     sync.Mutex
	events []*registry.ServiceEvent
	ch     chan []*registry.ServiceEvent
}

func (l *recordingNotifyListener) Notify(e *registry.ServiceEvent) {
	l.mu.Lock()
	l.events = append(l.events, e)
	l.mu.Unlock()
}

func (l *recordingNotifyListener) NotifyAll(events []*registry.ServiceEvent, f func()) {
	l.mu.Lock()
	l.events = append([]*registry.ServiceEvent(nil), events...)
	l.mu.Unlock()
	select {
	case l.ch <- events:
	default:
	}
	if f != nil {
		f()
	}
}

func generateTestPKI(t *testing.T) (rootPEM, srvCertPEM, srvKeyPEM, cliCertPEM, cliKeyPEM []byte) {
	t.Helper()
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "dubbogo-plugin-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	rootPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	issue := func(serial int64, cn string, spiffe string, usage x509.ExtKeyUsage) ([]byte, []byte) {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(spiffe)
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
			DNSNames:     []string{"localhost", "order.shop.svc.cluster.local"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			URIs:         []*url.URL{u},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		kDER, _ := x509.MarshalPKCS8PrivateKey(k)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER})
	}

	srvCertPEM, srvKeyPEM = issue(2, "dubbod.dubbo-system.svc", "spiffe://cluster.local/ns/dubbo-system/sa/dubbod", x509.ExtKeyUsageServerAuth)
	cliCertPEM, cliKeyPEM = issue(3, "go-client.shop.svc", "spiffe://cluster.local/ns/shop/sa/go-client", x509.ExtKeyUsageClientAuth)
	return
}

func TestOfficialDubboGoRegistryPluginAndMTLSTripleRPC(t *testing.T) {
	rootPEM, srvCertPEM, srvKeyPEM, cliCertPEM, cliKeyPEM := generateTestPKI(t)
	srvPair, err := tls.X509KeyPair(srvCertPEM, srvKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(rootPEM)
	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{srvPair},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		NextProtos:   []string{"h2"},
		MinVersion:   tls.VersionTLS12,
	}

	// Start a live mTLS HTTP/2 Triple backend.
	backendSrv := &http.Server{
		TLSConfig: serverTLS.Clone(),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
				http.Error(w, "no client cert", http.StatusUnauthorized)
				return
			}
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/grpc+json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":"dubbo-go-v3-plugin"}`))
		}),
	}
	if err := http2.ConfigureServer(backendSrv, &http2.Server{}); err != nil {
		t.Fatal(err)
	}
	rawBackendLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = backendSrv.Serve(tls.NewListener(rawBackendLis, backendSrv.TLSConfig)) }()
	defer backendSrv.Close()
	_, backendPortStr, _ := net.SplitHostPort(rawBackendLis.Addr().String())
	backendPort, _ := strconv.Atoi(backendPortStr)

	const (
		serviceHost = "order.shop.svc.cluster.local"
		domain      = "order.shop.svc.cluster.local:50051"
	)
	svc := &model.Service{
		Hostname:       host.Name(serviceHost),
		DefaultAddress: "10.96.7.42",
		Ports:          model.PortList{{Name: "tri", Port: 50051, Protocol: protocol.HTTP2}},
		Attributes:     model.ServiceAttributes{Name: "order", Namespace: "shop"},
	}
	env := model.NewEnvironment()
	env.ConfigStore = memory.Make(collections.DubboGatewayAPI())
	env.ServiceDiscovery = staticSD{services: []*model.Service{svc}}
	env.Watcher = meshwatcher.ConfigAdapter(krt.NewStatic(&meshwatcher.MeshConfigResource{
		MeshConfig: mesh.DefaultMeshConfig(),
	}, true))
	env.Init()
	env.EndpointIndex.UpdateServiceEndpoints(model.ShardKey{}, serviceHost, "shop", []*model.DubboEndpoint{{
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
	ds.Authenticators = []security.Authenticator{staticAuth{}}
	ds.Authorize = func(*model.Proxy, []string) error { return nil }
	bootstrap.InitGenerators(ds)
	stop := make(chan struct{})
	defer close(stop)
	ds.Start(stop)
	ds.CachesSynced()

	grpcSrv := grpc.NewServer(grpc.Creds(credentials.NewTLS(serverTLS)))
	ds.Register(grpcSrv)
	adsLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = grpcSrv.Serve(adsLis) }()
	defer grpcSrv.Stop()

	certDir := t.TempDir()
	rootPath := filepath.Join(certDir, "root-cert.pem")
	certPath := filepath.Join(certDir, "cert-chain.pem")
	keyPath := filepath.Join(certDir, "key.pem")
	_ = os.WriteFile(rootPath, rootPEM, 0o600)
	_ = os.WriteFile(certPath, cliCertPEM, 0o600)
	_ = os.WriteFile(keyPath, cliKeyPEM, 0o600)

	// Verify official dubbo-go extension.GetRegistry("dubbo-xds", ...) works end-to-end.
	t.Setenv("XDS_ADDRESS", "https://"+adsLis.Addr().String())
	t.Setenv("POD_NAMESPACE", "shop")
	t.Setenv("DUBBO_CA_ROOT_CERT", rootPath)
	t.Setenv("DUBBO_CERT_CHAIN", certPath)
	t.Setenv("DUBBO_PRIVATE_KEY", keyPath)

	regURL, err := common.NewURL("dubbo-xds://" + adsLis.Addr().String() + "?scheme=https")
	if err != nil {
		t.Fatal(err)
	}
	reg, err := extension.GetRegistry(plugin.ProtocolName, regURL)
	if err != nil {
		t.Fatalf("extension.GetRegistry(%q): %v", plugin.ProtocolName, err)
	}
	defer reg.Destroy()

	subURL, err := common.NewURL("tri://" + domain + "/org.apache.dubbo.OrderService")
	if err != nil {
		t.Fatal(err)
	}
	listener := &recordingNotifyListener{ch: make(chan []*registry.ServiceEvent, 4)}
	if err := reg.Subscribe(subURL, listener); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	var events []*registry.ServiceEvent
	select {
	case events = <-listener.ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for dubbo-go NotifyListener events")
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 ServiceEvent, got %d", len(events))
	}
	epURL := events[0].Service
	if epURL.Ip != "127.0.0.1" || epURL.Port != backendPortStr || epURL.GetParam("ssl-enabled", "") != "true" {
		t.Fatalf("unexpected dubbo-go endpoint URL: %s", epURL.String())
	}

	// Verify official dubbo-go TLSOptions() produces valid options and execute mTLS HTTP/2 call.
	xdsReg := reg.(*plugin.XDSRegistry)
	tlsOpts := xdsReg.TLSOptions(serviceHost)
	if len(tlsOpts) != 4 {
		t.Fatalf("expected 4 dubbo-go TLS options, got %d", len(tlsOpts))
	}
	_ = dubbotls.NewOptions(tlsOpts...)

	agent := sdkagent.StartFailOpen(os.Getenv, false)
	if agent == nil {
		t.Fatal("StartFailOpen returned nil")
	}
	defer agent.Close()
	httpClient := dubbogo.NewTLSProvider(agent.CertManager).NewHTTP2Client(serviceHost)
	resp, err := httpClient.Post("https://"+epURL.Location+"/org.apache.dubbo.OrderService/Create", "application/grpc+json", nil)
	if err != nil {
		t.Fatalf("mTLS HTTP/2 call to discovered dubbo-go endpoint failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":"dubbo-go-v3-plugin"}` {
		t.Fatalf("unexpected backend response: %d %s", resp.StatusCode, string(body))
	}
}
