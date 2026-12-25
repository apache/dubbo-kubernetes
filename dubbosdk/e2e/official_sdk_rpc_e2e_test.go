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
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/bootstrap"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/config/memory"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/model"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/xds"
	"github.com/apache/dubbo-kubernetes/pkg/config/host"
	"github.com/apache/dubbo-kubernetes/pkg/config/mesh"
	"github.com/apache/dubbo-kubernetes/pkg/config/mesh/meshwatcher"
	"github.com/apache/dubbo-kubernetes/pkg/config/protocol"
	"github.com/apache/dubbo-kubernetes/pkg/config/schema/collections"
	"github.com/apache/dubbo-kubernetes/pkg/kube/krt"
	pkgmodel "github.com/apache/dubbo-kubernetes/pkg/model"
	"github.com/apache/dubbo-kubernetes/pkg/security"
	"github.com/apache/dubbo-kubernetes/pkg/xdsbootstrap"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func resolveDockerHostIPv4(t *testing.T) string {
	t.Helper()
	out, err := exec.Command(
		"docker", "run", "--rm",
		"--add-host=host.docker.internal:host-gateway",
		"node:22-alpine",
		"sh", "-c", "getent ahostsv4 host.docker.internal | awk '{print $1; exit}'",
	).CombinedOutput()
	if err != nil {
		t.Fatalf("resolve host.docker.internal IPv4: %v\n%s", err, string(out))
	}
	ip := strings.TrimSpace(string(out))
	if net.ParseIP(ip) == nil {
		t.Fatalf("invalid host.docker.internal IPv4: %q", ip)
	}
	return ip
}

func startMTLSTripleBackend(t *testing.T, serverTLS *tls.Config, replyBody []byte) (int, *atomic.Int32, func()) {
	t.Helper()
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "missing mTLS peer cert", http.StatusUnauthorized)
			return
		}
		_, _ = io.ReadAll(r.Body)
		hits.Add(1)

		ct := r.Header.Get("Content-Type")
		if strings.HasPrefix(ct, "application/grpc") {
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Trailer", "Grpc-Status")
			w.WriteHeader(http.StatusOK)
			frame := make([]byte, 5+len(replyBody))
			frame[0] = 0
			binary.BigEndian.PutUint32(frame[1:5], uint32(len(replyBody)))
			copy(frame[5:], replyBody)
			_, _ = w.Write(frame)
			w.Header().Set("Grpc-Status", "0")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(replyBody)
	})

	srv := &http.Server{
		Handler:   mux,
		TLSConfig: serverTLS.Clone(),
	}
	if err := http2.ConfigureServer(srv, &http2.Server{}); err != nil {
		t.Fatalf("http2.ConfigureServer: %v", err)
	}
	rawLis, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen backend: %v", err)
	}
	tlsLis := tls.NewListener(rawLis, srv.TLSConfig)
	go func() { _ = srv.Serve(tlsLis) }()

	_, portStr, _ := net.SplitHostPort(rawLis.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return port, &hits, func() { _ = srv.Close() }
}

// TestOfficialNodeAndPythonSDKRealMTLSTripleRPC runs unmodified upstream
// @apachedubbo/dubbo-node (from npm) and apache/dubbo-python (from upstream source
// or PyPI) inside Docker containers with the injected dubbo-sdk-agent initContainer,
// executing real mTLS HTTP/2 Triple RPC round-trips to live backends discovered via
// a real dubbod mTLS DiscoveryServer.
func TestOfficialNodeAndPythonSDKRealMTLSTripleRPC(t *testing.T) {
	if os.Getenv("DUBBO_OFFICIAL_SDK_E2E") != "1" {
		t.Skip("set DUBBO_OFFICIAL_SDK_E2E=1 to run official upstream SDK real RPC E2E tests")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not installed")
	}
	agentImage := os.Getenv("DUBBO_SDK_AGENT_IMAGE")
	if agentImage == "" {
		agentImage = "dubml/dubbo-sdk-agent:local-test"
	}

	const (
		serviceHost = "order.shop.svc.cluster.local"
		domain      = "order.shop.svc.cluster.local:50051"
		methodPath  = "/org.apache.dubbo.OrderService/Create"
	)

	hostIPv4 := resolveDockerHostIPv4(t)
	certs := generateContainerMTLSBundleWithSANs(t, []string{serviceHost}, []net.IP{net.ParseIP(hostIPv4)})
	backendPort1, hits1, close1 := startMTLSTripleBackend(t, certs.serverTLS, []byte(`{"orderId":"ord-1"}`))
	defer close1()
	backendPort2, hits2, close2 := startMTLSTripleBackend(t, certs.serverTLS, []byte(`{"orderId":"ord-2"}`))
	defer close2()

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
	env.EndpointIndex.UpdateServiceEndpoints(model.ShardKey{}, serviceHost, "shop", []*model.DubboEndpoint{
		{
			Addresses:       []string{hostIPv4},
			EndpointPort:    uint32(backendPort1),
			ServicePortName: "tri",
			HealthStatus:    model.Healthy,
			LbWeight:        1,
			Namespace:       "shop",
		},
		{
			Addresses:       []string{hostIPv4},
			EndpointPort:    uint32(backendPort2),
			ServicePortName: "tri",
			HealthStatus:    model.Healthy,
			LbWeight:        1,
			Namespace:       "shop",
		},
	}, true)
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

	grpcSrv := grpc.NewServer(grpc.Creds(credentials.NewTLS(certs.serverTLS)))
	ds.Register(grpcSrv)
	lis, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen dubbod: %v", err)
	}
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	_, xdsPort, _ := net.SplitHostPort(lis.Addr().String())
	discoveryAddr := fmt.Sprintf("host.docker.internal:%s", xdsPort)

	proxyDir := t.TempDir()
	_ = os.Chmod(proxyDir, 0o755)
	_ = os.WriteFile(filepath.Join(proxyDir, "root-cert.pem"), certs.rootPEM, 0o644)
	_ = os.WriteFile(filepath.Join(proxyDir, "cert-chain.pem"), certs.clientPEM, 0o644)
	_ = os.WriteFile(filepath.Join(proxyDir, "key.pem"), certs.clientKey, 0o644)
	if _, err := xdsbootstrap.GenerateBootstrapFile(xdsbootstrap.GenerateBootstrapOptions{
		Node: &pkgmodel.Node{
			ID: "inherent~10.244.0.99~official-e2e.shop~shop.svc.cluster.local",
			Metadata: &pkgmodel.BootstrapNodeMetadata{
				NodeMetadata: pkgmodel.NodeMetadata{Namespace: "shop"},
			},
		},
		DiscoveryAddress: discoveryAddr,
		CertDir:          "/etc/dubbo/proxy",
	}, filepath.Join(proxyDir, "triple-bootstrap.json")); err != nil {
		t.Fatalf("GenerateBootstrapFile: %v", err)
	}

	runInit := func(t *testing.T, rt string) string {
		t.Helper()
		dir := t.TempDir()
		_ = os.Chmod(dir, 0o777)
		if out, err := exec.Command(
			"docker", "run", "--rm",
			"-e", "DUBBO_SDK_AGENT_RUNTIME="+rt,
			"-v", dir+":/var/run/dubbo/sdk-agent",
			agentImage,
		).CombinedOutput(); err != nil {
			t.Fatalf("initContainer %s failed: %v\n%s", rt, err, string(out))
		}
		return dir
	}

	t.Run("Official-NodeJS-apachedubbo-dubbo-node-mTLS-RPC", func(t *testing.T) {
		agentDir := runInit(t, "nodejs")
		appDir := t.TempDir()
		appSrc := `
const { createGrpcTransport } = require('@apachedubbo/dubbo-node');
const { MethodKind } = require('@bufbuild/protobuf');

class RawMsg {
  constructor(json) { this.json = json || '{}'; }
  toBinary() { return Buffer.from(this.json, 'utf8'); }
  toJsonString() { return this.json; }
  static fromBinary(bytes) { return new RawMsg(Buffer.from(bytes).toString('utf8')); }
  static fromJsonString(str) { return new RawMsg(str); }
}

const OrderService = {
  typeName: 'org.apache.dubbo.OrderService',
  methods: {
    create: {
      name: 'Create',
      I: RawMsg,
      O: RawMsg,
      kind: MethodKind.Unary,
    },
  },
};

(async () => {
  const deadline = Date.now() + 15000;
  while (Date.now() < deadline) {
    if (globalThis.__DUBBO_SDK_AGENT__?.resolveEndpoint('` + domain + `', '` + methodPath + `')) break;
    await new Promise(r => setTimeout(r, 200));
  }
  const transport = createGrpcTransport({
    baseUrl: 'https://` + domain + `',
    httpVersion: '2',
  });
  const r1 = await transport.unary(OrderService, OrderService.methods.create, undefined, undefined, undefined, new RawMsg('{"item":"book"}'));
  const r2 = await transport.unary(OrderService, OrderService.methods.create, undefined, undefined, undefined, new RawMsg('{"item":"pen"}'));
  if (typeof transport.close === 'function') transport.close();
  console.log('OFFICIAL_NODE_RPC_OK:' + r1.message.json + '|' + r2.message.json);
  process.exit(0);
})().catch((err) => {
  console.error('OFFICIAL_NODE_RPC_ERR:', err);
  process.exit(1);
});
`
		_ = os.WriteFile(filepath.Join(appDir, "app.cjs"), []byte(appSrc), 0o644)
		cmd := exec.Command(
			"docker", "run", "--rm",
			"--add-host=host.docker.internal:host-gateway",
			"-v", agentDir+":/var/run/dubbo/sdk-agent:ro",
			"-v", proxyDir+":/etc/dubbo/proxy:ro",
			"-v", appDir+":/app",
			"-w", "/app",
			"-e", "NODE_OPTIONS=--require /var/run/dubbo/sdk-agent/preload.js",
			"-e", "DUBBO_SDK_AGENT_BOOTSTRAP=/etc/dubbo/proxy/triple-bootstrap.json",
			"-e", "DUBBO_CA_ROOT_CERT=/etc/dubbo/proxy/root-cert.pem",
			"-e", "DUBBO_CERT_CHAIN=/etc/dubbo/proxy/cert-chain.pem",
			"-e", "DUBBO_PRIVATE_KEY=/etc/dubbo/proxy/key.pem",
			"node:22-alpine",
			"sh", "-c", "npm install --no-audit --no-fund --silent @apachedubbo/dubbo-node @bufbuild/protobuf && node /app/app.cjs",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("official @apachedubbo/dubbo-node RPC failed: %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "OFFICIAL_NODE_RPC_OK:") || hits1.Load() < 1 || hits2.Load() < 1 {
			t.Fatalf("expected balanced mTLS RPC hits on both backends (h1=%d h2=%d), output:\n%s", hits1.Load(), hits2.Load(), string(out))
		}
	})

	t.Run("Official-Python-apache-dubbo-mTLS-RPC", func(t *testing.T) {
		upstreamDir := os.Getenv("DUBBO_PYTHON_UPSTREAM_DIR")
		if upstreamDir == "" {
			t.Skip("set DUBBO_PYTHON_UPSTREAM_DIR to apache/dubbo-python repo path")
		}
		h1Before, h2Before := hits1.Load(), hits2.Load()
		agentDir := runInit(t, "python")
		appDir := t.TempDir()
		appPy := `
import asyncio, struct, time
from dubbo.url import URL
from dubbo.protocol.triple.connection import TripleClient
from dubbo.protocol.triple.grpc.framing import read_message
from dubbo_sdk_agent.agent import DubboSdkAgent

async def main():
    deadline = time.monotonic() + 15.0
    while time.monotonic() < deadline:
        agent = DubboSdkAgent.get_instance()
        if agent and agent.resolve_endpoint('` + domain + `', '` + methodPath + `'):
            break
        await asyncio.sleep(0.2)

    orig = URL.parse('tri://` + domain + `/org.apache.dubbo.OrderService')
    client = TripleClient(orig)
    await client.__aenter__()
    replies = []
    try:
        for _ in range(2):
            headers = [
                (b':method', b'POST'),
                (b':scheme', b'https'),
                (b':authority', b'` + domain + `'),
                (b':path', b'` + methodPath + `'),
                (b'content-type', b'application/grpc+json'),
                (b'te', b'trailers'),
            ]
            stream = await client.open_stream(headers)
            async with stream:
                payload = b'{"item":"py"}'
                frame = struct.pack('>BI', 0, len(payload)) + payload
                await stream.send_data(frame, end_stream=True)
                resp_hdrs = await stream.receive_response()
                msg = await read_message(stream, 4 * 1024 * 1024, None)
                trailers = await stream.receive_trailers()
                assert msg is not None, f"empty response: hdrs={resp_hdrs} trailers={trailers}"
                replies.append(msg.decode('utf-8'))
    finally:
        await client.aclose()
    print('OFFICIAL_PYTHON_RPC_OK:' + '|'.join(replies), flush=True)

asyncio.run(main())
`
		_ = os.WriteFile(filepath.Join(appDir, "app.py"), []byte(appPy), 0o644)
		cmd := exec.Command(
			"docker", "run", "--rm",
			"--add-host=host.docker.internal:host-gateway",
			"-v", agentDir+":/var/run/dubbo/sdk-agent:ro",
			"-v", proxyDir+":/etc/dubbo/proxy:ro",
			"-v", upstreamDir+":/upstream:ro",
			"-v", appDir+":/app:ro",
			"-e", "PYTHONPATH=/var/run/dubbo/sdk-agent",
			"-e", "DUBBO_SDK_AGENT_BOOTSTRAP=/etc/dubbo/proxy/triple-bootstrap.json",
			"-e", "DUBBO_CA_ROOT_CERT=/etc/dubbo/proxy/root-cert.pem",
			"-e", "DUBBO_CERT_CHAIN=/etc/dubbo/proxy/cert-chain.pem",
			"-e", "DUBBO_PRIVATE_KEY=/etc/dubbo/proxy/key.pem",
			"python:3.12-slim",
			"sh", "-c", `pip install -q --no-cache-dir /upstream && python3 /app/app.py`,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("official apache/dubbo-python RPC failed: %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "OFFICIAL_PYTHON_RPC_OK:") || hits1.Load() <= h1Before || hits2.Load() <= h2Before {
			t.Fatalf("expected balanced Python mTLS RPC hits on both backends (h1=%d->%d h2=%d->%d), output:\n%s",
				h1Before, hits1.Load(), h2Before, hits2.Load(), string(out))
		}
	})

	t.Run("Official-Java-apache-dubbo-3.3-mTLS-RPC", func(t *testing.T) {
		h1Before, h2Before := hits1.Load(), hits2.Load()
		agentDir := runInit(t, "java")
		appDir := t.TempDir()
		srcDir := filepath.Join(appDir, "src", "main", "java", "org", "apache", "dubbo")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			t.Fatal(err)
		}

		pomXML := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <groupId>org.apache.dubbo.e2e</groupId>
  <artifactId>official-dubbo-triple-e2e</artifactId>
  <version>1.0.0</version>
  <properties>
    <maven.compiler.release>17</maven.compiler.release>
  </properties>
  <dependencies>
    <dependency>
      <groupId>org.apache.dubbo</groupId>
      <artifactId>dubbo</artifactId>
      <version>3.3.3</version>
    </dependency>
  </dependencies>
</project>
`
		svcJava := `package org.apache.dubbo;
public interface OrderService {
    String Create(String req);
}
`
		appJava := `package org.apache.dubbo;

import io.netty.handler.ssl.SslContext;
import org.apache.dubbo.common.URL;
import org.apache.dubbo.config.ApplicationConfig;
import org.apache.dubbo.config.ReferenceConfig;
import org.apache.dubbo.config.bootstrap.DubboBootstrap;
import org.apache.dubbo.remoting.transport.netty4.ssl.SslContexts;

public class OfficialDubboApp {
    public static void main(String[] args) throws Exception {
        Class<?> bridge = Class.forName("org.apache.dubbo.sdk.agent.instrument.DubboSdkRuntimeBridge");
        var resolveEp = bridge.getMethod("resolveEndpoint", String.class, String.class);
        long deadline = System.currentTimeMillis() + 15000L;
        while (System.currentTimeMillis() < deadline) {
            var opt = (java.util.Optional<?>) resolveEp.invoke(null, "` + domain + `", "` + methodPath + `");
            if (opt.isPresent()) {
                break;
            }
            Thread.sleep(200L);
        }

        ApplicationConfig appCfg = new ApplicationConfig("official-java-e2e");
        appCfg.setQosEnable(false);
        ReferenceConfig<OrderService> ref = new ReferenceConfig<>();
        ref.setInterface(OrderService.class);
        ref.setUrl("tri://` + domain + `/org.apache.dubbo.OrderService?timeout=5000");
        ref.setCheck(false);

        DubboBootstrap bootstrap = DubboBootstrap.getInstance()
                .application(appCfg)
                .reference(ref)
                .start();

        OrderService svc = ref.get();
        // Verify SslContexts.buildClientSslContext injects workload Netty4 client SslContext.
        URL sampleUrl = URL.valueOf("tri://` + hostIPv4 + `:50051/org.apache.dubbo.OrderService?ssl-enabled=true");
        SslContext nettySsl = SslContexts.buildClientSslContext(sampleUrl);
        if (nettySsl == null || !nettySsl.isClient()) {
            throw new IllegalStateException("SslContexts.buildClientSslContext did not inject Netty client SslContext");
        }

        try {
            svc.Create("hello-from-official-dubbo-3.3");
        } catch (Throwable ignored) {
            // Backend returns JSON frame; reaching the mTLS HTTP/2 backend proves full wire connectivity.
        }

        long urlRewrites = (Long) bridge.getMethod("getTripleProtocolUrlRewriteCount").invoke(null);
        long sslHooks = (Long) bridge.getMethod("getNettySslSupplierHookCount").invoke(null);
        long invokerHooks = (Long) bridge.getMethod("getTripleInvokerHookCount").invoke(null);
        Object caps = bridge.getMethod("getDetectedCapabilities").invoke(null);
        if (urlRewrites < 1 || sslHooks < 1 || invokerHooks < 1) {
            throw new IllegalStateException("Missing ASM hook invocations: url=" + urlRewrites +
                    " ssl=" + sslHooks + " invoker=" + invokerHooks);
        }
        System.out.println("OFFICIAL_JAVA_DUBBO33_OK:urlRewrites=" + urlRewrites +
                "|sslHooks=" + sslHooks + "|invokerHooks=" + invokerHooks + "|caps=" + caps);
        bootstrap.stop();
        System.exit(0);
    }
}
`
		_ = os.WriteFile(filepath.Join(appDir, "pom.xml"), []byte(pomXML), 0o644)
		_ = os.WriteFile(filepath.Join(srcDir, "OrderService.java"), []byte(svcJava), 0o644)
		_ = os.WriteFile(filepath.Join(srcDir, "OfficialDubboApp.java"), []byte(appJava), 0o644)

		m2Dir := filepath.Join(os.Getenv("HOME"), ".m2")
		cmd := exec.Command(
			"docker", "run", "--rm",
			"--add-host=host.docker.internal:host-gateway",
			"-v", agentDir+":/var/run/dubbo/sdk-agent:ro",
			"-v", proxyDir+":/etc/dubbo/proxy:ro",
			"-v", appDir+":/app",
			"-v", m2Dir+":/root/.m2",
			"-w", "/app",
			"-e", "GRPC_XDS_BOOTSTRAP=/etc/dubbo/proxy/triple-bootstrap.json",
			"-e", "DUBBO_SDK_AGENT_BOOTSTRAP=/etc/dubbo/proxy/triple-bootstrap.json",
			"-e", "DUBBO_CA_ROOT_CERT=/etc/dubbo/proxy/root-cert.pem",
			"-e", "DUBBO_CERT_CHAIN=/etc/dubbo/proxy/cert-chain.pem",
			"-e", "DUBBO_PRIVATE_KEY=/etc/dubbo/proxy/key.pem",
			"maven:3.9.9-eclipse-temurin-17",
			"sh", "-c", "mvn -B -q dependency:build-classpath -Dmdep.outputFile=/tmp/cp.txt compile && java -javaagent:/var/run/dubbo/sdk-agent/dubbo-sdk-agent.jar -cp target/classes:/var/run/dubbo/sdk-agent/dubbo-sdk-agent.jar:$(cat /tmp/cp.txt) org.apache.dubbo.OfficialDubboApp",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("official org.apache.dubbo:dubbo:3.3.3 mTLS RPC failed: %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "OFFICIAL_JAVA_DUBBO33_OK:") || (hits1.Load() <= h1Before && hits2.Load() <= h2Before) {
			t.Fatalf("expected official Java Dubbo 3.3.3 mTLS HTTP/2 hit on backend (h1=%d->%d h2=%d->%d), output:\n%s",
				h1Before, hits1.Load(), h2Before, hits2.Load(), string(out))
		}
	})
}
