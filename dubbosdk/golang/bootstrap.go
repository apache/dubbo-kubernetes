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
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

const (
	DefaultXDSAddress    = "dubbod.dubbo-system.svc:26012"
	DefaultBootstrapPath = "/etc/dubbo/proxy/triple-bootstrap.json"
	DefaultCertDir       = "/etc/dubbo/proxy"
)

type BootstrapConfig struct {
	XDSServerURI   string
	NodeID         string
	TrustDomain    string
	Namespace      string
	CertChainPath  string
	PrivateKeyPath string
	RootCertPath   string
	TLSEnabled     bool
}

type rawBootstrap struct {
	XDSServers []struct {
		ServerURI    string `json:"server_uri"`
		ChannelCreds []struct {
			Type   string        `json:"type"`
			Config rawCertConfig `json:"config"`
		} `json:"channel_creds"`
	} `json:"xds_servers"`
	Node *struct {
		ID string `json:"id"`
	} `json:"node"`
	CertProviders map[string]struct {
		Config rawCertConfig `json:"config"`
	} `json:"certificate_providers"`
}

type rawCertConfig struct {
	CertificateFile   string `json:"certificate_file"`
	PrivateKeyFile    string `json:"private_key_file"`
	CACertificateFile string `json:"ca_certificate_file"`
}

func LoadBootstrapConfig(getenv func(string) string) (BootstrapConfig, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := BootstrapConfig{
		TrustDomain:    "cluster.local",
		Namespace:      "default",
		CertChainPath:  DefaultCertDir + "/cert-chain.pem",
		PrivateKeyPath: DefaultCertDir + "/key.pem",
		RootCertPath:   DefaultCertDir + "/root-cert.pem",
		TLSEnabled:     true,
	}

	bootstrapPath := firstNonBlank(
		getenv("DUBBO_SDK_AGENT_BOOTSTRAP"),
		getenv("TRIPLE_XDS_BOOTSTRAP"),
		DefaultBootstrapPath,
	)
	if bootstrapPath != "" {
		if data, err := os.ReadFile(bootstrapPath); err == nil {
			var raw rawBootstrap
			if err := json.Unmarshal(data, &raw); err != nil {
				return BootstrapConfig{}, fmt.Errorf("parse bootstrap %q: %w", bootstrapPath, err)
			}
			if len(raw.XDSServers) > 0 {
				srv := raw.XDSServers[0]
				if strings.TrimSpace(srv.ServerURI) != "" {
					cfg.XDSServerURI = strings.TrimSpace(srv.ServerURI)
				}
				if len(srv.ChannelCreds) > 0 {
					cred := srv.ChannelCreds[0]
					if cred.Type != "" {
						cfg.TLSEnabled = !strings.EqualFold(cred.Type, "insecure")
					}
					applyRawCertConfig(&cfg, cred.Config)
				}
			}
			if raw.Node != nil && strings.TrimSpace(raw.Node.ID) != "" {
				cfg.NodeID = strings.TrimSpace(raw.Node.ID)
			}
			if def, ok := raw.CertProviders["default"]; ok {
				applyRawCertConfig(&cfg, def.Config)
			}
		}
	}

	cfg.XDSServerURI = firstNonBlank(cfg.XDSServerURI, getenv("XDS_ADDRESS"), DefaultXDSAddress)
	cfg.TrustDomain = firstNonBlank(getenv("TRUST_DOMAIN"), getenv("DUBBO_META_MESH_ID"), cfg.TrustDomain)
	cfg.Namespace = firstNonBlank(getenv("POD_NAMESPACE"), cfg.Namespace)
	if cfg.NodeID == "" {
		ip := firstNonBlank(getenv("INSTANCE_IP"), "127.0.0.1")
		cfg.NodeID = fmt.Sprintf("inherent~%s~dubbo-app.%s~%s.svc.%s", ip, cfg.Namespace, cfg.Namespace, cfg.TrustDomain)
	}

	cfg.CertChainPath = firstNonBlank(getenv("DUBBO_CERT_CHAIN"), cfg.CertChainPath)
	cfg.PrivateKeyPath = firstNonBlank(getenv("DUBBO_PRIVATE_KEY"), cfg.PrivateKeyPath)
	cfg.RootCertPath = firstNonBlank(getenv("DUBBO_CA_ROOT_CERT"), cfg.RootCertPath)
	return cfg, nil
}

func applyRawCertConfig(cfg *BootstrapConfig, raw rawCertConfig) {
	if s := strings.TrimSpace(raw.CertificateFile); s != "" {
		cfg.CertChainPath = s
	}
	if s := strings.TrimSpace(raw.PrivateKeyFile); s != "" {
		cfg.PrivateKeyPath = s
	}
	if s := strings.TrimSpace(raw.CACertificateFile); s != "" {
		cfg.RootCertPath = s
	}
}

func firstNonBlank(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
