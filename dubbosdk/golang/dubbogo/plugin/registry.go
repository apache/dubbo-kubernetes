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

// Package plugin registers an official Apache Dubbo-go v3 registry.Registry
// extension ("dubbo-xds") backed by dubbosdk/golang's live mTLS HTTP/2 Protobuf
// ADS client and workload certificate manager.
//
// Applications using official dubbo.apache.org/dubbo-go/v3 simply blank-import
// this package:
//
//	import _ "github.com/apache/dubbo-kubernetes/dubbosdk/golang/dubbogo/plugin"
package plugin

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"dubbo.apache.org/dubbo-go/v3/common"
	"dubbo.apache.org/dubbo-go/v3/common/extension"
	"dubbo.apache.org/dubbo-go/v3/registry"
	"dubbo.apache.org/dubbo-go/v3/remoting"
	dubbotls "dubbo.apache.org/dubbo-go/v3/tls"

	sdkagent "github.com/apache/dubbo-kubernetes/dubbosdk/golang"
	"github.com/apache/dubbo-kubernetes/dubbosdk/golang/dubbogo"
)

const ProtocolName = "dubbo-xds"

func init() {
	extension.SetRegistry(ProtocolName, NewXDSRegistry)
}

// XDSRegistry implements dubbo.apache.org/dubbo-go/v3/registry.Registry using
// live dubbod ADS discovery and workload mTLS certificates.
type XDSRegistry struct {
	regURL    *common.URL
	agent     *sdkagent.Agent
	adapter   *dubbogo.DiscoveryAdapter
	ownsAgent bool

	ctx    context.Context
	cancel context.CancelFunc

	closed atomic.Bool

	mu        sync.Mutex
	listeners map[string][]registry.NotifyListener
}

// NewXDSRegistry constructs an official dubbo-go Registry from a registry URL
// (e.g. dubbo-xds://dubbod.dubbo-system.svc:26012) and injected pod bootstrap/env.
func NewXDSRegistry(regURL *common.URL) (registry.Registry, error) {
	if regURL == nil {
		return nil, fmt.Errorf("dubbo-xds: registry URL is nil")
	}
	envOverride := func(key string) string {
		if key == "XDS_ADDRESS" && regURL.Location != "" {
			scheme := regURL.GetParam("scheme", "")
			if scheme != "" {
				return scheme + "://" + regURL.Location
			}
			return regURL.Location
		}
		return ""
	}
	agent := sdkagent.StartFailOpen(func(k string) string {
		if v := envOverride(k); v != "" {
			return v
		}
		return os.Getenv(k)
	}, false)
	if agent == nil {
		return nil, fmt.Errorf("dubbo-xds: failed to initialize sdk agent")
	}
	return NewXDSRegistryWithAgent(regURL, agent, true), nil
}

// NewXDSRegistryWithAgent constructs an XDSRegistry backed by an explicit Agent.
func NewXDSRegistryWithAgent(regURL *common.URL, agent *sdkagent.Agent, ownsAgent bool) *XDSRegistry {
	ctx, cancel := context.WithCancel(context.Background())
	adapter := dubbogo.NewDiscoveryAdapter(agent.XDSClient)
	return &XDSRegistry{
		regURL:    regURL,
		agent:     agent,
		adapter:   adapter,
		ownsAgent: ownsAgent,
		ctx:       ctx,
		cancel:    cancel,
		listeners: make(map[string][]registry.NotifyListener),
	}
}

func (r *XDSRegistry) GetURL() *common.URL {
	return r.regURL
}

func (r *XDSRegistry) IsAvailable() bool {
	return !r.closed.Load()
}

func (r *XDSRegistry) Destroy() {
	if r.closed.Swap(true) {
		return
	}
	r.cancel()
	if r.ownsAgent && r.agent != nil {
		r.agent.Close()
	}
}

// Register is a no-op in Kubernetes proxyless mesh mode because dubbod derives
// service endpoints directly from Kubernetes EndpointSlices.
func (r *XDSRegistry) Register(*common.URL) error {
	return nil
}

func (r *XDSRegistry) UnRegister(*common.URL) error {
	return nil
}

func (r *XDSRegistry) Subscribe(subURL *common.URL, notifyListener registry.NotifyListener) error {
	if subURL == nil || notifyListener == nil {
		return fmt.Errorf("dubbo-xds: subscribe URL and NotifyListener are required")
	}
	domain := resolveDomainFromURL(subURL)
	r.mu.Lock()
	r.listeners[domain] = append(r.listeners[domain], notifyListener)
	r.mu.Unlock()

	r.adapter.Subscribe(domain, func(_ string, instances []dubbogo.ServiceInstance) {
		r.pushInstances(subURL, notifyListener, instances)
	})

	// Ensure the ADS watch loop is active and perform an immediate sync so the
	// first NotifyAll arrives without waiting for the next reconnect interval.
	r.agent.XDSClient.SetListenerNames(domain)
	_ = r.agent.XDSClient.SyncADSOnce(r.ctx)
	if instances := r.adapter.GetInstances(domain, "/"); len(instances) > 0 {
		r.pushInstances(subURL, notifyListener, instances)
	}
	return nil
}

func (r *XDSRegistry) UnSubscribe(subURL *common.URL, notifyListener registry.NotifyListener) error {
	if subURL == nil {
		return nil
	}
	domain := resolveDomainFromURL(subURL)
	r.mu.Lock()
	defer r.mu.Unlock()
	list := r.listeners[domain]
	kept := list[:0]
	for _, l := range list {
		if l != notifyListener {
			kept = append(kept, l)
		}
	}
	if len(kept) == 0 {
		delete(r.listeners, domain)
	} else {
		r.listeners[domain] = kept
	}
	return nil
}

func (r *XDSRegistry) LoadSubscribeInstances(subURL *common.URL, notifyListener registry.NotifyListener) error {
	if subURL == nil || notifyListener == nil {
		return nil
	}
	domain := resolveDomainFromURL(subURL)
	r.agent.XDSClient.SetListenerNames(domain)
	_ = r.agent.XDSClient.SyncADSOnce(r.ctx)
	if instances := r.adapter.GetInstances(domain, "/"); len(instances) > 0 {
		r.pushInstances(subURL, notifyListener, instances)
	}
	return nil
}

// TLSOptions returns official dubbo.apache.org/dubbo-go/v3/tls options configured
// with the workload's dubbod-provisioned CA root, certificate chain, and private key.
func (r *XDSRegistry) TLSOptions(serverName string) []dubbotls.Option {
	cfg := r.agent.Config
	opts := make([]dubbotls.Option, 0, 4)
	if cfg.RootCertPath != "" {
		opts = append(opts, dubbotls.WithCACertFile(cfg.RootCertPath))
	}
	if cfg.CertChainPath != "" {
		opts = append(opts, dubbotls.WithCertFile(cfg.CertChainPath))
	}
	if cfg.PrivateKeyPath != "" {
		opts = append(opts, dubbotls.WithKeyFile(cfg.PrivateKeyPath))
	}
	if serverName != "" {
		opts = append(opts, dubbotls.WithServerName(serverName))
	}
	return opts
}

func (r *XDSRegistry) pushInstances(subURL *common.URL, listener registry.NotifyListener, instances []dubbogo.ServiceInstance) {
	if len(instances) == 0 {
		return
	}
	proto := subURL.Protocol
	if proto == "" || proto == "consumer" {
		proto = "tri"
	}
	iface := strings.TrimPrefix(subURL.Path, "/")
	if iface == "" {
		iface = subURL.Interface()
	}
	events := make([]*registry.ServiceEvent, 0, len(instances))
	for _, inst := range instances {
		if !inst.Healthy || !inst.Enable {
			continue
		}
		q := url.Values{}
		q.Set("interface", iface)
		q.Set("weight", strconv.Itoa(inst.Weight))
		if r.agent.CertManager != nil {
			q.Set("ssl-enabled", "true")
		}
		raw := fmt.Sprintf("%s://%s:%d/%s?%s", proto, inst.Host, inst.Port, iface, q.Encode())
		epURL, err := common.NewURL(raw)
		if err != nil {
			continue
		}
		events = append(events, &registry.ServiceEvent{
			Action:  remoting.EventTypeUpdate,
			Service: epURL,
		})
	}
	if len(events) > 0 {
		listener.NotifyAll(events, func() {})
	}
}

func resolveDomainFromURL(u *common.URL) string {
	if hostPort := u.GetParam("xds.domain", ""); hostPort != "" {
		return hostPort
	}
	if u.Location != "" {
		return u.Location
	}
	if u.Ip != "" && u.Port != "" {
		return u.Ip + ":" + u.Port
	}
	if u.Ip != "" {
		return u.Ip
	}
	return u.Interface()
}
