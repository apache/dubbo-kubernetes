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

package triplegen

import (
	"testing"

	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/model"
	"github.com/apache/dubbo-kubernetes/pkg/config"
	"github.com/apache/dubbo-kubernetes/pkg/config/schema/gvk"
	telemetryconfig "github.com/apache/dubbo-kubernetes/pkg/config/telemetry"
	"github.com/apache/dubbo-kubernetes/pkg/wellknown"
	apitelemetry "github.com/dubml/api/telemetry/v1alpha3"
	hcmv1 "github.com/dubml/xds-api/extensions/filters/v1/network/http_connection_manager"
	listener "github.com/dubml/xds-api/listener/v1"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestBuildListenersIncludesTelemetryPolicyFilter(t *testing.T) {
	svc := newRDSTestService("order", "shop", "order.shop.svc.cluster.local", 50051)
	telCfg := config.Config{
		Meta: config.Meta{
			GroupVersionKind: gvk.Telemetry,
			Name:             "shop-telemetry",
			Namespace:        "shop",
		},
		Spec: &apitelemetry.Telemetry{
			Tracing: []*apitelemetry.Tracing{{
				Providers:                []*apitelemetry.Tracing_TracingProvider{{Name: telemetryconfig.LocalTraceProvider}},
				RandomSamplingPercentage: wrapperspb.Double(25),
				Tags:                     []*apitelemetry.Tracing_Tag{{Name: "env", Value: "prod"}},
			}},
			Metrics: []*apitelemetry.Metrics{{
				Providers: []*apitelemetry.Metrics_MetricsProvider{{Name: telemetryconfig.PrometheusProvider}},
				Enabled:   wrapperspb.Bool(true),
			}},
			Logging: []*apitelemetry.Logging{{
				Providers: []*apitelemetry.Logging_LoggingProvider{{Name: telemetryconfig.OTELLogProvider}},
			}},
		},
	}

	push := newRDSTestPushContext(t, []config.Config{telCfg}, []*model.Service{svc})
	node := &model.Proxy{
		ID:        "inherent~10.0.0.5~client.shop~shop.svc.cluster.local",
		DNSDomain: "shop.svc.cluster.local",
		Metadata: &model.NodeMetadata{
			Generator: "triple",
			Namespace: "shop",
		},
	}

	gen := &TripleConfigGenerator{}
	resources := gen.BuildListeners(node, push, []string{"order.shop.svc.cluster.local:50051"})
	if len(resources) != 1 {
		t.Fatalf("resources = %d, want 1", len(resources))
	}

	ll := &listener.Listener{}
	if err := resources[0].Resource.UnmarshalTo(ll); err != nil {
		t.Fatalf("unmarshal listener: %v", err)
	}
	hcm := &hcmv1.HttpConnectionManager{}
	if err := ll.GetApiListener().GetApiListener().UnmarshalTo(hcm); err != nil {
		t.Fatalf("unmarshal hcm: %v", err)
	}
	filters := hcm.GetHttpFilters()
	if len(filters) != 2 {
		t.Fatalf("http_filters = %d, want 2 (telemetry + router)", len(filters))
	}
	if filters[0].GetName() != TelemetryHTTPFilterName {
		t.Fatalf("filter[0] = %q, want %q", filters[0].GetName(), TelemetryHTTPFilterName)
	}
	if filters[1].GetName() != wellknown.HTTPRouter {
		t.Fatalf("filter[1] = %q, want %q", filters[1].GetName(), wellknown.HTTPRouter)
	}

	st := &structpb.Struct{}
	if err := filters[0].GetTypedConfig().UnmarshalTo(st); err != nil {
		t.Fatalf("unmarshal telemetry filter config: %v", err)
	}
	fields := st.AsMap()
	if fields["tracing_enabled"] != true || fields["metrics_enabled"] != true || fields["logging_enabled"] != true {
		t.Fatalf("unexpected telemetry toggles: %+v", fields)
	}
	if fields["sampling_ratio"] != 0.25 {
		t.Fatalf("sampling_ratio = %v, want 0.25", fields["sampling_ratio"])
	}
	if fields["otlp_endpoint"] != "http://tracing.dubbo-system.svc:4317" {
		t.Fatalf("otlp_endpoint = %v", fields["otlp_endpoint"])
	}
	if fields["otlp_logs_endpoint"] != "http://opentelemetry-collector.dubbo-system.svc:4317" {
		t.Fatalf("otlp_logs_endpoint = %v", fields["otlp_logs_endpoint"])
	}
}
