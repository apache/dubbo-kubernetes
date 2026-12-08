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
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

type CertificateManager struct {
	certChainPath  string
	privateKeyPath string
	rootCertPath   string

	mu              sync.RWMutex
	cert            *tls.Certificate
	rootPool        *x509.CertPool
	lastFingerprint [sha256.Size]byte
	reloadCount     atomic.Int64

	stopOnce sync.Once
	stopCh   chan struct{}
}

func NewCertificateManager(certChainPath, privateKeyPath, rootCertPath string) (*CertificateManager, error) {
	cm := &CertificateManager{
		certChainPath:  certChainPath,
		privateKeyPath: privateKeyPath,
		rootCertPath:   rootCertPath,
		stopCh:         make(chan struct{}),
	}
	if err := cm.Reload(); err != nil {
		return nil, err
	}
	return cm, nil
}

func (cm *CertificateManager) Reload() error {
	certBytes, err := os.ReadFile(cm.certChainPath)
	if err != nil {
		return err
	}
	keyBytes, err := os.ReadFile(cm.privateKeyPath)
	if err != nil {
		return err
	}
	rootBytes, err := os.ReadFile(cm.rootCertPath)
	if err != nil {
		return err
	}
	fp := computeFingerprint(certBytes, keyBytes, rootBytes)
	return cm.apply(certBytes, keyBytes, rootBytes, fp)
}

func (cm *CertificateManager) ReloadIfChanged() (bool, error) {
	certBytes, err := os.ReadFile(cm.certChainPath)
	if err != nil {
		return false, err
	}
	keyBytes, err := os.ReadFile(cm.privateKeyPath)
	if err != nil {
		return false, err
	}
	rootBytes, err := os.ReadFile(cm.rootCertPath)
	if err != nil {
		return false, err
	}
	fp := computeFingerprint(certBytes, keyBytes, rootBytes)
	cm.mu.RLock()
	unchanged := bytes.Equal(cm.lastFingerprint[:], fp[:])
	cm.mu.RUnlock()
	if unchanged {
		return false, nil
	}
	if err := cm.apply(certBytes, keyBytes, rootBytes, fp); err != nil {
		return false, err
	}
	return true, nil
}

func (cm *CertificateManager) apply(certBytes, keyBytes, rootBytes []byte, fp [sha256.Size]byte) error {
	pair, err := tls.X509KeyPair(certBytes, keyBytes)
	if err != nil {
		return fmt.Errorf("load workload X509 key pair: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(rootBytes) {
		return fmt.Errorf("no valid CA root certificates in %s", cm.rootCertPath)
	}
	cm.mu.Lock()
	cm.cert = &pair
	cm.rootPool = pool
	cm.lastFingerprint = fp
	cm.mu.Unlock()
	cm.reloadCount.Add(1)
	return nil
}

func (cm *CertificateManager) StartAutoReload(interval time.Duration) {
	if interval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_, _ = cm.ReloadIfChanged()
			case <-cm.stopCh:
				return
			}
		}
	}()
}

func (cm *CertificateManager) TLSConfig() *tls.Config {
	cm.mu.RLock()
	roots := cm.rootPool
	cm.mu.RUnlock()
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    roots,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cm.mu.RLock()
			defer cm.mu.RUnlock()
			return cm.cert, nil
		},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			cm.mu.RLock()
			defer cm.mu.RUnlock()
			return cm.cert, nil
		},
	}
}

func (cm *CertificateManager) ReloadCount() int64 {
	return cm.reloadCount.Load()
}

func (cm *CertificateManager) Close() {
	cm.stopOnce.Do(func() {
		close(cm.stopCh)
	})
}

func computeFingerprint(a, b, c []byte) [sha256.Size]byte {
	h := sha256.New()
	h.Write(a)
	h.Write([]byte{0})
	h.Write(b)
	h.Write([]byte{0})
	h.Write(c)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}
