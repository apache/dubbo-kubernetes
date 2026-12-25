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

package bootstrap

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/keycertbundle"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/server"
	pkiutil "github.com/apache/dubbo-kubernetes/dubbod/security/pkg/pki/util"
	"github.com/apache/dubbo-kubernetes/pkg/filewatcher"
)

func TestInitFileCertificateWatchesReloadsOnRootCertChange(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "cert-chain.pem")
	keyPath := filepath.Join(dir, "key.pem")
	rootPath := filepath.Join(dir, "root-cert.pem")

	cert1, key1, err := pkiutil.GenCertKeyFromOptions(pkiutil.CertOptions{
		TTL:          24 * time.Hour,
		Org:          "dubbo-root-v1",
		IsCA:         true,
		IsSelfSigned: true,
		RSAKeySize:   2048,
	})
	if err != nil {
		t.Fatalf("gen cert1: %v", err)
	}
	if err := os.WriteFile(certPath, cert1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, key1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootPath, cert1, 0o600); err != nil {
		t.Fatal(err)
	}

	s := &Server{
		server:                  server.New(),
		dubbodCertBundleWatcher: keycertbundle.NewWatcher(),
		fileWatcher:             filewatcher.NewWatcher(),
	}
	defer func() { _ = s.fileWatcher.Close() }()

	if err := s.initFileCertificateWatches(TLSOptions{
		CertFile:   certPath,
		KeyFile:    keyPath,
		CaCertFile: rootPath,
	}); err != nil {
		t.Fatalf("initFileCertificateWatches() failed: %v", err)
	}

	stop := make(chan struct{})
	defer close(stop)
	if err := s.server.Start(stop); err != nil {
		t.Fatalf("server.Start() failed: %v", err)
	}

	_, notifyCh := s.dubbodCertBundleWatcher.AddWatcher()

	cert2, _, err := pkiutil.GenCertKeyFromOptions(pkiutil.CertOptions{
		TTL:          24 * time.Hour,
		Org:          "dubbo-root-v2",
		IsCA:         true,
		IsSelfSigned: true,
		RSAKeySize:   2048,
	})
	if err != nil {
		t.Fatalf("gen cert2: %v", err)
	}
	// Use atomic rename (matching Kubernetes Secret projection updates) so
	// directory watchers on both Linux inotify and macOS kqueue emit an event.
	tmpRoot := filepath.Join(dir, "root-cert.pem.new")
	if err := os.WriteFile(tmpRoot, cert2, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpRoot, rootPath); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(3 * time.Second)
	for {
		select {
		case <-notifyCh:
			if bytes.Equal(s.dubbodCertBundleWatcher.GetCABundle(), cert2) {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for root certificate reload notification")
		}
	}
}
