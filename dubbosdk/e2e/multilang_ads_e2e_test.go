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

package e2e_test

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/bootstrap"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/config/memory"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/model"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/xds"
	sdkagent "github.com/apache/dubbo-kubernetes/dubbosdk/golang"
	"github.com/apache/dubbo-kubernetes/pkg/config/host"
	"github.com/apache/dubbo-kubernetes/pkg/config/mesh"
	"github.com/apache/dubbo-kubernetes/pkg/config/mesh/meshwatcher"
	"github.com/apache/dubbo-kubernetes/pkg/config/protocol"
	"github.com/apache/dubbo-kubernetes/pkg/config/schema/collections"
	"github.com/apache/dubbo-kubernetes/pkg/kube/krt"
	"github.com/apache/dubbo-kubernetes/pkg/security"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

type e2eStaticSD struct {
	services []*model.Service
}

func (s e2eStaticSD) Services() []*model.Service { return s.services }
func (s e2eStaticSD) GetService(h host.Name) *model.Service {
	for _, svc := range s.services {
		if svc.Hostname == h {
			return svc
		}
	}
	return nil
}
func (s e2eStaticSD) GetProxyServiceTargets(*model.Proxy) []model.ServiceTarget { return nil }

type e2eAuth struct{}

func (e2eAuth) AuthenticatorType() string { return "e2e" }
func (e2eAuth) Authenticate(security.AuthContext) (*security.Caller, error) {
	return &security.Caller{Identities: []string{"spiffe://cluster.local/ns/shop/sa/e2e-caller"}}, nil
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve caller path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// TestAllFiveSDKsConnectToRealDubbodADS starts a single live dubbod DiscoveryServer
// (with triplegen + EDS) and verifies that Go, Java, Node.js, Python, and Rust
// dubbosdk clients all complete real HTTP/2 Protobuf ADS discovery (LDS->RDS->CDS->EDS)
// against dubbod and resolve the live workload endpoint.
func TestAllFiveSDKsConnectToRealDubbodADS(t *testing.T) {
	const (
		serviceHost = "order.shop.svc.cluster.local"
		domain      = "order.shop.svc.cluster.local:50051"
		methodPath  = "/org.apache.dubbo.OrderService/Create"
		wantAddr    = "10.244.7.42:50051"
	)

	svc := &model.Service{
		Hostname:       host.Name(serviceHost),
		DefaultAddress: "10.96.7.42",
		Ports: model.PortList{{
			Name:     "tri",
			Port:     50051,
			Protocol: protocol.HTTP2,
		}},
		Attributes: model.ServiceAttributes{Name: "order", Namespace: "shop"},
	}

	env := model.NewEnvironment()
	env.ConfigStore = memory.Make(collections.DubboGatewayAPI())
	env.ServiceDiscovery = e2eStaticSD{services: []*model.Service{svc}}
	env.Watcher = meshwatcher.ConfigAdapter(krt.NewStatic(&meshwatcher.MeshConfigResource{
		MeshConfig: mesh.DefaultMeshConfig(),
	}, true))
	env.Init()
	env.EndpointIndex.UpdateServiceEndpoints(model.ShardKey{}, serviceHost, "shop", []*model.DubboEndpoint{{
		Addresses:       []string{"10.244.7.42"},
		EndpointPort:    50051,
		ServicePortName: "tri",
		HealthStatus:    model.Healthy,
		LbWeight:        1,
		Namespace:       "shop",
	}}, true)
	push := model.NewPushContext()
	push.InitContext(env, nil, nil)
	env.SetPushContext(push)

	ds := xds.NewDiscoveryServer(env, nil)
	ds.Authenticators = []security.Authenticator{e2eAuth{}}
	ds.Authorize = func(*model.Proxy, []string) error { return nil }
	bootstrap.InitGenerators(ds)
	stop := make(chan struct{})
	defer close(stop)
	ds.Start(stop)
	ds.CachesSynced()

	grpcSrv := grpc.NewServer()
	ds.Register(grpcSrv)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	addr := lis.Addr().String()
	root := repoRoot(t)

	t.Run("golang", func(t *testing.T) {
		client := sdkagent.NewTripleXdsClient(sdkagent.BootstrapConfig{
			XDSServerURI: addr,
			NodeID:       "inherent~10.244.0.1~go-caller.shop~shop.svc.cluster.local",
			Namespace:    "shop",
			TrustDomain:  "cluster.local",
			TLSEnabled:   false,
		}, nil)
		defer client.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := client.SyncADSOnce(ctx, domain); err != nil {
			t.Fatalf("Go SyncADSOnce failed: %v", err)
		}
		ep, ok := client.ResolveTarget(domain, methodPath)
		if !ok || ep.Address() != wantAddr {
			t.Fatalf("Go resolved = (%v, %v), want %s", ep, ok, wantAddr)
		}
	})

	t.Run("nodejs", func(t *testing.T) {
		if _, err := exec.LookPath("node"); err != nil {
			t.Skip("node not installed")
		}
		script := `
const { loadBootstrapConfig } = require('./dubbosdk/nodejs/lib/bootstrap');
const { TripleXdsClient } = require('./dubbosdk/nodejs/lib/xds_client');
(async () => {
  const cfg = loadBootstrapConfig({ XDS_ADDRESS: 'http://' + process.argv[1], POD_NAMESPACE: 'shop' });
  const c = new TripleXdsClient(cfg, null);
  c.setListenerNames([process.argv[2]]);
  const ok = await c.syncOnce(5000);
  if (!ok) process.exit(1);
  const ep = c.resolveTarget(process.argv[2], process.argv[3]);
  if (!ep) process.exit(2);
  process.stdout.write(ep.address);
  c.close();
})();
`
		cmd := exec.Command("node", "-e", script, addr, domain, methodPath)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Node.js ADS E2E failed: %v\n%s", err, string(out))
		}
		if got := strings.TrimSpace(string(out)); got != wantAddr {
			t.Fatalf("Node.js resolved = %q, want %q", got, wantAddr)
		}
	})

	t.Run("python", func(t *testing.T) {
		if _, err := exec.LookPath("python3"); err != nil {
			t.Skip("python3 not installed")
		}
		script := `
import sys
from dubbo_sdk_agent import BootstrapConfig, TripleXdsClient
cfg = BootstrapConfig.load({"XDS_ADDRESS": "http://" + sys.argv[1], "POD_NAMESPACE": "shop"})
c = TripleXdsClient(cfg, None)
c.set_listener_names([sys.argv[2]])
assert c.sync_once(5.0), "sync_once failed"
ep = c.resolve_target(sys.argv[2], sys.argv[3])
assert ep is not None, "no endpoint"
sys.stdout.write(ep.address)
c.close()
`
		cmd := exec.Command("python3", "-c", script, addr, domain, methodPath)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "dubbosdk", "python"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Python ADS E2E failed: %v\n%s", err, string(out))
		}
		if got := strings.TrimSpace(string(out)); got != wantAddr {
			t.Fatalf("Python resolved = %q, want %q", got, wantAddr)
		}
	})

	t.Run("java", func(t *testing.T) {
		jarPath := filepath.Join(root, "dubbosdk", "java", "target", "dubbo-sdk-agent.jar")
		if _, err := os.Stat(jarPath); err != nil {
			t.Skipf("Java agent jar not built at %s", jarPath)
		}
		if _, err := exec.LookPath("javac"); err != nil {
			t.Skip("javac not installed")
		}
		tmpDir := t.TempDir()
		src := filepath.Join(tmpDir, "AdsProbe.java")
		code := `
import org.apache.dubbo.sdk.agent.config.BootstrapConfig;
import org.apache.dubbo.sdk.agent.xds.TripleXdsClient;
import java.util.List;
import java.util.Map;
public class AdsProbe {
    public static void main(String[] args) throws Exception {
        BootstrapConfig cfg = BootstrapConfig.load(Map.of(
            "XDS_ADDRESS", "http://" + args[0],
            "POD_NAMESPACE", "shop"
        ), "");
        try (TripleXdsClient c = new TripleXdsClient(cfg, null)) {
            c.setListenerNames(List.of(args[1]));
            if (!c.syncOnce(5000)) System.exit(1);
            var ep = c.resolveTarget(args[1], args[2]).orElseThrow();
            System.out.print(ep.address());
        }
    }
}
`
		if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("javac", "-cp", jarPath, src).CombinedOutput(); err != nil {
			t.Fatalf("javac failed: %v\n%s", err, string(out))
		}
		cmd := exec.Command("java", "-cp", tmpDir+string(os.PathListSeparator)+jarPath, "AdsProbe", addr, domain, methodPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Java ADS E2E failed: %v\n%s", err, string(out))
		}
		if got := strings.TrimSpace(string(out)); got != wantAddr {
			t.Fatalf("Java resolved = %q, want %q", got, wantAddr)
		}
	})

	t.Run("rust", func(t *testing.T) {
		if _, err := exec.LookPath("cargo"); err != nil {
			t.Skip("cargo not installed")
		}
		manifest := filepath.Join(root, "dubbosdk", "rust", "Cargo.toml")
		cmd := exec.Command("cargo", "run", "--quiet", "--manifest-path", manifest, "--bin", "ads_probe", "--", "http://"+addr, domain, methodPath)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Rust ADS E2E failed: %v\n%s", err, string(out))
		}
		if got := strings.TrimSpace(string(out)); got != wantAddr {
			t.Fatalf("Rust resolved = %q, want %q", got, wantAddr)
		}
	})

	t.Run("rust-mtls", func(t *testing.T) {
		if _, err := exec.LookPath("cargo"); err != nil {
			t.Skip("cargo not installed")
		}
		certs := generateContainerMTLSBundle(t)
		mtlsSrv := grpc.NewServer(grpc.Creds(credentials.NewTLS(certs.serverTLS)))
		ds.Register(mtlsSrv)
		mlis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen mTLS: %v", err)
		}
		go func() { _ = mtlsSrv.Serve(mlis) }()
		defer mtlsSrv.Stop()

		certDir := t.TempDir()
		rootFile := filepath.Join(certDir, "root-cert.pem")
		certFile := filepath.Join(certDir, "cert-chain.pem")
		keyFile := filepath.Join(certDir, "key.pem")
		if err := os.WriteFile(rootFile, certs.rootPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(certFile, certs.clientPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyFile, certs.clientKey, 0o600); err != nil {
			t.Fatal(err)
		}

		manifest := filepath.Join(root, "dubbosdk", "rust", "Cargo.toml")
		cmd := exec.Command("cargo", "run", "--quiet", "--manifest-path", manifest, "--bin", "ads_probe", "--", "https://"+mlis.Addr().String(), domain, methodPath)
		cmd.Dir = root
		cmd.Env = append(os.Environ(),
			"DUBBO_CA_ROOT_CERT="+rootFile,
			"DUBBO_CERT_CHAIN="+certFile,
			"DUBBO_PRIVATE_KEY="+keyFile,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Rust mTLS ADS E2E failed: %v\n%s", err, string(out))
		}
		if got := strings.TrimSpace(string(out)); got != wantAddr {
			t.Fatalf("Rust mTLS resolved = %q, want %q", got, wantAddr)
		}
	})

	t.Run("rust-mtls-triple-rpc", func(t *testing.T) {
		if _, err := exec.LookPath("cargo"); err != nil {
			t.Skip("cargo not installed")
		}
		certs := generateContainerMTLSBundleWithSANs(t, []string{serviceHost}, nil)
		backendPort, hits, closeBackend := startMTLSTripleBackend(t, certs.serverTLS, []byte(`{"orderId":"rust-ord-1"}`))
		defer closeBackend()

		rpcEnv := model.NewEnvironment()
		rpcEnv.ConfigStore = memory.Make(collections.DubboGatewayAPI())
		rpcEnv.ServiceDiscovery = e2eStaticSD{services: []*model.Service{svc}}
		rpcEnv.Watcher = meshwatcher.ConfigAdapter(krt.NewStatic(&meshwatcher.MeshConfigResource{
			MeshConfig: mesh.DefaultMeshConfig(),
		}, true))
		rpcEnv.Init()
		rpcEnv.EndpointIndex.UpdateServiceEndpoints(model.ShardKey{}, serviceHost, "shop", []*model.DubboEndpoint{{
			Addresses:       []string{"127.0.0.1"},
			EndpointPort:    uint32(backendPort),
			ServicePortName: "tri",
			HealthStatus:    model.Healthy,
			LbWeight:        1,
			Namespace:       "shop",
		}}, true)
		rpcPush := model.NewPushContext()
		rpcPush.InitContext(rpcEnv, nil, nil)
		rpcEnv.SetPushContext(rpcPush)

		rpcDS := xds.NewDiscoveryServer(rpcEnv, nil)
		rpcDS.Authenticators = []security.Authenticator{e2eAuth{}}
		rpcDS.Authorize = func(*model.Proxy, []string) error { return nil }
		bootstrap.InitGenerators(rpcDS)
		rpcStop := make(chan struct{})
		defer close(rpcStop)
		rpcDS.Start(rpcStop)
		rpcDS.CachesSynced()

		mtlsSrv := grpc.NewServer(grpc.Creds(credentials.NewTLS(certs.serverTLS)))
		rpcDS.Register(mtlsSrv)
		mlis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen mTLS: %v", err)
		}
		go func() { _ = mtlsSrv.Serve(mlis) }()
		defer mtlsSrv.Stop()

		certDir := t.TempDir()
		rootFile := filepath.Join(certDir, "root-cert.pem")
		certFile := filepath.Join(certDir, "cert-chain.pem")
		keyFile := filepath.Join(certDir, "key.pem")
		_ = os.WriteFile(rootFile, certs.rootPEM, 0o600)
		_ = os.WriteFile(certFile, certs.clientPEM, 0o600)
		_ = os.WriteFile(keyFile, certs.clientKey, 0o600)

		manifest := filepath.Join(root, "dubbosdk", "rust", "Cargo.toml")
		cmd := exec.Command("cargo", "run", "--quiet", "--manifest-path", manifest, "--bin", "ads_probe", "--",
			"https://"+mlis.Addr().String(), domain, methodPath, "--rpc", `{"item":"rust"}`)
		cmd.Dir = root
		cmd.Env = append(os.Environ(),
			"DUBBO_CA_ROOT_CERT="+rootFile,
			"DUBBO_CERT_CHAIN="+certFile,
			"DUBBO_PRIVATE_KEY="+keyFile,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Rust mTLS Triple RPC E2E failed: %v\n%s", err, string(out))
		}
		if got := strings.TrimSpace(string(out)); got != `{"orderId":"rust-ord-1"}` || hits.Load() != 1 {
			t.Fatalf("Rust mTLS Triple RPC reply=%q hits=%d", got, hits.Load())
		}
	})
}
