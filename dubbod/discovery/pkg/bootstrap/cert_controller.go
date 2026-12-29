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

package bootstrap

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/features"
	"github.com/apache/dubbo-kubernetes/dubbod/security/pkg/k8s/chiron"
	"github.com/apache/dubbo-kubernetes/dubbod/security/pkg/pki/ca"
	pkiutil "github.com/apache/dubbo-kubernetes/dubbod/security/pkg/pki/util"
	certutil "github.com/apache/dubbo-kubernetes/dubbod/security/pkg/util"
	"github.com/apache/dubbo-kubernetes/pkg/config/constants"
	"github.com/apache/dubbo-kubernetes/pkg/log"
	"github.com/apache/dubbo-kubernetes/pkg/sleep"
	"github.com/fsnotify/fsnotify"
)

const (
	defaultCertGracePeriodRatio = 0.5
	rootCertPollingInterval     = 60 * time.Second
	defaultCACertPath           = "./var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

func (s *Server) initFileCertificateWatches(tlsOptions TLSOptions) error {
	if err := s.dubbodCertBundleWatcher.SetFromFilesAndNotify(tlsOptions.KeyFile, tlsOptions.CertFile, tlsOptions.CaCertFile); err != nil {
		return fmt.Errorf("set keyCertBundle failed: %v", err)
	}
	watchedFiles := []string{tlsOptions.CertFile, tlsOptions.KeyFile}
	if tlsOptions.CaCertFile != "" {
		watchedFiles = append(watchedFiles, tlsOptions.CaCertFile)
	}
	for _, file := range watchedFiles {
		log.Infof("adding watcher for certificate %s", file)
		if err := s.fileWatcher.Add(file); err != nil {
			return fmt.Errorf("could not watch %v: %v", file, err)
		}
	}
	var rootEvents <-chan fsnotify.Event
	var rootErrors <-chan error
	if tlsOptions.CaCertFile != "" {
		rootEvents = s.fileWatcher.Events(tlsOptions.CaCertFile)
		rootErrors = s.fileWatcher.Errors(tlsOptions.CaCertFile)
	}
	s.addStartFunc("certificate rotation", func(stop <-chan struct{}) error {
		go func() {
			var keyCertTimerC <-chan time.Time
			for {
				select {
				case <-keyCertTimerC:
					keyCertTimerC = nil
					if err := s.dubbodCertBundleWatcher.SetFromFilesAndNotify(tlsOptions.KeyFile, tlsOptions.CertFile, tlsOptions.CaCertFile); err != nil {
						log.Errorf("Setting keyCertBundle failed: %v", err)
					}
				case <-s.fileWatcher.Events(tlsOptions.CertFile):
					if keyCertTimerC == nil {
						keyCertTimerC = time.After(watchDebounceDelay)
					}
				case <-s.fileWatcher.Events(tlsOptions.KeyFile):
					if keyCertTimerC == nil {
						keyCertTimerC = time.After(watchDebounceDelay)
					}
				case <-rootEvents:
					log.Infof("root certificate %s updated, scheduling bundle reload", tlsOptions.CaCertFile)
					if keyCertTimerC == nil {
						keyCertTimerC = time.After(watchDebounceDelay)
					}
				case err := <-s.fileWatcher.Errors(tlsOptions.CertFile):
					log.Errorf("error watching %v: %v", tlsOptions.CertFile, err)
				case err := <-s.fileWatcher.Errors(tlsOptions.KeyFile):
					log.Errorf("error watching %v: %v", tlsOptions.KeyFile, err)
				case err := <-rootErrors:
					log.Errorf("error watching %v: %v", tlsOptions.CaCertFile, err)
				case <-stop:
					return
				}
			}
		}()
		return nil
	})
	return nil
}

func (s *Server) RotateDNSCertForK8sCA(stop <-chan struct{}, defaultCACertPath string, signerName string, approveCsr bool, requestedLifetime time.Duration) {
	certUtil := certutil.NewCertUtil(int(defaultCertGracePeriodRatio * 100))
	for {
		waitTime, _ := certUtil.GetWaitTime(s.dubbodCertBundleWatcher.GetKeyCertBundle().CertPem, time.Now())
		if !sleep.Until(stop, waitTime) {
			return
		}
		certChain, keyPEM, _, err := chiron.GenKeyCertK8sCA(s.kubeClient.Kube(),
			strings.Join(s.dnsNames, ","), defaultCACertPath, signerName, approveCsr, requestedLifetime)
		if err != nil {
			log.Errorf("failed regenerating key and cert for dubbod by kubernetes: %v", err)
			continue
		}
		s.dubbodCertBundleWatcher.SetAndNotify(keyPEM, certChain, s.dubbodCertBundleWatcher.GetCABundle())
	}
}

func (s *Server) initDNSCertsK8SRA() error {
	var certChain, keyPEM, caBundle []byte
	var err error
	dubboCertProviderName := features.DubboCertProvider

	signerName := strings.TrimPrefix(dubboCertProviderName, constants.CertProviderKubernetesSignerPrefix)
	log.Infof("Generating K8S-signed cert for %v using signer %v", s.dnsNames, signerName)
	certChain, keyPEM, _, err = chiron.GenKeyCertK8sCA(s.kubeClient.Kube(),
		strings.Join(s.dnsNames, ","), "", signerName, true, SelfSignedCACertTTL.Get())
	if err != nil {
		return fmt.Errorf("failed generating key and cert by kubernetes: %v", err)
	}
	caBundle, err = s.RA.GetRootCertFromMeshConfig(signerName)
	if err != nil {
		return err
	}

	// MeshConfig:Add callback for mesh config update
	s.environment.AddMeshHandler(func() {
		newCaBundle, _ := s.RA.GetRootCertFromMeshConfig(signerName)
		if newCaBundle != nil && !bytes.Equal(newCaBundle, s.dubbodCertBundleWatcher.GetKeyCertBundle().CABundle) {
			newCertChain, newKeyPEM, _, err := chiron.GenKeyCertK8sCA(s.kubeClient.Kube(),
				strings.Join(s.dnsNames, ","), "", signerName, true, SelfSignedCACertTTL.Get())
			if err != nil {
				log.Errorf("failed regenerating key and cert for dubbod by kubernetes: %v", err)
			}
			s.dubbodCertBundleWatcher.SetAndNotify(newKeyPEM, newCertChain, newCaBundle)
		}
	})

	s.addStartFunc("dubbod server certificate rotation", func(stop <-chan struct{}) error {
		go func() {
			s.RotateDNSCertForK8sCA(stop, "", signerName, true, SelfSignedCACertTTL.Get())
		}()
		return nil
	})
	s.dubbodCertBundleWatcher.SetAndNotify(keyPEM, certChain, caBundle)
	return nil
}

func (s *Server) initDNSCertsDubbod() error {
	var certChain, keyPEM, caBundle []byte
	var err error
	// Generate certificates for Dubbod DNS names, signed by Dubbod CA
	certChain, keyPEM, err = s.CA.GenKeyCert(s.dnsNames, SelfSignedCACertTTL.Get(), false)
	if err != nil {
		return fmt.Errorf("failed generating dubbod key cert %v", err)
	}
	log.InfoBlock(fmt.Sprintf("Generating dubbod-signed cert for %v: |-", s.dnsNames), certificateChainSummary(certChain))

	fileBundle, err := detectSigningCABundleAndCRL()
	if err != nil {
		return fmt.Errorf("unable to determine signing file format %v", err)
	}

	dubboGenerated, detectedSigningCABundle := false, false
	if _, err := os.Stat(fileBundle.SigningKeyFile); err == nil {
		detectedSigningCABundle = true
		if _, err := os.Stat(path.Join(LocalCertDir.Get(), ca.DubboGenerated)); err == nil {
			dubboGenerated = true
		}
	}

	if !detectedSigningCABundle {
		log.Infof("Use roots from dubbo-ca-secret")

		caBundle = s.CA.GetCAKeyCertBundle().GetRootCertPem()
		s.addStartFunc("dubbod server certificate rotation", func(stop <-chan struct{}) error {
			go func() {
				s.watchRootCertAndGenKeyCert(stop)
			}()
			return nil
		})
	} else if features.UseCacertsForSelfSignedCA && dubboGenerated {
		log.Infof("Use roots from %v and watch", fileBundle.RootCertFile)

		caBundle = s.CA.GetCAKeyCertBundle().GetRootCertPem()
		s.addStartFunc("dubbod server certificate rotation", func(stop <-chan struct{}) error {
			go func() {
				s.watchRootCertAndGenKeyCert(stop)
			}()
			return nil
		})

	} else {
		log.Infof("Use root cert from %v", fileBundle.RootCertFile)

		caBundle, err = os.ReadFile(fileBundle.RootCertFile)
		if err != nil {
			return fmt.Errorf("failed reading %s: %v", fileBundle.RootCertFile, err)
		}
	}
	s.dubbodCertBundleWatcher.SetAndNotify(keyPEM, certChain, caBundle)
	return nil
}

func certificateChainSummary(certPEM []byte) string {
	certs, _, err := pkiutil.ParsePemEncodedCertificateChain(certPEM)
	if err != nil {
		return fmt.Sprintf("bundle_bytes: %d\nparse_error: %q", len(certPEM), err.Error())
	}

	parts := make([]string, 0, len(certs))
	for i, cert := range certs {
		parts = append(parts, fmt.Sprintf(
			"cert[%d]: |-\n  subject: %q\n  issuer: %q\n  serial: %x\n  not_after: %q",
			i,
			cert.Subject.String(),
			cert.Issuer.String(),
			cert.SerialNumber,
			cert.NotAfter.Format(time.RFC3339),
		))
	}
	return strings.Join(parts, "\n")
}

func (s *Server) watchRootCertAndGenKeyCert(stop <-chan struct{}) {
	caBundle := s.CA.GetCAKeyCertBundle().GetRootCertPem()
	for {
		if !sleep.Until(stop, rootCertPollingInterval) {
			return
		}
		newRootCert := s.CA.GetCAKeyCertBundle().GetRootCertPem()
		if !bytes.Equal(caBundle, newRootCert) {
			caBundle = newRootCert
			certChain, keyPEM, err := s.CA.GenKeyCert(s.dnsNames, SelfSignedCACertTTL.Get(), false)
			if err != nil {
				log.Errorf("failed generating dubbod key cert %v", err)
			} else {
				s.dubbodCertBundleWatcher.SetAndNotify(keyPEM, certChain, caBundle)
				log.Infof("regenerated dubbod dns cert: %s", certChain)
			}
		}
	}
}

func (s *Server) updateRootCertAndGenKeyCert() error {
	log.Infof("update root cert and generate new dns certs")
	caBundle := s.CA.GetCAKeyCertBundle().GetRootCertPem()
	certChain, keyPEM, err := s.CA.GenKeyCert(s.dnsNames, SelfSignedCACertTTL.Get(), false)
	if err != nil {
		return err
	}

	s.dubbodCertBundleWatcher.SetAndNotify(keyPEM, certChain, caBundle)

	return nil
}
