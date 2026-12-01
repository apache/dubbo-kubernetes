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
	"context"
	"strings"
	"time"

	"github.com/apache/dubbo-kubernetes/pkg/env"
	"github.com/apache/dubbo-kubernetes/pkg/log"
	"github.com/apache/dubbo-kubernetes/pkg/tracing"
	"github.com/apache/dubbo-kubernetes/pkg/version"
)

var (
	dubbodTracingEnabled = env.Register(
		"DUBBO_TRACING_ENABLED",
		false,
		"Enable OTLP distributed tracing for dubbod discovery and security components.",
	)
	dubbodOTLPEndpoint = env.Register(
		"DUBBO_OTLP_ENDPOINT",
		"",
		"OTLP gRPC collector endpoint for dubbod control-plane traces (e.g. opentelemetry-collector.dubbo-system.svc:4317).",
	)
	dubbodTracingSamplingRate = env.Register(
		"DUBBO_TRACING_SAMPLING_RATE",
		1.0,
		"Sampling ratio [0.0, 1.0] for dubbod control-plane traces.",
	)
	dubbodTracingServiceName = env.Register(
		"DUBBO_TRACING_SERVICE_NAME",
		"dubbod",
		"OpenTelemetry service.name reported by dubbod.",
	)
	dubbodTracingInsecure = env.Register(
		"DUBBO_TRACING_INSECURE",
		true,
		"Use plaintext gRPC when exporting dubbod traces to the OTLP collector.",
	)
)

func tracingConfigFromEnv() tracing.Config {
	endpoint := strings.TrimSpace(dubbodOTLPEndpoint.Get())
	enabled := dubbodTracingEnabled.Get() || endpoint != ""
	if enabled && endpoint == "" {
		enabled = false
	}
	return tracing.Config{
		Enabled:        enabled,
		ServiceName:    dubbodTracingServiceName.Get(),
		ServiceVersion: version.Info.Version,
		OTLPEndpoint:   endpoint,
		Insecure:       dubbodTracingInsecure.Get(),
		SamplingRate:   dubbodTracingSamplingRate.Get(),
	}
}

func (s *Server) initTracing() error {
	cfg := tracingConfigFromEnv()
	if !cfg.Enabled {
		tracing.SetGlobal(tracing.NewNoopProvider())
		return nil
	}
	tp, err := tracing.NewProvider(cfg, nil)
	if err != nil {
		log.Warnf("failed to initialize dubbod OTLP tracing (continuing without tracing): %v", err)
		tracing.SetGlobal(tracing.NewNoopProvider())
		return nil
	}
	tracing.SetGlobal(tp)
	log.Infof("dubbod OTLP tracing initialized (endpoint=%s, sampling=%.2f)", cfg.OTLPEndpoint, cfg.SamplingRate)

	s.addStartFunc("tracing", func(stop <-chan struct{}) error {
		go func() {
			<-stop
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := tp.Shutdown(ctx); err != nil {
				log.Warnf("error shutting down dubbod OTLP tracer provider: %v", err)
			}
			tracing.SetGlobal(tracing.NewNoopProvider())
		}()
		return nil
	})
	return nil
}
