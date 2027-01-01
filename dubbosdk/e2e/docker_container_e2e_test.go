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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/url"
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
	"github.com/apache/dubbo-kubernetes/pkg/config/host"
	"github.com/apache/dubbo-kubernetes/pkg/config/mesh"
	"github.com/apache/dubbo-kubernetes/pkg/config/mesh/meshwatcher"
	"github.com/apache/dubbo-kubernetes/pkg/config/protocol"
	"github.com/apache/dubbo-kubernetes/pkg/config/schema/collections"
	"github.com/apache/dubbo-kubernetes/pkg/kube/krt"
	pkgmodel "github.com/apache/dubbo-kubernetes/pkg/model"
	"github.com/apache/dubbo-kubernetes/pkg/security"
	"github.com/apache/dubbo-kubernetes/pkg/xdsbootstrap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

type containerE2EMTLSBundle struct {
	rootPEM   []byte
	serverTLS *tls.Config
	clientPEM []byte
	clientKey []byte
}

func generateContainerMTLSBundle(t *testing.T) *containerE2EMTLSBundle {
	return generateContainerMTLSBundleWithSANs(t, nil, nil)
}

func generateContainerMTLSBundleWithSANs(t *testing.T, extraDNS []string, extraIPs []net.IP) *containerE2EMTLSBundle {
	t.Helper()
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "dubbo-e2e-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	rootPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	issueLeaf := func(serial int64, cn string, dnsNames []string, ips []net.IP, spiffe string, extUsage x509.ExtKeyUsage) ([]byte, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate leaf key: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage:  []x509.ExtKeyUsage{extUsage},
			DNSNames:     dnsNames,
			IPAddresses:  ips,
		}
		if spiffe != "" {
			u, err := url.Parse(spiffe)
			if err != nil {
				t.Fatalf("parse spiffe uri: %v", err)
			}
			tmpl.URIs = []*url.URL{u}
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatalf("create leaf cert: %v", err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("marshal leaf key: %v", err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		return certPEM, keyPEM
	}

	dnsNames := append([]string{"host.docker.internal", "dubbod.dubbo-system.svc", "localhost"}, extraDNS...)
	ipAddrs := append([]net.IP{net.ParseIP("127.0.0.1")}, extraIPs...)
	srvCertPEM, srvKeyPEM := issueLeaf(
		2, "dubbod.dubbo-system.svc",
		dnsNames,
		ipAddrs,
		"spiffe://cluster.local/ns/dubbo-system/sa/dubbod",
		x509.ExtKeyUsageServerAuth,
	)
	cliCertPEM, cliKeyPEM := issueLeaf(
		3, "frontend.shop.svc.cluster.local",
		[]string{"frontend.shop.svc.cluster.local"},
		nil,
		"spiffe://cluster.local/ns/shop/sa/frontend",
		x509.ExtKeyUsageClientAuth,
	)

	srvPair, err := tls.X509KeyPair(srvCertPEM, srvKeyPEM)
	if err != nil {
		t.Fatalf("load server keypair: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(rootPEM)

	return &containerE2EMTLSBundle{
		rootPEM: rootPEM,
		serverTLS: &tls.Config{
			Certificates: []tls.Certificate{srvPair},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    pool,
			NextProtos:   []string{"h2"},
			MinVersion:   tls.VersionTLS12,
		},
		clientPEM: cliCertPEM,
		clientKey: cliKeyPEM,
	}
}

// TestDockerInitContainerAndMultiRuntimeE2E validates the full Kubernetes webhook
// injection contract inside real Linux Docker containers:
//  1. dubbo-sdk-agent initContainer (USER 65532:65532) copies java/nodejs/python
//     agent bundles into shared emptyDir-equivalent volumes.
//  2. Real eclipse-temurin:17-jre, node:22-alpine, and python:3.12-alpine containers
//     auto-load the injected agent via JAVA_TOOL_OPTIONS, NODE_OPTIONS, and PYTHONPATH
//     (zero application init code) and complete mTLS HTTP/2 Protobuf ADS sync
//     (LDS->RDS->CDS->EDS) against a live dubbod DiscoveryServer.
func TestDockerInitContainerAndMultiRuntimeE2E(t *testing.T) {
	if os.Getenv("DUBBO_DOCKER_E2E") != "1" {
		t.Skip("set DUBBO_DOCKER_E2E=1 to run Docker container E2E tests")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not installed")
	}
	if out, err := exec.Command("docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		t.Skipf("docker daemon unavailable: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	_, thisFile, _, _ := runtime.Caller(0)
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))

	agentImage := os.Getenv("DUBBO_SDK_AGENT_IMAGE")
	if agentImage == "" {
		agentImage = "dubml/dubbo-sdk-agent:e2e-test"
		buildCmd := exec.Command(
			"docker", "build",
			"--platform", "linux/"+runtime.GOARCH,
			"-f", filepath.Join(repoRoot, "dubbosdk", "docker", "dockerfile.agent"),
			"-t", agentImage,
			repoRoot,
		)
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("build dubbo-sdk-agent image failed: %v\n%s", err, string(out))
		}
	}

	const (
		serviceHost = "order.shop.svc.cluster.local"
		domain      = "order.shop.svc.cluster.local:50051"
		methodPath  = "/org.apache.dubbo.OrderService/Create"
		wantAddr    = "10.244.7.42:50051"
	)

	certs := generateContainerMTLSBundle(t)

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

	grpcSrv := grpc.NewServer(grpc.Creds(credentials.NewTLS(certs.serverTLS)))
	ds.Register(grpcSrv)
	lis, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = grpcSrv.Serve(lis) }()
	defer grpcSrv.Stop()

	_, port, _ := net.SplitHostPort(lis.Addr().String())
	discoveryAddr := fmt.Sprintf("host.docker.internal:%s", port)

	// Stage /etc/dubbo/proxy contents using the production xdsbootstrap generator.
	proxyDir := t.TempDir()
	_ = os.Chmod(proxyDir, 0o755)
	if err := os.WriteFile(filepath.Join(proxyDir, "root-cert.pem"), certs.rootPEM, 0o644); err != nil {
		t.Fatalf("write root-cert.pem: %v", err)
	}
	if err := os.WriteFile(filepath.Join(proxyDir, "cert-chain.pem"), certs.clientPEM, 0o644); err != nil {
		t.Fatalf("write cert-chain.pem: %v", err)
	}
	if err := os.WriteFile(filepath.Join(proxyDir, "key.pem"), certs.clientKey, 0o644); err != nil {
		t.Fatalf("write key.pem: %v", err)
	}

	if _, err := xdsbootstrap.GenerateBootstrapFile(xdsbootstrap.GenerateBootstrapOptions{
		Node: &pkgmodel.Node{
			ID: "inherent~10.244.0.99~container-e2e.shop~shop.svc.cluster.local",
			Metadata: &pkgmodel.BootstrapNodeMetadata{
				NodeMetadata: pkgmodel.NodeMetadata{
					Namespace: "shop",
				},
			},
		},
		DiscoveryAddress: discoveryAddr,
		CertDir:          "/etc/dubbo/proxy",
	}, filepath.Join(proxyDir, "triple-bootstrap.json")); err != nil {
		t.Fatalf("xdsbootstrap.GenerateBootstrapFile: %v", err)
	}

	runInitContainer := func(t *testing.T, rt string) string {
		t.Helper()
		agentDir := t.TempDir()
		// Kubernetes emptyDir is writable by non-root USER 65532:65532.
		if err := os.Chmod(agentDir, 0o777); err != nil {
			t.Fatalf("chmod agentDir: %v", err)
		}
		cmd := exec.Command(
			"docker", "run", "--rm",
			"-e", "DUBBO_SDK_AGENT_RUNTIME="+rt,
			"-v", agentDir+":/var/run/dubbo/sdk-agent",
			agentImage,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("initContainer (%s) failed: %v\n%s", rt, err, string(out))
		}
		return agentDir
	}

	t.Run("Java-Container-AutoInject-mTLS", func(t *testing.T) {
		agentDir := runInitContainer(t, "java")
		if _, err := os.Stat(filepath.Join(agentDir, "dubbo-sdk-agent.jar")); err != nil {
			t.Fatalf("initContainer did not copy dubbo-sdk-agent.jar: %v", err)
		}
		probeDir := t.TempDir()
		probeSrc := `import org.apache.dubbo.sdk.agent.instrument.DubboSdkRuntimeBridge;
public class ContainerJavaProbe {
    public static void main(String[] args) throws Exception {
        long deadline = System.currentTimeMillis() + 15000L;
        while (System.currentTimeMillis() < deadline) {
            var ep = DubboSdkRuntimeBridge.resolveEndpoint("` + domain + `", "` + methodPath + `");
            if (ep.isPresent()) {
                if (DubboSdkRuntimeBridge.getSslContext().isEmpty()) {
                    throw new IllegalStateException("missing mTLS SSLContext");
                }
                System.out.println("JAVA_CONTAINER_OK:" + ep.get().address());
                return;
            }
            Thread.sleep(200L);
        }
        throw new IllegalStateException("timed out waiting for mTLS ADS endpoint resolution");
    }
}
`
		if err := os.WriteFile(filepath.Join(probeDir, "ContainerJavaProbe.java"), []byte(probeSrc), 0o644); err != nil {
			t.Fatalf("write ContainerJavaProbe.java: %v", err)
		}

		javaImage := os.Getenv("DUBBO_E2E_JAVA_IMAGE")
		if javaImage == "" {
			javaImage = "maven:3.9.9-eclipse-temurin-17"
		}
		cmd := exec.Command(
			"docker", "run", "--rm",
			"--add-host=host.docker.internal:host-gateway",
			"-v", agentDir+":/var/run/dubbo/sdk-agent:ro",
			"-v", proxyDir+":/etc/dubbo/proxy:ro",
			"-v", probeDir+":/work",
			"-w", "/work",
			"-e", "JAVA_TOOL_OPTIONS=-javaagent:/var/run/dubbo/sdk-agent/dubbo-sdk-agent.jar",
			"-e", "GRPC_XDS_BOOTSTRAP=/etc/dubbo/proxy/triple-bootstrap.json",
			"-e", "DUBBO_SDK_AGENT_BOOTSTRAP=/etc/dubbo/proxy/triple-bootstrap.json",
			"-e", "DUBBO_CA_ROOT_CERT=/etc/dubbo/proxy/root-cert.pem",
			"-e", "DUBBO_CERT_CHAIN=/etc/dubbo/proxy/cert-chain.pem",
			"-e", "DUBBO_PRIVATE_KEY=/etc/dubbo/proxy/key.pem",
			javaImage,
			"sh", "-c", "javac -cp /var/run/dubbo/sdk-agent/dubbo-sdk-agent.jar ContainerJavaProbe.java && java ContainerJavaProbe",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Java container E2E failed: %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "JAVA_CONTAINER_OK:"+wantAddr) {
			t.Fatalf("unexpected Java container output: %s", string(out))
		}
	})

	t.Run("Java-Container-XdsTransport-ASM-mTLS", func(t *testing.T) {
		agentDir := runInitContainer(t, "java")
		workDir := t.TempDir()
		xdsDir := filepath.Join(workDir, "org", "apache", "dubbo", "xds", "transport")
		triDir := filepath.Join(workDir, "org", "apache", "dubbo", "rpc", "protocol", "tri")
		if err := os.MkdirAll(xdsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(triDir, 0o755); err != nil {
			t.Fatal(err)
		}
		xdsTransportSrc := `package org.apache.dubbo.xds.transport;
import javax.net.ssl.SSLContext;
public class XdsTransport {
    public static class Builder {
        public SSLContext injectedSslContext;
        public Builder useTransportSecurity() { return this; }
        public Builder sslContext(SSLContext ctx) { this.injectedSslContext = ctx; return this; }
    }
    public static Builder connect() {
        Builder builder = new Builder();
        builder.useTransportSecurity();
        return builder;
    }
}
`
		tripleInvokerSrc := `package org.apache.dubbo.rpc.protocol.tri;
public class TripleInvoker {
    public String doInvoke() { return "ok"; }
}
`
		mainSrc := `import org.apache.dubbo.sdk.agent.instrument.DubboSdkRuntimeBridge;
import org.apache.dubbo.xds.transport.XdsTransport;
import org.apache.dubbo.rpc.protocol.tri.TripleInvoker;
public class AsmContainerProbe {
    public static void main(String[] args) throws Exception {
        if (!"/etc/dubbo/proxy/triple-bootstrap.json".equals(System.getenv("GRPC_XDS_BOOTSTRAP"))) {
            throw new IllegalStateException("GRPC_XDS_BOOTSTRAP not set");
        }
        XdsTransport.Builder b = XdsTransport.connect();
        if (b.injectedSslContext == null) {
            throw new IllegalStateException("ASM hook did not inject SSLContext into XdsTransport");
        }
        new TripleInvoker().doInvoke();
        if (DubboSdkRuntimeBridge.getXdsTransportTlsHookCount() < 1 ||
            DubboSdkRuntimeBridge.getTripleInvokerHookCount() < 1) {
            throw new IllegalStateException("ASM hook counters did not increment");
        }
        var caps = DubboSdkRuntimeBridge.getDetectedCapabilities();
        if (!caps.contains("dubbo-xds") || !caps.contains("dubbo-triple")) {
            throw new IllegalStateException("missing detected capabilities: " + caps);
        }
        System.out.println("JAVA_ASM_CONTAINER_OK:" + caps);
    }
}
`
		if err := os.WriteFile(filepath.Join(xdsDir, "XdsTransport.java"), []byte(xdsTransportSrc), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(triDir, "TripleInvoker.java"), []byte(tripleInvokerSrc), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "AsmContainerProbe.java"), []byte(mainSrc), 0o644); err != nil {
			t.Fatal(err)
		}

		javaImage := os.Getenv("DUBBO_E2E_JAVA_IMAGE")
		if javaImage == "" {
			javaImage = "maven:3.9.9-eclipse-temurin-17"
		}
		cmd := exec.Command(
			"docker", "run", "--rm",
			"--add-host=host.docker.internal:host-gateway",
			"-v", agentDir+":/var/run/dubbo/sdk-agent:ro",
			"-v", proxyDir+":/etc/dubbo/proxy:ro",
			"-v", workDir+":/work",
			"-w", "/work",
			"-e", "JAVA_TOOL_OPTIONS=-javaagent:/var/run/dubbo/sdk-agent/dubbo-sdk-agent.jar",
			"-e", "GRPC_XDS_BOOTSTRAP=/etc/dubbo/proxy/triple-bootstrap.json",
			"-e", "DUBBO_SDK_AGENT_BOOTSTRAP=/etc/dubbo/proxy/triple-bootstrap.json",
			"-e", "DUBBO_CA_ROOT_CERT=/etc/dubbo/proxy/root-cert.pem",
			"-e", "DUBBO_CERT_CHAIN=/etc/dubbo/proxy/cert-chain.pem",
			"-e", "DUBBO_PRIVATE_KEY=/etc/dubbo/proxy/key.pem",
			javaImage,
			"sh", "-c", "javac -cp /var/run/dubbo/sdk-agent/dubbo-sdk-agent.jar org/apache/dubbo/xds/transport/XdsTransport.java org/apache/dubbo/rpc/protocol/tri/TripleInvoker.java AsmContainerProbe.java && java AsmContainerProbe",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Java ASM container E2E failed: %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "JAVA_ASM_CONTAINER_OK:") {
			t.Fatalf("unexpected Java ASM container output: %s", string(out))
		}
	})

	t.Run("NodeJS-Container-AutoInject-mTLS", func(t *testing.T) {
		agentDir := runInitContainer(t, "nodejs")
		if _, err := os.Stat(filepath.Join(agentDir, "preload.js")); err != nil {
			t.Fatalf("initContainer did not copy preload.js: %v", err)
		}
		script := `
(async () => {
  const deadline = Date.now() + 15000;
  while (Date.now() < deadline) {
    const agent = globalThis.__DUBBO_SDK_AGENT__;
    if (agent) {
      const ep = agent.resolveEndpoint(` + fmt.Sprintf("%q", domain) + `, ` + fmt.Sprintf("%q", methodPath) + `);
      if (ep) {
        const tlsOpts = agent.getTlsOptions();
        if (!tlsOpts || !tlsOpts.ca || !tlsOpts.cert || !tlsOpts.key) {
          throw new Error('missing mTLS credentials');
        }
        console.log('NODE_CONTAINER_OK:' + ep.host + ':' + ep.port);
        process.exit(0);
      }
    }
    await new Promise(r => setTimeout(r, 200));
  }
  console.error('timed out waiting for Node.js mTLS ADS resolution');
  process.exit(1);
})();
`
		cmd := exec.Command(
			"docker", "run", "--rm",
			"--add-host=host.docker.internal:host-gateway",
			"-v", agentDir+":/var/run/dubbo/sdk-agent:ro",
			"-v", proxyDir+":/etc/dubbo/proxy:ro",
			"-e", "NODE_OPTIONS=--require /var/run/dubbo/sdk-agent/preload.js",
			"-e", "DUBBO_SDK_AGENT_BOOTSTRAP=/etc/dubbo/proxy/triple-bootstrap.json",
			"-e", "DUBBO_CA_ROOT_CERT=/etc/dubbo/proxy/root-cert.pem",
			"-e", "DUBBO_CERT_CHAIN=/etc/dubbo/proxy/cert-chain.pem",
			"-e", "DUBBO_PRIVATE_KEY=/etc/dubbo/proxy/key.pem",
			"node:22-alpine",
			"node", "-e", script,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Node.js container E2E failed: %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "NODE_CONTAINER_OK:"+wantAddr) {
			t.Fatalf("unexpected Node.js container output: %s", string(out))
		}
	})

	t.Run("Python-Container-AutoInject-mTLS", func(t *testing.T) {
		agentDir := runInitContainer(t, "python")
		if _, err := os.Stat(filepath.Join(agentDir, "sitecustomize.py")); err != nil {
			t.Fatalf("initContainer did not copy sitecustomize.py: %v", err)
		}
		script := `
import sys, time
from dubbo_sdk_agent.agent import DubboSdkAgent

deadline = time.monotonic() + 15.0
while time.monotonic() < deadline:
    agent = DubboSdkAgent.get_instance()
    if agent is not None:
        ep = agent.resolve_endpoint(` + fmt.Sprintf("%q", domain) + `, ` + fmt.Sprintf("%q", methodPath) + `)
        if ep is not None:
            if agent.get_ssl_context() is None:
                raise RuntimeError("missing mTLS SSLContext")
            print(f"PYTHON_CONTAINER_OK:{ep.host}:{ep.port}", flush=True)
            sys.exit(0)
    time.sleep(0.2)
raise SystemExit("timed out waiting for Python mTLS ADS resolution")
`
		cmd := exec.Command(
			"docker", "run", "--rm",
			"--add-host=host.docker.internal:host-gateway",
			"-v", agentDir+":/var/run/dubbo/sdk-agent:ro",
			"-v", proxyDir+":/etc/dubbo/proxy:ro",
			"-e", "PYTHONPATH=/var/run/dubbo/sdk-agent",
			"-e", "DUBBO_SDK_AGENT_BOOTSTRAP=/etc/dubbo/proxy/triple-bootstrap.json",
			"-e", "DUBBO_CA_ROOT_CERT=/etc/dubbo/proxy/root-cert.pem",
			"-e", "DUBBO_CERT_CHAIN=/etc/dubbo/proxy/cert-chain.pem",
			"-e", "DUBBO_PRIVATE_KEY=/etc/dubbo/proxy/key.pem",
			"python:3.12-alpine",
			"python3", "-c", script,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Python container E2E failed: %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "PYTHON_CONTAINER_OK:"+wantAddr) {
			t.Fatalf("unexpected Python container output: %s", string(out))
		}
	})

	t.Run("NodeJS-Container-ESM-Hook-mTLS", func(t *testing.T) {
		agentDir := runInitContainer(t, "nodejs")
		appDir := t.TempDir()
		pkgDir := filepath.Join(appDir, "node_modules", "@apachedubbo", "dubbo-node")
		if err := os.MkdirAll(pkgDir, 0o755); err != nil {
			t.Fatalf("mkdir pkgDir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"name":"@apachedubbo/dubbo-node","type":"module","exports":"./index.mjs"}`), 0o644); err != nil {
			t.Fatalf("write package.json: %v", err)
		}
		if err := os.WriteFile(filepath.Join(pkgDir, "index.mjs"), []byte(`export function createTripleTransport(opts) { return { opts }; }`), 0o644); err != nil {
			t.Fatalf("write index.mjs: %v", err)
		}
		appSrc := `
import { createTripleTransport } from '@apachedubbo/dubbo-node';
const deadline = Date.now() + 15000;
while (Date.now() < deadline) {
  const agent = globalThis.__DUBBO_SDK_AGENT__;
  if (agent && agent.resolveEndpoint(` + fmt.Sprintf("%q", domain) + `, ` + fmt.Sprintf("%q", methodPath) + `)) {
    const t = createTripleTransport({ baseUrl: 'https://` + domain + `' });
    if (t.opts.baseUrl === 'https://` + wantAddr + `' &&
        t.opts.nodeOptions?.servername === '` + serviceHost + `' &&
        t.opts.nodeOptions?.ca && t.opts.nodeOptions?.cert && t.opts.nodeOptions?.key &&
        agent.getDetectedCapabilities().includes('dubbo-js-node')) {
      console.log('NODE_ESM_OK:' + t.opts.baseUrl + '|sni=' + t.opts.nodeOptions.servername);
      process.exit(0);
    }
    throw new Error('unexpected transport options: ' + JSON.stringify({ baseUrl: t.opts.baseUrl, servername: t.opts.nodeOptions?.servername }));
  }
  await new Promise(r => setTimeout(r, 200));
}
throw new Error('timed out waiting for ESM mTLS ADS sync');
`
		if err := os.WriteFile(filepath.Join(appDir, "app.mjs"), []byte(appSrc), 0o644); err != nil {
			t.Fatalf("write app.mjs: %v", err)
		}
		cmd := exec.Command(
			"docker", "run", "--rm",
			"--add-host=host.docker.internal:host-gateway",
			"-v", agentDir+":/var/run/dubbo/sdk-agent:ro",
			"-v", proxyDir+":/etc/dubbo/proxy:ro",
			"-v", appDir+":/app:ro",
			"-w", "/app",
			"-e", "NODE_OPTIONS=--require /var/run/dubbo/sdk-agent/preload.js",
			"-e", "DUBBO_SDK_AGENT_BOOTSTRAP=/etc/dubbo/proxy/triple-bootstrap.json",
			"-e", "DUBBO_CA_ROOT_CERT=/etc/dubbo/proxy/root-cert.pem",
			"-e", "DUBBO_CERT_CHAIN=/etc/dubbo/proxy/cert-chain.pem",
			"-e", "DUBBO_PRIVATE_KEY=/etc/dubbo/proxy/key.pem",
			"node:22-alpine",
			"node", "/app/app.mjs",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Node.js ESM container E2E failed: %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "NODE_ESM_OK:https://"+wantAddr+"|sni="+serviceHost) {
			t.Fatalf("unexpected Node.js ESM container output: %s", string(out))
		}
	})

	t.Run("Python-Container-AutoPatch-URL-mTLS", func(t *testing.T) {
		agentDir := runInitContainer(t, "python")
		appDir := t.TempDir()
		tripleDir := filepath.Join(appDir, "dubbo", "protocol", "triple")
		if err := os.MkdirAll(tripleDir, 0o755); err != nil {
			t.Fatalf("mkdir tripleDir: %v", err)
		}
		for _, p := range []string{
			filepath.Join(appDir, "dubbo", "__init__.py"),
			filepath.Join(appDir, "dubbo", "protocol", "__init__.py"),
			filepath.Join(tripleDir, "__init__.py"),
		} {
			if err := os.WriteFile(p, []byte(""), 0o644); err != nil {
				t.Fatalf("write %s: %v", p, err)
			}
		}
		connPy := `
class URL:
    def __init__(self, host, port, path="", parameters=None, attributes=None):
        self.host = host
        self.port = port
        self.path = path
        self.parameters = dict(parameters or {})
        self.attributes = dict(attributes or {})
    def replace(self, **changes):
        return URL(
            host=changes.get("host", self.host),
            port=changes.get("port", self.port),
            path=changes.get("path", self.path),
            parameters=changes.get("parameters", self.parameters),
            attributes=changes.get("attributes", self.attributes),
        )

class TripleClient:
    def __init__(self, url):
        self.url = url
`
		if err := os.WriteFile(filepath.Join(tripleDir, "connection.py"), []byte(connPy), 0o644); err != nil {
			t.Fatalf("write connection.py: %v", err)
		}
		appPy := `
import sys, time
from dubbo_sdk_agent.agent import DubboSdkAgent
from dubbo.protocol.triple.connection import TripleClient, URL

deadline = time.monotonic() + 15.0
while time.monotonic() < deadline:
    agent = DubboSdkAgent.get_instance()
    if agent is not None and agent.resolve_endpoint(` + fmt.Sprintf("%q", domain) + `, ` + fmt.Sprintf("%q", methodPath) + `) is not None:
        cli = TripleClient(URL(` + fmt.Sprintf("%q", serviceHost) + `, 50051, "org.apache.dubbo.OrderService"))
        if (cli.url.host == "10.244.7.42" and cli.url.port == 50051 and
                cli.url.parameters.get("ssl-enabled") == "true" and
                cli.url.attributes.get("dubbo.ssl_context") is agent.get_ssl_context() and
                "dubbo-python-triple" in agent.detected_capabilities):
            print(f"PYTHON_URL_OK:{cli.url.host}:{cli.url.port}|ssl={cli.url.parameters.get('ssl-enabled')}", flush=True)
            sys.exit(0)
        raise RuntimeError(f"unexpected TripleClient url: host={cli.url.host} port={cli.url.port} params={cli.url.parameters}")
    time.sleep(0.2)
raise SystemExit("timed out waiting for Python auto-patch URL mTLS ADS sync")
`
		if err := os.WriteFile(filepath.Join(appDir, "app.py"), []byte(appPy), 0o644); err != nil {
			t.Fatalf("write app.py: %v", err)
		}
		cmd := exec.Command(
			"docker", "run", "--rm",
			"--add-host=host.docker.internal:host-gateway",
			"-v", agentDir+":/var/run/dubbo/sdk-agent:ro",
			"-v", proxyDir+":/etc/dubbo/proxy:ro",
			"-v", appDir+":/app:ro",
			"-w", "/app",
			"-e", "PYTHONPATH=/var/run/dubbo/sdk-agent:/app",
			"-e", "DUBBO_SDK_AGENT_BOOTSTRAP=/etc/dubbo/proxy/triple-bootstrap.json",
			"-e", "DUBBO_CA_ROOT_CERT=/etc/dubbo/proxy/root-cert.pem",
			"-e", "DUBBO_CERT_CHAIN=/etc/dubbo/proxy/cert-chain.pem",
			"-e", "DUBBO_PRIVATE_KEY=/etc/dubbo/proxy/key.pem",
			"python:3.12-alpine",
			"python3", "/app/app.py",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Python auto-patch URL container E2E failed: %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "PYTHON_URL_OK:"+wantAddr+"|ssl=true") {
			t.Fatalf("unexpected Python auto-patch output: %s", string(out))
		}
	})
}
