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
	"crypto/tls"
	"os"
	"sync"
	"time"
)

type Agent struct {
	Config      BootstrapConfig
	CertManager *CertificateManager
	XDSClient   *TripleXdsClient
}

var (
	defaultMu    sync.RWMutex
	defaultAgent *Agent
)

// StartFailOpen initializes the Golang dubbo-sdk-agent from webhook-injected
// bootstrap files and environment variables.
func StartFailOpen(getenv func(string) string, startBackgroundLoops bool) *Agent {
	cfg, err := LoadBootstrapConfig(getenv)
	if err != nil {
		return nil
	}
	cm := loadCertManagerIfPresent(cfg)
	xds := NewTripleXdsClient(cfg, cm)

	if startBackgroundLoops {
		if cm != nil {
			cm.StartAutoReload(60 * time.Second)
		}
		xds.Start(15 * time.Second)
	}

	a := &Agent{
		Config:      cfg,
		CertManager: cm,
		XDSClient:   xds,
	}
	defaultMu.Lock()
	prev := defaultAgent
	defaultAgent = a
	defaultMu.Unlock()
	if prev != nil {
		prev.Close()
	}
	return a
}

func Default() *Agent {
	defaultMu.RLock()
	defer defaultMu.RUnlock()
	return defaultAgent
}

func (a *Agent) ResolveEndpoint(serviceDomain, path string) (Endpoint, bool) {
	if a == nil || a.XDSClient == nil {
		return Endpoint{}, false
	}
	return a.XDSClient.ResolveTarget(serviceDomain, path)
}

func (a *Agent) TLSConfig() *tls.Config {
	if a == nil || a.CertManager == nil {
		return nil
	}
	return a.CertManager.TLSConfig()
}

func (a *Agent) Close() {
	if a == nil {
		return
	}
	if a.XDSClient != nil {
		a.XDSClient.Close()
	}
	if a.CertManager != nil {
		a.CertManager.Close()
	}
	defaultMu.Lock()
	if defaultAgent == a {
		defaultAgent = nil
	}
	defaultMu.Unlock()
}

func loadCertManagerIfPresent(cfg BootstrapConfig) *CertificateManager {
	for _, p := range []string{cfg.CertChainPath, cfg.PrivateKeyPath, cfg.RootCertPath} {
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			return nil
		}
	}
	cm, err := NewCertificateManager(cfg.CertChainPath, cfg.PrivateKeyPath, cfg.RootCertPath)
	if err != nil {
		return nil
	}
	return cm
}
