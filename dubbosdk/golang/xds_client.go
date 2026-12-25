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
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Endpoint struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	Weight  int    `json:"weight"`
	Healthy bool   `json:"healthy"`
}

func (e Endpoint) Address() string {
	return fmt.Sprintf("%s:%d", e.Host, e.Port)
}

type RouteRule struct {
	PathPrefix  string `json:"path_prefix"`
	ClusterName string `json:"cluster"`
	Weight      int    `json:"weight"`
}

type XdsSnapshot struct {
	Version            string
	RoutesByDomain     map[string][]RouteRule
	EndpointsByCluster map[string][]Endpoint
	cursor             atomic.Uint64
}

func NewEmptySnapshot() *XdsSnapshot {
	return &XdsSnapshot{
		RoutesByDomain:     map[string][]RouteRule{},
		EndpointsByCluster: map[string][]Endpoint{},
	}
}

func (s *XdsSnapshot) ResolveCluster(domain, path string) (string, bool) {
	if s == nil {
		return "", false
	}
	rules := s.RoutesByDomain[domain]
	if len(rules) == 0 {
		rules = s.RoutesByDomain["*"]
	}
	if len(rules) == 0 {
		return "", false
	}
	if path == "" {
		path = "/"
	}
	var best *RouteRule
	for i := range rules {
		prefix := rules[i].PathPrefix
		if prefix == "" {
			prefix = "/"
		}
		if strings.HasPrefix(path, prefix) {
			if best == nil || len(prefix) > len(best.PathPrefix) {
				r := rules[i]
				r.PathPrefix = prefix
				best = &r
			}
		}
	}
	if best == nil {
		return "", false
	}
	return best.ClusterName, true
}

func (s *XdsSnapshot) SelectEndpoint(cluster string) (Endpoint, bool) {
	if s == nil {
		return Endpoint{}, false
	}
	all := s.EndpointsByCluster[cluster]
	if len(all) == 0 {
		return Endpoint{}, false
	}
	healthy := make([]Endpoint, 0, len(all))
	totalWeight := 0
	for _, ep := range all {
		if ep.Healthy {
			w := ep.Weight
			if w <= 0 {
				w = 1
			}
			ep.Weight = w
			healthy = append(healthy, ep)
			totalWeight += w
		}
	}
	if len(healthy) == 0 {
		return Endpoint{}, false
	}
	slot := int(s.cursor.Add(1)-1) % totalWeight
	cumulative := 0
	for _, ep := range healthy {
		cumulative += ep.Weight
		if slot < cumulative {
			return ep, true
		}
	}
	return healthy[0], true
}

type TripleXdsClient struct {
	config      BootstrapConfig
	certManager *CertificateManager
	httpClient  *http.Client
	snapshot    atomic.Pointer[XdsSnapshot]
	connected   atomic.Bool
	stopOnce    sync.Once
	stopCh      chan struct{}
}

func NewTripleXdsClient(cfg BootstrapConfig, cm *CertificateManager) *TripleXdsClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.TLSEnabled && cm != nil {
		transport.TLSClientConfig = cm.TLSConfig()
	}
	c := &TripleXdsClient{
		config:      cfg,
		certManager: cm,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   5 * time.Second,
		},
		stopCh: make(chan struct{}),
	}
	c.snapshot.Store(NewEmptySnapshot())
	return c
}

func (c *TripleXdsClient) Start(pollInterval time.Duration) {
	if pollInterval <= 0 {
		return
	}
	go func() {
		c.SyncOnce()
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				c.SyncOnce()
			case <-c.stopCh:
				return
			}
		}
	}()
}

func (c *TripleXdsClient) SyncOnce() bool {
	url := buildDiscoveryURL(c.config.XDSServerURI, c.config.TLSEnabled)
	reqPayload, _ := json.Marshal(map[string]string{
		"node_id":      c.config.NodeID,
		"generator":    "triple",
		"version_info": c.Snapshot().Version,
	})
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(reqPayload))
	if err != nil {
		c.connected.Store(false)
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dubbo-Node-ID", c.config.NodeID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.connected.Store(false)
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.connected.Store(false)
		return false
	}
	body, err := io.ReadAll(resp.Body)
	if err == nil && len(bytes.TrimSpace(body)) > 0 {
		_ = c.ApplyDiscoveryResponseJSON(body)
	}
	c.connected.Store(true)
	return true
}

func (c *TripleXdsClient) ApplyDiscoveryResponseJSON(raw []byte) error {
	var parsed struct {
		VersionInfo string                 `json:"version_info"`
		Routes      map[string][]RouteRule `json:"routes"`
		Endpoints   map[string][]struct {
			Host    string `json:"host"`
			Port    int    `json:"port"`
			Weight  int    `json:"weight"`
			Healthy *bool  `json:"healthy"`
		} `json:"endpoints"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return err
	}
	next := &XdsSnapshot{
		Version:            parsed.VersionInfo,
		RoutesByDomain:     map[string][]RouteRule{},
		EndpointsByCluster: map[string][]Endpoint{},
	}
	for domain, rules := range parsed.Routes {
		for _, r := range rules {
			if strings.TrimSpace(r.ClusterName) == "" {
				continue
			}
			if r.PathPrefix == "" {
				r.PathPrefix = "/"
			}
			if r.Weight <= 0 {
				r.Weight = 100
			}
			next.RoutesByDomain[domain] = append(next.RoutesByDomain[domain], r)
		}
	}
	for cluster, eps := range parsed.Endpoints {
		for _, ep := range eps {
			if strings.TrimSpace(ep.Host) == "" || ep.Port <= 0 {
				continue
			}
			healthy := true
			if ep.Healthy != nil {
				healthy = *ep.Healthy
			}
			weight := ep.Weight
			if weight <= 0 {
				weight = 1
			}
			next.EndpointsByCluster[cluster] = append(next.EndpointsByCluster[cluster], Endpoint{
				Host:    ep.Host,
				Port:    ep.Port,
				Weight:  weight,
				Healthy: healthy,
			})
		}
	}
	c.snapshot.Store(next)
	return nil
}

func (c *TripleXdsClient) ResolveTarget(domain, path string) (Endpoint, bool) {
	snap := c.Snapshot()
	cluster, ok := snap.ResolveCluster(domain, path)
	if !ok {
		return Endpoint{}, false
	}
	return snap.SelectEndpoint(cluster)
}

func (c *TripleXdsClient) Snapshot() *XdsSnapshot {
	return c.snapshot.Load()
}

func (c *TripleXdsClient) Connected() bool {
	return c.connected.Load()
}

func (c *TripleXdsClient) Close() {
	c.stopOnce.Do(func() {
		close(c.stopCh)
	})
}

func buildDiscoveryURL(rawURI string, tlsEnabled bool) string {
	trimmed := strings.TrimSpace(rawURI)
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		if strings.HasSuffix(trimmed, "/v3/discovery:triple") {
			return trimmed
		}
		return trimmed + "/v3/discovery:triple"
	}
	scheme := "http://"
	if tlsEnabled {
		scheme = "https://"
	}
	return scheme + trimmed + "/v3/discovery:triple"
}
