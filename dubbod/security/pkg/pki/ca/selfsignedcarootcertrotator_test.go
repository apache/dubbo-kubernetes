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
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/apache/dubbo-kubernetes/dubbod/security/pkg/pki/util"
	certutil "github.com/apache/dubbo-kubernetes/dubbod/security/pkg/util"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestCheckAndRotateRootCertRotatesExpiringRootAndSkipsFreshRoot(t *testing.T) {
	origCert, origKey, err := util.GenCertKeyFromOptions(util.CertOptions{
		TTL:          2 * time.Second,
		Org:          "dubbo-test",
		IsCA:         true,
		IsSelfSigned: true,
		RSAKeySize:   2048,
	})
	if err != nil {
		t.Fatalf("GenCertKeyFromOptions() failed: %v", err)
	}

	client := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      CASecret,
			Namespace: "dubbo-system",
		},
		Data: map[string][]byte{
			CACertFile:       origCert,
			CAPrivateKeyFile: origKey,
		},
	})

	bundle, err := util.NewVerifiedKeyCertBundleFromPem(origCert, origKey, nil, origCert, nil)
	if err != nil {
		t.Fatalf("NewVerifiedKeyCertBundleFromPem() failed: %v", err)
	}
	dubboCA := &DubboCA{keyCertBundle: bundle}

	updatedCalls := 0
	rotator := NewSelfSignedCARootCertRotator(&SelfSignedCARootCertRotatorConfig{
		certInspector:      certutil.NewCertUtil(100), // 100% grace period -> always rotate immediately
		caStorageNamespace: "dubbo-system",
		org:                "dubbo-test",
		secretName:         CASecret,
		client:             client.CoreV1(),
		CheckInterval:      time.Second,
		caCertTTL:          24 * time.Hour,
	}, dubboCA, func() error {
		updatedCalls++
		return nil
	})

	rotator.checkAndRotateRootCert()
	if updatedCalls != 1 {
		t.Fatalf("onRootCertUpdate calls = %d, want 1", updatedCalls)
	}

	sec, err := client.CoreV1().Secrets("dubbo-system").Get(context.Background(), CASecret, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get rotated secret: %v", err)
	}
	if bytes.Equal(sec.Data[CACertFile], origCert) {
		t.Fatalf("CA secret cert was not rotated")
	}
	if !bytes.Equal(dubboCA.GetCAKeyCertBundle().GetRootCertPem(), sec.Data[CACertFile]) {
		t.Fatalf("CA keyCertBundle root cert was not updated to rotated cert")
	}

	// Switch to normal 20% grace period: freshly rotated 24h cert must NOT rotate again.
	rotator.config.certInspector = certutil.NewCertUtil(20)
	prevCert := append([]byte(nil), sec.Data[CACertFile]...)
	rotator.checkAndRotateRootCert()
	if updatedCalls != 1 {
		t.Fatalf("fresh root cert unexpectedly rotated (calls=%d)", updatedCalls)
	}
	sec2, _ := client.CoreV1().Secrets("dubbo-system").Get(context.Background(), CASecret, metav1.GetOptions{})
	if !bytes.Equal(sec2.Data[CACertFile], prevCert) {
		t.Fatalf("fresh root cert in secret changed unexpectedly")
	}
}
