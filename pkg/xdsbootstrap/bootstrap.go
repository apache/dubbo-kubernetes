//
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
	"encoding/json"
	"fmt"
	"github.com/apache/dubbo-kubernetes/pkg/file"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/apache/dubbo-kubernetes/pkg/model"

	"github.com/apache/dubbo-kubernetes/pkg/util/protomarshal"
	core "github.com/dubml/xds-api/core/v1"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
)

// Listener names and bootstrap JSON keys are shared wire contracts with the
// Triple runtime and gateway; retain their existing values.
const (
	ServerListenerNamePrefix    = "xds.dubbo.apache.org/grpc/lds/inbound/"
	ServerListenerNameTemplate  = ServerListenerNamePrefix + "%s"
	FileWatcherCertProviderName = "file_watcher"
	DefaultKeepaliveTime        = 30 * time.Second
	DefaultKeepaliveTimeout     = 10 * time.Second
)

type Bootstrap struct {
	XDSServers                 []XdsServer                    `json:"xds_servers,omitempty"`
	Node                       *core.Node                     `json:"node,omitempty"`
	CertProviders              map[string]CertificateProvider `json:"certificate_providers,omitempty"`
	Keepalive                  *KeepaliveConfig               `json:"dubbo_grpc_keepalive,omitempty"`
	ServerListenerNameTemplate string                         `json:"server_listener_resource_name_template,omitempty"`
	Telemetry                  *TelemetryConfig               `json:"telemetry,omitempty"`
	SDKAgent                   *SDKAgentConfig                `json:"sdk_agent,omitempty"`
}

type GenerateBootstrapOptions struct {
	Node             *model.Node
	XdsUdsPath       string
	DiscoveryAddress string
	CertDir          string
	Telemetry        *TelemetryConfig
	SDKAgent         *SDKAgentConfig
}

type TelemetryConfig struct {
	TracingEnabled     bool              `json:"tracing_enabled"`
	MetricsEnabled     bool              `json:"metrics_enabled"`
	LoggingEnabled     bool              `json:"logging_enabled"`
	OTLPEndpoint       string            `json:"otlp_endpoint,omitempty"`
	OTLPLogsEndpoint   string            `json:"otlp_logs_endpoint,omitempty"`
	SamplingRatio      float64           `json:"sampling_ratio,omitempty"`
	ResourceAttributes map[string]string `json:"resource_attributes,omitempty"`
}

type SDKAgentConfig struct {
	Runtime string `json:"runtime,omitempty"`
	Version string `json:"version,omitempty"`
}

type CertificateProvider struct {
	PluginName string `json:"plugin_name,omitempty"`
	Config     any    `json:"config,omitempty"`
}

type FileWatcherCertProviderConfig struct {
	CertificateFile   string          `json:"certificate_file,omitempty"`
	PrivateKeyFile    string          `json:"private_key_file,omitempty"`
	CACertificateFile string          `json:"ca_certificate_file,omitempty"`
	RefreshDuration   json.RawMessage `json:"refresh_interval,omitempty"`
}

type ChannelCreds struct {
	Type   string `json:"type,omitempty"`
	Config any    `json:"config,omitempty"`
}

type XdsServer struct {
	ServerURI      string         `json:"server_uri,omitempty"`
	ChannelCreds   []ChannelCreds `json:"channel_creds,omitempty"`
	ServerFeatures []string       `json:"server_features,omitempty"`
}

type KeepaliveConfig struct {
	Enabled             bool   `json:"enabled"`
	Time                string `json:"time"`
	Timeout             string `json:"timeout"`
	PermitWithoutStream bool   `json:"permit_without_stream"`
}

func DefaultKeepaliveConfig() *KeepaliveConfig {
	return &KeepaliveConfig{
		Enabled:             true,
		Time:                DefaultKeepaliveTime.String(),
		Timeout:             DefaultKeepaliveTimeout.String(),
		PermitWithoutStream: true,
	}
}

func GenerateBootstrap(opts GenerateBootstrapOptions) (*Bootstrap, error) {
	xdsMeta, err := extractMeta(opts.Node)
	if err != nil {
		return nil, fmt.Errorf("failed extracting xds metadata: %v", err)
	}

	serverURI := opts.DiscoveryAddress
	channelCreds := []ChannelCreds{{Type: "tls"}}
	if opts.XdsUdsPath != "" {
		// Convert to absolute path for unix socket
		absPath, err := filepath.Abs(opts.XdsUdsPath)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve absolute path for XdsUdsPath: %v", err)
		}
		// Use absolute path format for unix socket
		// gRPC client library expects unix://path format (two slashes) for absolute paths
		// Note: unix:///path (three slashes) is also valid but unix://path is more standard
		serverURI = fmt.Sprintf("unix://%s", absPath)
		channelCreds = []ChannelCreds{{Type: "insecure"}}
	} else if opts.CertDir != "" {
		refresh, err := protomarshal.Marshal(durationpb.New(15 * time.Minute))
		if err != nil {
			return nil, err
		}
		channelCreds = []ChannelCreds{{
			Type: "tls",
			Config: FileWatcherCertProviderConfig{
				PrivateKeyFile:    path.Join(opts.CertDir, "key.pem"),
				CertificateFile:   path.Join(opts.CertDir, "cert-chain.pem"),
				CACertificateFile: path.Join(opts.CertDir, "root-cert.pem"),
				RefreshDuration:   refresh,
			},
		}}
	}

	bootstrap := Bootstrap{
		XDSServers: []XdsServer{{
			ServerURI:      serverURI,
			ChannelCreds:   channelCreds,
			ServerFeatures: []string{"xds_v3"},
		}},
		Node: &core.Node{
			Id:       opts.Node.ID,
			Locality: opts.Node.Locality,
			Metadata: xdsMeta,
		},
		Keepalive:                  DefaultKeepaliveConfig(),
		ServerListenerNameTemplate: ServerListenerNameTemplate,
		Telemetry:                  opts.Telemetry,
		SDKAgent:                   opts.SDKAgent,
	}

	if opts.CertDir != "" {
		// TODO use a more appropriate interval
		refresh, err := protomarshal.Marshal(durationpb.New(15 * time.Minute))
		if err != nil {
			return nil, err
		}

		bootstrap.CertProviders = map[string]CertificateProvider{
			"default": {
				PluginName: "file_watcher",
				Config: FileWatcherCertProviderConfig{
					PrivateKeyFile:    path.Join(opts.CertDir, "key.pem"),
					CertificateFile:   path.Join(opts.CertDir, "cert-chain.pem"),
					CACertificateFile: path.Join(opts.CertDir, "root-cert.pem"),
					RefreshDuration:   refresh,
				},
			},
		}
	}

	return &bootstrap, nil
}

func GenerateBootstrapFile(opts GenerateBootstrapOptions, path string) (*Bootstrap, error) {
	bootstrap, err := GenerateBootstrap(opts)
	if err != nil {
		return nil, err
	}
	jsonData, err := json.MarshalIndent(bootstrap, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := file.AtomicWrite(path, jsonData, os.FileMode(0o644)); err != nil {
		return nil, fmt.Errorf("failed writing to %s: %v", path, err)
	}
	return bootstrap, nil
}

func (b *Bootstrap) FileWatcherProvider() *FileWatcherCertProviderConfig {
	if b == nil || b.CertProviders == nil {
		return nil
	}
	for _, provider := range b.CertProviders {
		if provider.PluginName == FileWatcherCertProviderName {
			cfg, ok := provider.Config.(FileWatcherCertProviderConfig)
			if !ok {
				return nil
			}
			return &cfg
		}
	}
	return nil
}

func (c *FileWatcherCertProviderConfig) FilePaths() []string {
	return []string{c.CertificateFile, c.PrivateKeyFile, c.CACertificateFile}
}

func (cp *CertificateProvider) UnmarshalJSON(data []byte) error {
	var dat map[string]*json.RawMessage
	if err := json.Unmarshal(data, &dat); err != nil {
		return err
	}
	*cp = CertificateProvider{}

	if pluginNameVal, ok := dat["plugin_name"]; ok {
		if err := json.Unmarshal(*pluginNameVal, &cp.PluginName); err != nil {
			return fmt.Errorf("failed parsing plugin_name in certificate_provider: %v", err)
		}
	} else {
		return fmt.Errorf("did not find plugin_name in certificate_provider")
	}

	if configVal, ok := dat["config"]; ok {
		var err error
		switch cp.PluginName {
		case FileWatcherCertProviderName:
			config := FileWatcherCertProviderConfig{}
			err = json.Unmarshal(*configVal, &config)
			cp.Config = config
		default:
			config := FileWatcherCertProviderConfig{}
			err = json.Unmarshal(*configVal, &config)
			cp.Config = config
		}
		if err != nil {
			return fmt.Errorf("failed parsing config in certificate_provider: %v", err)
		}
	} else {
		return fmt.Errorf("did not find config in certificate_provider")
	}

	return nil
}

func extractMeta(node *model.Node) (*structpb.Struct, error) {
	bytes, err := json.Marshal(node.Metadata)
	if err != nil {
		return nil, err
	}
	rawMeta := map[string]any{}
	if err := json.Unmarshal(bytes, &rawMeta); err != nil {
		return nil, err
	}

	// Fix ClusterName oneof field in PROXY_CONFIG to be a string instead of object
	// This is needed because dubbo-discovery expects ClusterName as a string, not a oneof object
	if proxyConfigRaw, ok := rawMeta["PROXY_CONFIG"].(map[string]any); ok {
		if clusterNameRaw, ok := proxyConfigRaw["ClusterName"].(map[string]any); ok {
			// Convert {"ServiceCluster": "dubbo-proxy"} to just "dubbo-proxy"
			if serviceCluster, ok := clusterNameRaw["ServiceCluster"].(string); ok {
				proxyConfigRaw["ClusterName"] = serviceCluster
			}
		}
	}

	xdsMeta, err := structpb.NewStruct(rawMeta)
	if err != nil {
		return nil, err
	}
	return xdsMeta, nil
}
