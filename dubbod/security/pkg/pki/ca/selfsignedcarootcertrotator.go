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

package ca

import (
	"context"
	"math/rand"
	"time"

	"github.com/apache/dubbo-kubernetes/dubbod/security/pkg/k8s/controller"
	"github.com/apache/dubbo-kubernetes/dubbod/security/pkg/pki/util"
	certutil "github.com/apache/dubbo-kubernetes/dubbod/security/pkg/util"
	"github.com/apache/dubbo-kubernetes/pkg/log"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1 "k8s.io/client-go/kubernetes/typed/core/v1"
)

var rootCertRotatorLog = log.RegisterScope("rootcertrotator", "Self-signed CA root cert rotator log")

type SelfSignedCARootCertRotatorConfig struct {
	certInspector      certutil.CertUtil
	caStorageNamespace string
	org                string
	rootCertFile       string
	secretName         string
	client             corev1.CoreV1Interface
	CheckInterval      time.Duration
	caCertTTL          time.Duration
	retryInterval      time.Duration
	retryMax           time.Duration
	dualUse            bool
	enableJitter       bool
}

type SelfSignedCARootCertRotator struct {
	caSecretController *controller.CaSecretController
	config             *SelfSignedCARootCertRotatorConfig
	backOffTime        time.Duration
	ca                 *DubboCA
	onRootCertUpdate   func() error
}

func NewSelfSignedCARootCertRotator(config *SelfSignedCARootCertRotatorConfig, ca *DubboCA, onRootCertUpdate func() error) *SelfSignedCARootCertRotator {
	rotator := &SelfSignedCARootCertRotator{
		caSecretController: controller.NewCaSecretController(config.client),
		config:             config,
		ca:                 ca,
		onRootCertUpdate:   onRootCertUpdate,
	}
	if config.enableJitter {
		// Select a back off time in seconds, which is in the range of [0, rotator.config.CheckInterval).
		// Using crypto/rand for jitter is unnecessary overhead. math/rand is sufficient for backoff timing.
		randSource := rand.NewSource(time.Now().UnixNano())
		randBackOff := rand.New(randSource)
		backOffSeconds := int(time.Duration(randBackOff.Int63n(int64(rotator.config.CheckInterval))).Seconds())
		rotator.backOffTime = time.Duration(backOffSeconds) * time.Second
		rootCertRotatorLog.Infof("Set up back off time %s to start rotator.", rotator.backOffTime.String())
	} else {
		rotator.backOffTime = time.Duration(0)
	}
	return rotator
}

func (rotator *SelfSignedCARootCertRotator) Run(stopCh chan struct{}) {
	if rotator.config.enableJitter {
		rootCertRotatorLog.Infof("Jitter is enabled, wait %s before "+
			"starting root cert rotator.", rotator.backOffTime.String())
		select {
		case <-time.After(rotator.backOffTime):
			rootCertRotatorLog.Infof("Jitter complete, start rotator.")
		case <-stopCh:
			rootCertRotatorLog.Info("Received stop signal, so stop the root cert rotator.")
			return
		}
	}
	ticker := time.NewTicker(rotator.config.CheckInterval)
	for {
		select {
		case <-ticker.C:
			rootCertRotatorLog.Info("Check and rotate root cert.")
			rotator.checkAndRotateRootCert()
		case _, ok := <-stopCh:
			if !ok {
				rootCertRotatorLog.Info("Received stop signal, so stop the root cert rotator.")
				if ticker != nil {
					ticker.Stop()
				}
				return
			}
		}
	}
}

func (rotator *SelfSignedCARootCertRotator) checkAndRotateRootCert() {
	if rotator.config == nil || rotator.config.client == nil {
		return
	}
	secret, err := rotator.config.client.Secrets(rotator.config.caStorageNamespace).Get(
		context.Background(), rotator.config.secretName, metav1.GetOptions{})
	if err != nil {
		rootCertRotatorLog.Errorf("failed to fetch CA secret %s/%s for root cert rotation: %v",
			rotator.config.caStorageNamespace, rotator.config.secretName, err)
		return
	}
	caCertBytes := secret.Data[CACertFile]
	if len(caCertBytes) == 0 {
		rootCertRotatorLog.Warnf("CA secret %s/%s missing %s, skipping rotation",
			rotator.config.caStorageNamespace, rotator.config.secretName, CACertFile)
		return
	}

	if rotator.config.certInspector != nil {
		waitTime, waitErr := rotator.config.certInspector.GetWaitTime(caCertBytes, time.Now())
		if waitErr == nil && waitTime > 0 {
			rootCertRotatorLog.Debugf("Root cert does not need rotation yet (wait=%v)", waitTime)
			return
		}
	}

	ttl := rotator.config.caCertTTL
	if ttl <= 0 {
		ttl = 365 * 24 * time.Hour
	}
	pemCert, pemKey, err := util.GenCertKeyFromOptions(util.CertOptions{
		TTL:          ttl,
		Org:          rotator.config.org,
		IsCA:         true,
		IsSelfSigned: true,
		RSAKeySize:   2048,
		IsDualUse:    rotator.config.dualUse,
	})
	if err != nil {
		rootCertRotatorLog.Errorf("failed to generate rotated self-signed root cert: %v", err)
		return
	}

	updated := secret.DeepCopy()
	if updated.Data == nil {
		updated.Data = map[string][]byte{}
	}
	updated.Data[CACertFile] = pemCert
	updated.Data[CAPrivateKeyFile] = pemKey
	if _, err := rotator.config.client.Secrets(rotator.config.caStorageNamespace).Update(
		context.Background(), updated, metav1.UpdateOptions{}); err != nil {
		rootCertRotatorLog.Errorf("failed to persist rotated CA secret %s/%s: %v",
			rotator.config.caStorageNamespace, rotator.config.secretName, err)
		return
	}

	if rotator.ca != nil && rotator.ca.GetCAKeyCertBundle() != nil {
		if err := rotator.ca.GetCAKeyCertBundle().VerifyAndSetAll(pemCert, pemKey, nil, pemCert, nil); err != nil {
			rootCertRotatorLog.Errorf("failed to update CA key/cert bundle after rotation: %v", err)
			return
		}
	}
	if rotator.onRootCertUpdate != nil {
		if err := rotator.onRootCertUpdate(); err != nil {
			rootCertRotatorLog.Errorf("onRootCertUpdate callback failed: %v", err)
		}
	}
	rootCertRotatorLog.Infof("Rotated self-signed root certificate in %s/%s",
		rotator.config.caStorageNamespace, rotator.config.secretName)
}
