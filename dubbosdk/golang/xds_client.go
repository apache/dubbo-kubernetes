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
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type RouteRule struct {
	PathPrefix  string
	ClusterName string
	Weight      int
}

type Endpoint struct {
	Host    string
	Port    int
	Weight  int
	Healthy bool
}

func (e Endpoint) Address() string {
	return fmt.Sprintf("%s:%d", e.Host, e.Port)
}

type XdsSnapshot struct {
	Version            string
	RoutesByDomain     map[string][]RouteRule
	EndpointsByCluster map[string][]Endpoint
	mu                 sync.Mutex
	rr                 map[string]int
}

func NewEmptySnapshot() *XdsSnapshot {
	return &XdsSnapshot{
		RoutesByDomain:     map[string][]RouteRule{},
		EndpointsByCluster: map[string][]Endpoint{},
		rr:                 map[string]int{},
	}
}

func (s *XdsSnapshot) ResolveCluster(domain, path string) (string, bool) {
	if s == nil {
		return "", false
	}
	rules := s.RoutesByDomain[domain]
	if len(rules) == 0 {
		if idx := strings.LastIndex(domain, ":"); idx > 0 {
			rules = s.RoutesByDomain[domain[:idx]]
		}
	}
	if len(rules) == 0 {
		rules = s.RoutesByDomain["*"]
	}
	if len(rules) == 0 {
		return "", false
	}
	var matching []RouteRule
	for _, r := range rules {
		if r.PathPrefix == "" || strings.HasPrefix(path, r.PathPrefix) {
			matching = append(matching, r)
		}
	}
	if len(matching) == 0 {
		return "", false
	}
	if len(matching) == 1 {
		return matching[0].ClusterName, true
	}
	total := 0
	for _, r := range matching {
		w := r.Weight
		if w <= 0 {
			w = 1
		}
		total += w
	}
	s.mu.Lock()
	if s.rr == nil {
		s.rr = map[string]int{}
	}
	idx := s.rr["route:"+domain] % total
	s.rr["route:"+domain]++
	s.mu.Unlock()
	cursor := 0
	for _, r := range matching {
		w := r.Weight
		if w <= 0 {
			w = 1
		}
		cursor += w
		if idx < cursor {
			return r.ClusterName, true
		}
	}
	return matching[0].ClusterName, true
}

func (s *XdsSnapshot) SelectEndpoint(cluster string) (Endpoint, bool) {
	if s == nil {
		return Endpoint{}, false
	}
	raw := s.EndpointsByCluster[cluster]
	var healthy []Endpoint
	totalWeight := 0
	for _, ep := range raw {
		if !ep.Healthy {
			continue
		}
		w := ep.Weight
		if w <= 0 {
			w = 1
		}
		healthy = append(healthy, ep)
		totalWeight += w
	}
	if len(healthy) == 0 {
		return Endpoint{}, false
	}
	s.mu.Lock()
	if s.rr == nil {
		s.rr = map[string]int{}
	}
	idx := s.rr["ep:"+cluster] % totalWeight
	s.rr["ep:"+cluster]++
	s.mu.Unlock()
	cursor := 0
	for _, ep := range healthy {
		w := ep.Weight
		if w <= 0 {
			w = 1
		}
		cursor += w
		if idx < cursor {
			return ep, true
		}
	}
	return healthy[0], true
}

type TripleXdsClient struct {
	config        BootstrapConfig
	certManager   *CertificateManager
	snapshot      atomic.Pointer[XdsSnapshot]
	connected     atomic.Bool
	listenerNames []string

	mu        sync.RWMutex
	listeners []func(*XdsSnapshot)

	stopOnce sync.Once
	cancel   context.CancelFunc
	ctx      context.Context
}

func NewTripleXdsClient(cfg BootstrapConfig, cm *CertificateManager) *TripleXdsClient {
	ctx, cancel := context.WithCancel(context.Background())
	c := &TripleXdsClient{
		config:      cfg,
		certManager: cm,
		ctx:         ctx,
		cancel:      cancel,
	}
	c.snapshot.Store(NewEmptySnapshot())
	return c
}

// SetListenerNames configures explicit LDS resource names to subscribe to.
// When empty, wildcard LDS subscription is used.
func (c *TripleXdsClient) SetListenerNames(names ...string) {
	c.mu.Lock()
	c.listenerNames = append([]string(nil), names...)
	c.mu.Unlock()
}

// OnSnapshot registers a callback invoked whenever a new XdsSnapshot is published.
func (c *TripleXdsClient) OnSnapshot(fn func(*XdsSnapshot)) {
	if fn == nil {
		return
	}
	c.mu.Lock()
	c.listeners = append(c.listeners, fn)
	c.mu.Unlock()
}

// UpdateSnapshot atomically publishes a snapshot and notifies listeners.
func (c *TripleXdsClient) UpdateSnapshot(snap *XdsSnapshot) {
	if snap == nil {
		return
	}
	c.snapshot.Store(snap)
	c.mu.RLock()
	cbs := make([]func(*XdsSnapshot), len(c.listeners))
	copy(cbs, c.listeners)
	c.mu.RUnlock()
	for _, cb := range cbs {
		cb(snap)
	}
}

// Start runs a background ADS streaming watch loop with bounded exponential backoff.
func (c *TripleXdsClient) Start(initialBackoff time.Duration) {
	if initialBackoff <= 0 {
		initialBackoff = 100 * time.Millisecond
	}
	if initialBackoff > 5*time.Second {
		initialBackoff = 100 * time.Millisecond
	}
	go c.runWatchLoop(initialBackoff, 5*time.Second)
}

func (c *TripleXdsClient) runWatchLoop(minBackoff, maxBackoff time.Duration) {
	backoff := minBackoff
	for {
		if c.ctx.Err() != nil {
			return
		}
		c.mu.RLock()
		names := append([]string(nil), c.listenerNames...)
		c.mu.RUnlock()

		err := c.WatchADS(c.ctx, names...)
		if c.ctx.Err() != nil {
			return
		}
		if err == nil {
			backoff = minBackoff
		}
		timer := time.NewTimer(backoff)
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// SyncOnce executes a single synchronous ADS discovery roundtrip against dubbod.
func (c *TripleXdsClient) SyncOnce() bool {
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	c.mu.RLock()
	names := append([]string(nil), c.listenerNames...)
	c.mu.RUnlock()
	return c.SyncADSOnce(ctx, names...) == nil
}

func (c *TripleXdsClient) ResolveTarget(domain, path string) (Endpoint, bool) {
	snap := c.snapshot.Load()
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
		c.cancel()
		c.connected.Store(false)
	})
}
