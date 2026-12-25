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

// Package dubbogo adapts dubbosdk/golang's live ADS client and hot-reloading
// mTLS CertificateManager to Apache Dubbo-go (dubbo.apache.org/dubbo-go/v3)
// service discovery and Triple HTTP/2 TLS transport contracts.
package dubbogo

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"

	sdkagent "github.com/apache/dubbo-kubernetes/dubbosdk/golang"
	"golang.org/x/net/http2"
)

// ServiceInstance mirrors apache/dubbo-go registry.ServiceInstance fields so
// Dubbo-go registries/directories can consume xDS endpoints directly without
// coupling this module to dubbo-go's dependency tree.
type ServiceInstance struct {
	ID          string
	ServiceName string
	Host        string
	Port        int
	Enable      bool
	Healthy     bool
	Weight      int
	Metadata    map[string]string
}

// InstancesChangedListener receives live endpoint updates whenever dubbod pushes
// a new ADS snapshot.
type InstancesChangedListener func(serviceName string, instances []ServiceInstance)

// DiscoveryAdapter bridges TripleXdsClient live ADS watches into Dubbo-go style
// service discovery instances and listener notifications.
type DiscoveryAdapter struct {
	client *sdkagent.TripleXdsClient

	mu          sync.RWMutex
	subscribers map[string][]InstancesChangedListener
	lastBySvc   map[string][]ServiceInstance
}

func NewDiscoveryAdapter(client *sdkagent.TripleXdsClient) *DiscoveryAdapter {
	a := &DiscoveryAdapter{
		client:      client,
		subscribers: map[string][]InstancesChangedListener{},
		lastBySvc:   map[string][]ServiceInstance{},
	}
	if client != nil {
		client.OnSnapshot(a.onSnapshot)
	}
	return a
}

// Subscribe registers a listener for a service domain (e.g. "order.shop.svc.cluster.local:50051")
// and immediately delivers any currently cached instances.
func (a *DiscoveryAdapter) Subscribe(serviceDomain string, listener InstancesChangedListener) {
	if listener == nil {
		return
	}
	a.mu.Lock()
	a.subscribers[serviceDomain] = append(a.subscribers[serviceDomain], listener)
	existing := cloneInstances(a.lastBySvc[serviceDomain])
	a.mu.Unlock()
	if len(existing) > 0 {
		listener(serviceDomain, existing)
	}
}

// GetInstances returns the current healthy+unhealthy instances resolved from the latest xDS snapshot.
func (a *DiscoveryAdapter) GetInstances(serviceDomain, path string) []ServiceInstance {
	if a.client == nil {
		return nil
	}
	snap := a.client.Snapshot()
	return instancesForDomain(snap, serviceDomain, path)
}

// SelectEndpoint selects a single healthy weighted endpoint for a Triple invocation.
func (a *DiscoveryAdapter) SelectEndpoint(serviceDomain, path string) (sdkagent.Endpoint, bool) {
	if a.client == nil {
		return sdkagent.Endpoint{}, false
	}
	return a.client.ResolveTarget(serviceDomain, path)
}

func (a *DiscoveryAdapter) onSnapshot(snap *sdkagent.XdsSnapshot) {
	a.mu.Lock()
	domains := make([]string, 0, len(a.subscribers))
	for d := range a.subscribers {
		domains = append(domains, d)
	}
	a.mu.Unlock()

	for _, domain := range domains {
		instances := instancesForDomain(snap, domain, "/")
		a.mu.Lock()
		a.lastBySvc[domain] = instances
		listeners := append([]InstancesChangedListener(nil), a.subscribers[domain]...)
		a.mu.Unlock()
		for _, fn := range listeners {
			fn(domain, cloneInstances(instances))
		}
	}
}

func instancesForDomain(snap *sdkagent.XdsSnapshot, serviceDomain, path string) []ServiceInstance {
	if snap == nil {
		return nil
	}
	clusterName, ok := snap.ResolveCluster(serviceDomain, path)
	if !ok {
		return nil
	}
	eps := snap.EndpointsByCluster[clusterName]
	out := make([]ServiceInstance, 0, len(eps))
	for _, ep := range eps {
		w := ep.Weight
		if w <= 0 {
			w = 1
		}
		out = append(out, ServiceInstance{
			ID:          fmt.Sprintf("%s:%d", ep.Host, ep.Port),
			ServiceName: serviceDomain,
			Host:        ep.Host,
			Port:        ep.Port,
			Enable:      true,
			Healthy:     ep.Healthy,
			Weight:      w,
			Metadata: map[string]string{
				"protocol": "tri",
				"cluster":  clusterName,
				"version":  snap.Version,
			},
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func cloneInstances(in []ServiceInstance) []ServiceInstance {
	if len(in) == 0 {
		return nil
	}
	out := make([]ServiceInstance, len(in))
	copy(out, in)
	return out
}

// TLSProvider supplies hot-reloading mTLS tls.Config instances for both
// Dubbo-go Triple clients and servers.
type TLSProvider struct {
	cm *sdkagent.CertificateManager
}

func NewTLSProvider(cm *sdkagent.CertificateManager) *TLSProvider {
	return &TLSProvider{cm: cm}
}

// ClientTLSConfig returns a dynamic mTLS client tls.Config configured for HTTP/2 ("h2").
func (p *TLSProvider) ClientTLSConfig(serverName string) *tls.Config {
	if p == nil || p.cm == nil {
		return nil
	}
	base := p.cm.TLSConfig()
	base.NextProtos = []string{"h2"}
	if strings.TrimSpace(serverName) != "" {
		base.ServerName = serverName
	}
	return base
}

// ServerTLSConfig returns a dynamic mTLS server tls.Config requiring and verifying
// client workload certificates against the active Dubbo CA root pool.
func (p *TLSProvider) ServerTLSConfig() *tls.Config {
	if p == nil || p.cm == nil {
		return nil
	}
	base := p.cm.TLSConfig()
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2"},
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  base.RootCAs,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return base.GetClientCertificate(nil)
		},
	}
}

// NewHTTP2Client creates an HTTP/2 Triple-capable http.Client backed by mTLS.
func (p *TLSProvider) NewHTTP2Client(serverName string) *http.Client {
	tlsCfg := p.ClientTLSConfig(serverName)
	tr := &http2.Transport{
		TLSClientConfig: tlsCfg,
		DialTLSContext: func(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
			d := &tls.Dialer{Config: cfg}
			return d.DialContext(ctx, network, addr)
		},
	}
	return &http.Client{Transport: tr}
}
