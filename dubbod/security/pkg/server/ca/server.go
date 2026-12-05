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
	"github.com/apache/dubbo-kubernetes/pkg/log"
	"time"

	"github.com/apache/dubbo-kubernetes/dubbod/security/pkg/pki/ca"
	caerror "github.com/apache/dubbo-kubernetes/dubbod/security/pkg/pki/error"
	"github.com/apache/dubbo-kubernetes/dubbod/security/pkg/pki/util"
	"github.com/apache/dubbo-kubernetes/pkg/monitoring"
	"github.com/apache/dubbo-kubernetes/pkg/security"
	"github.com/apache/dubbo-kubernetes/pkg/tracing"
	pb "github.com/dubml/api/security/v1alpha3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	serverCaLog = log.RegisterScope("serverca", "Aegis server log")

	caResultLabel = monitoring.CreateLabel("result")
	caCSRTotal    = monitoring.NewSum(
		"dubbod_ca_csr_requests_total",
		"Total number of certificate signing requests handled by dubbod CA.",
		monitoring.WithLabels("result"),
	)
	caCSRLatency = monitoring.NewDistribution(
		"dubbod_ca_csr_latency_seconds",
		"Latency distribution in seconds for dubbod CA CreateCertificate RPCs.",
		[]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5},
	)
)

type Server struct {
	pb.UnimplementedDubboCertificateServiceServer
	Authenticators []security.Authenticator
	serverCertTTL  time.Duration
	ca             CertificateAuthority
}

type CertificateAuthority interface {
	Sign(csrPEM []byte, opts ca.CertOpts) ([]byte, error)
	SignWithCertChain(csrPEM []byte, opts ca.CertOpts) ([]string, error)
	GetCAKeyCertBundle() *util.KeyCertBundle
}

func New(ca CertificateAuthority, ttl time.Duration, authenticators []security.Authenticator) (*Server, error) {
	server := &Server{
		Authenticators: authenticators,
		serverCertTTL:  ttl,
		ca:             ca,
	}

	return server, nil
}

func (s *Server) Register(grpcServer *grpc.Server) {
	pb.RegisterDubboCertificateServiceServer(grpcServer, s)
}

func (s *Server) CreateCertificate(ctx context.Context, request *pb.DubboCertificateRequest) (*pb.DubboCertificateResponse, error) {
	start := time.Now()
	ctx, span := tracing.StartSpan(ctx, "ca.create_certificate")
	defer func() {
		caCSRLatency.Record(time.Since(start).Seconds())
		span.End()
	}()

	caller, err := s.authenticate(ctx)
	if err != nil {
		caCSRTotal.With(caResultLabel.Value("auth_error")).Increment()
		span.RecordError(err)
		span.SetAttribute("ca.result", "auth_error")
		return nil, status.Error(codes.Unauthenticated, "request authenticate failure")
	}

	serverCaLog := serverCaLog.WithLabels("client", security.GetConnectionAddress(ctx))
	// By default, we will use the callers identity for the certificate
	var sans []string
	if caller != nil {
		sans = caller.Identities
	}
	crMetadata := request.Metadata.GetFields()
	certSigner := crMetadata[security.CertSigner].GetStringValue()
	if certSigner != "" {
		span.SetAttribute("ca.signer", certSigner)
	}
	_, _, certChainBytes, rootCertBytes := s.ca.GetCAKeyCertBundle().GetAll()
	certOpts := ca.CertOpts{
		SubjectIDs: sans,
		TTL:        time.Duration(request.ValidityDuration) * time.Second,
		ForCA:      false,
		CertSigner: certSigner,
	}
	var signErr error
	var cert []byte
	var respCertChain []string
	if certSigner == "" {
		cert, signErr = s.ca.Sign([]byte(request.Csr), certOpts)
	} else {
		serverCaLog.Debugf("signing CSR with cert chain")
		respCertChain, signErr = s.ca.SignWithCertChain([]byte(request.Csr), certOpts)
	}
	if signErr != nil {
		caCSRTotal.With(caResultLabel.Value("sign_error")).Increment()
		span.RecordError(signErr)
		span.SetAttribute("ca.result", "sign_error")
		serverCaLog.Errorf("CSR signing error: %v", signErr.Error())
		if caErr, ok := signErr.(*caerror.Error); ok {
			return nil, status.Errorf(caErr.HTTPErrorCode(), "CSR signing error (%v)", caErr)
		}
		return nil, status.Errorf(codes.Internal, "CSR signing error (%v)", signErr)
	}
	if certSigner == "" {
		respCertChain = []string{string(cert)}
		if len(certChainBytes) != 0 {
			respCertChain = append(respCertChain, string(certChainBytes))
		}
	}
	// expand `respCertChain` since each element might be a concatenated multi-cert PEM
	response := &pb.DubboCertificateResponse{}
	for _, pem := range respCertChain {
		for _, cert := range util.PemCertBytestoString([]byte(pem)) {
			// the trailing "\n" is added for backwards compatibility
			response.CertChain = append(response.CertChain, cert+"\n")
		}
	}
	// Per the spec: "... the root cert is the last element." so we do not want to flatten the root cert.
	if len(rootCertBytes) != 0 {
		response.CertChain = append(response.CertChain, string(rootCertBytes))
	}
	serverCaLog.Debugf("Responding with cert chain, %q", response.CertChain)
	caCSRTotal.With(caResultLabel.Value("success")).Increment()
	span.SetAttribute("ca.result", "success")
	serverCaLog.Debugf("CSR successfully signed, sans %v.", sans)
	return response, nil
}

func (s *Server) authenticate(ctx context.Context) (*security.Caller, error) {
	if len(s.Authenticators) == 0 {
		return nil, status.Error(codes.Unauthenticated, "CA authentication is not configured")
	}
	authCtx := security.AuthContext{
		GrpcContext: ctx,
	}
	for _, authenticator := range s.Authenticators {
		caller, err := authenticator.Authenticate(authCtx)
		if err == nil && caller != nil && len(caller.Identities) > 0 {
			return caller, nil
		}
	}
	return nil, status.Error(codes.Unauthenticated, "authentication failure")
}
