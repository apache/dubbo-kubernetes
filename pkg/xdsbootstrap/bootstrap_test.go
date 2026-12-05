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

package xdsbootstrap

import (
	"strings"
	"testing"

	pkgmodel "github.com/apache/dubbo-kubernetes/pkg/model"
)

func TestGenerateBootstrapUsesTLSForDirectDiscovery(t *testing.T) {
	bootstrap, err := GenerateBootstrap(GenerateBootstrapOptions{
		Node: &pkgmodel.Node{
			ID:       "inherent~10.0.0.1~app.default~default.svc.cluster.local",
			Metadata: &pkgmodel.BootstrapNodeMetadata{},
		},
		DiscoveryAddress: "dubbod.dubbo-system.svc:26012",
		CertDir:          "/etc/dubbo/proxy",
	})
	if err != nil {
		t.Fatalf("GenerateBootstrap() failed: %v", err)
	}
	if got, want := bootstrap.XDSServers[0].ChannelCreds[0].Type, "tls"; got != want {
		t.Fatalf("channel_creds type = %q, want %q", got, want)
	}
	if got, want := bootstrap.XDSServers[0].ServerFeatures[0], "xds_v3"; got != want {
		t.Fatalf("server feature = %q, want %q", got, want)
	}
	if bootstrap.Keepalive == nil {
		t.Fatalf("keepalive config is nil")
	}
	if !bootstrap.Keepalive.Enabled {
		t.Fatalf("keepalive enabled = false, want true")
	}
	if got, want := bootstrap.Keepalive.Time, DefaultKeepaliveTime.String(); got != want {
		t.Fatalf("keepalive time = %q, want %q", got, want)
	}
	if got, want := bootstrap.Keepalive.Timeout, DefaultKeepaliveTimeout.String(); got != want {
		t.Fatalf("keepalive timeout = %q, want %q", got, want)
	}
	if !bootstrap.Keepalive.PermitWithoutStream {
		t.Fatalf("keepalive permit_without_stream = false, want true")
	}

	cfg, ok := bootstrap.XDSServers[0].ChannelCreds[0].Config.(FileWatcherCertProviderConfig)
	if !ok {
		t.Fatalf("tls config type = %T, want FileWatcherCertProviderConfig", bootstrap.XDSServers[0].ChannelCreds[0].Config)
	}
	if got, want := cfg.CACertificateFile, "/etc/dubbo/proxy/root-cert.pem"; got != want {
		t.Fatalf("ca_certificate_file = %q, want %q", got, want)
	}
	if got, want := cfg.CertificateFile, "/etc/dubbo/proxy/cert-chain.pem"; got != want {
		t.Fatalf("certificate_file = %q, want %q", got, want)
	}
	if got, want := cfg.PrivateKeyFile, "/etc/dubbo/proxy/key.pem"; got != want {
		t.Fatalf("private_key_file = %q, want %q", got, want)
	}
}

func TestGenerateBootstrapUsesInsecureForUDS(t *testing.T) {
	bootstrap, err := GenerateBootstrap(GenerateBootstrapOptions{
		Node: &pkgmodel.Node{
			ID:       "inherent~10.0.0.1~app.default~default.svc.cluster.local",
			Metadata: &pkgmodel.BootstrapNodeMetadata{},
		},
		XdsUdsPath: "/tmp/xds.sock",
		CertDir:    "/etc/dubbo/proxy",
	})
	if err != nil {
		t.Fatalf("GenerateBootstrap() failed: %v", err)
	}
	if !strings.HasPrefix(bootstrap.XDSServers[0].ServerURI, "unix://") {
		t.Fatalf("server_uri = %q, want unix:// prefix", bootstrap.XDSServers[0].ServerURI)
	}
	if got, want := bootstrap.XDSServers[0].ChannelCreds[0].Type, "insecure"; got != want {
		t.Fatalf("channel_creds type = %q, want %q", got, want)
	}
}

func TestGenerateBootstrapIncludesTelemetryAndSDKAgent(t *testing.T) {
	bootstrap, err := GenerateBootstrap(GenerateBootstrapOptions{
		Node: &pkgmodel.Node{
			ID:       "inherent~10.0.0.1~app.default~default.svc.cluster.local",
			Metadata: &pkgmodel.BootstrapNodeMetadata{},
		},
		DiscoveryAddress: "dubbod.dubbo-system.svc:26012",
		CertDir:          "/etc/dubbo/proxy",
		Telemetry: &TelemetryConfig{
			TracingEnabled:   true,
			MetricsEnabled:   true,
			LoggingEnabled:   true,
			OTLPEndpoint:     "http://opentelemetry-collector.dubbo-system.svc:4317",
			OTLPLogsEndpoint: "http://opentelemetry-collector.dubbo-system.svc:4317",
			SamplingRatio:    0.25,
			ResourceAttributes: map[string]string{
				"env": "prod",
			},
		},
		SDKAgent: &SDKAgentConfig{
			Runtime: "java",
			Version: "0.5.0",
		},
	})
	if err != nil {
		t.Fatalf("GenerateBootstrap() failed: %v", err)
	}
	if bootstrap.Telemetry == nil || !bootstrap.Telemetry.TracingEnabled || bootstrap.Telemetry.SamplingRatio != 0.25 {
		t.Fatalf("unexpected telemetry config: %+v", bootstrap.Telemetry)
	}
	if bootstrap.SDKAgent == nil || bootstrap.SDKAgent.Runtime != "java" || bootstrap.SDKAgent.Version != "0.5.0" {
		t.Fatalf("unexpected sdk_agent config: %+v", bootstrap.SDKAgent)
	}
}
