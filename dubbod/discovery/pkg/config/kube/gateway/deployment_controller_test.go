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

package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	telemetryconfig "github.com/apache/dubbo-kubernetes/pkg/config/telemetry"
	"github.com/apache/dubbo-kubernetes/pkg/kube/inject"
	apitelemetry "github.com/dubml/api/telemetry/v1alpha3"
	typeapi "github.com/dubml/api/type/v1alpha3"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/types/known/wrapperspb"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestBuildGatewayBootstrapConfig(t *testing.T) {
	raw, hash, err := buildGatewayBootstrapConfig(
		"https://dubbod.dubbo-system.svc:26012",
		[]string{"public-dubbo.app.svc.cluster.local:80"},
		"Kubernetes",
		"cluster.local",
	)
	if err != nil {
		t.Fatal(err)
	}
	if hash == "" {
		t.Fatal("expected bootstrap config hash")
	}

	var cfg gatewayBootstrapConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.XDSAddress != "https://dubbod.dubbo-system.svc:26012" {
		t.Fatalf("unexpected xDS address: %s", cfg.XDSAddress)
	}
	if diff := cmp.Diff([]string{"public-dubbo.app.svc.cluster.local:80"}, cfg.ListenerNames); diff != "" {
		t.Fatalf("unexpected listener names (-want +got):\n%s", diff)
	}
	if cfg.ClusterID != "Kubernetes" || cfg.DNSDomain != "cluster.local" {
		t.Fatalf("unexpected bootstrap identity: %#v", cfg)
	}
}

func TestManagedGatewayRequiresSecureADS(t *testing.T) {
	controller := &DeploymentController{systemNamespace: "dubbo-system"}
	raw, _, err := controller.buildGatewayBootstrapConfig(gatewayv1.Gateway{}, "gateway", nil)
	if err != nil || !strings.Contains(raw, "https://dubbod.dubbo-system.svc:26012") {
		t.Fatalf("managed gateway must default to authenticated ADS: %s, %v", raw, err)
	}
	if _, _, err := buildGatewayBootstrapConfig("http://dubbod.dubbo-system.svc:26010", nil, "", ""); err == nil {
		t.Fatal("managed gateway must reject plaintext ADS")
	}
}

func TestExtractServicePortsTargetsGRPCInbound(t *testing.T) {
	gw := gatewayv1.Gateway{
		Spec: gatewayv1.GatewaySpec{
			Listeners: []gatewayv1.Listener{
				{Name: "http", Protocol: gatewayv1.HTTPProtocolType, Port: 8080},
				{Name: "tls", Protocol: gatewayv1.TLSProtocolType, Port: 8443},
			},
		},
	}

	ports := extractServicePorts(gw)
	if len(ports) != 1 {
		t.Fatalf("expected only the http listener port, got %#v", ports)
	}
	if ports[0].Name != "http" || ports[0].Port != 8080 || ports[0].TargetPort.IntValue() != 15080 {
		t.Fatalf("unexpected http service port: %#v", ports[0])
	}
}

func TestServiceTypeForGatewayUsesAnnotation(t *testing.T) {
	gw := gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{serviceTypeAnnotation: "NodePort"},
		},
	}

	if got := serviceTypeForGateway(gw, corev1.ServiceTypeLoadBalancer); got != corev1.ServiceTypeNodePort {
		t.Fatalf("serviceType = %s, want NodePort", got)
	}
}

func TestGatewayReplicas(t *testing.T) {
	tests := []struct {
		name       string
		annotation string
		fallback   int32
		want       int32
	}{
		{name: "unset takes the installed default", fallback: 2, want: 2},
		{name: "installed default is honored", fallback: 5, want: 5},
		{name: "explicit count wins", annotation: "4", fallback: 2, want: 4},
		{name: "zero scales the gateway down deliberately", annotation: "0", fallback: 2, want: 0},
		{name: "negative falls back to the default", annotation: "-1", fallback: 2, want: 2},
		{name: "garbage falls back to the default", annotation: "many", fallback: 2, want: 2},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			meta := metav1.ObjectMeta{}
			if test.annotation != "" {
				meta.Annotations = map[string]string{replicasAnnotation: test.annotation}
			}
			got := gatewayReplicasWithDefault(gatewayv1.Gateway{ObjectMeta: meta}, test.fallback)
			if got != test.want {
				t.Fatalf("gatewayReplicasWithDefault() = %d, want %d", got, test.want)
			}
		})
	}
}

// TestInstalledGatewayReplicasRejectsUnusableSettings guards the mesh-wide
// default: zero would make every gateway default to serving no traffic at all,
// which is never what an dubboop means by "the default".
func TestInstalledGatewayReplicasRejectsUnusableSettings(t *testing.T) {
	if got := installedGatewayReplicas(); got < 1 {
		t.Fatalf("installedGatewayReplicas() = %d, want at least 1", got)
	}
	if got := gatewayReplicas(gatewayv1.Gateway{}); got < 1 {
		t.Fatalf("gatewayReplicas() with no annotation = %d, want at least 1", got)
	}
}

func TestObservabilityConfigForGatewayDefaults(t *testing.T) {
	cfg := resolveGatewayObservability(gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "public", Namespace: "app"},
	}, "dubbo-system", nil)

	if cfg.OtelEndpoint != "" {
		t.Fatalf("otel endpoint = %q, want empty", cfg.OtelEndpoint)
	}
	if cfg.OtelServiceName != "gateway.app.public" {
		t.Fatalf("otel service name = %q", cfg.OtelServiceName)
	}
	if cfg.OtelSampling != "100" {
		t.Fatalf("otel sampling = %q", cfg.OtelSampling)
	}
	if cfg.AccessLog != "true" {
		t.Fatalf("access log = %q", cfg.AccessLog)
	}
	if cfg.AccessLogFormat != "text" {
		t.Fatalf("access log format = %q", cfg.AccessLogFormat)
	}
}

func TestObservabilityConfigForGatewayAccessLogAnnotations(t *testing.T) {
	cfg := resolveGatewayObservability(gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "public",
			Namespace: "app",
			Annotations: map[string]string{
				accessLogAnnotation:       "false",
				accessLogFormatAnnotation: "json",
			},
		},
	}, "dubbo-system", nil)

	if cfg.OtelEndpoint != "" {
		t.Fatalf("otel endpoint = %q", cfg.OtelEndpoint)
	}
	if cfg.OtelServiceName != "gateway.app.public" {
		t.Fatalf("otel service name = %q", cfg.OtelServiceName)
	}
	if cfg.OtelSampling != "100" {
		t.Fatalf("otel sampling = %q", cfg.OtelSampling)
	}
	if cfg.AccessLog != "false" {
		t.Fatalf("access log = %q", cfg.AccessLog)
	}
	if cfg.AccessLogFormat != "json" {
		t.Fatalf("access log format = %q", cfg.AccessLogFormat)
	}
}

func TestObservabilityConfigForGatewayInvalidAccessLogAnnotationsFallBack(t *testing.T) {
	cfg := resolveGatewayObservability(gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "public",
			Namespace: "app",
			Annotations: map[string]string{
				accessLogAnnotation:       "maybe",
				accessLogFormatAnnotation: "yaml",
			},
		},
	}, "dubbo-system", nil)
	if cfg.AccessLog != "true" {
		t.Fatalf("access log = %q, want true", cfg.AccessLog)
	}
	if cfg.AccessLogFormat != "text" {
		t.Fatalf("access log format = %q, want text", cfg.AccessLogFormat)
	}
}

func TestGetDefaultNameIsolatesGateways(t *testing.T) {
	spec := &gatewayv1.GatewaySpec{GatewayClassName: "dubbo"}
	if got := getDefaultName("test-gateway", spec, false); got != "test-gateway-dubbo" {
		t.Fatalf("derived name = %q, want test-gateway-dubbo", got)
	}
	if got := getDefaultName("public", spec, false); got != "public-dubbo" {
		t.Fatalf("derived name = %q, want public-dubbo", got)
	}
	if got := getDefaultName("private", spec, true); got != "private" {
		t.Fatalf("name with suffix disabled = %q, want private", got)
	}
}

func TestManagedGatewayResourceCleanupRequiresMatchingGateway(t *testing.T) {
	labels := map[string]string{
		"gateway.dubbo.apache.org/managed":       "dubbo.apache.org-gateway-controller",
		"gateway.networking.k8s.io/gateway-name": "public",
	}
	if !isManagedGatewayResourceFor(labels, "public") {
		t.Fatal("matching managed resource was not recognized")
	}
	if isManagedGatewayResourceFor(labels, "test-gateway") {
		t.Fatal("cleanup would delete another Gateway's resources")
	}
}

func TestKubeGatewayTemplateRendersGatewayResources(t *testing.T) {
	templatePath := filepath.Join("..", "..", "..", "..", "..", "..", "manifests", "charts", "dubbod", "files", "kube-gateway.yaml")
	raw, err := os.ReadFile(templatePath)
	if err != nil {
		t.Fatal(err)
	}
	cfgYAML, err := yaml.Marshal(inject.Config{RawTemplates: inject.RawTemplates{"gateway": string(raw)}})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := inject.UnmarshalConfig(cfgYAML)
	if err != nil {
		t.Fatal(err)
	}

	controller := &DeploymentController{
		injectConfig: func() inject.Config {
			return cfg
		},
	}
	input := TemplateInput{
		Gateway: &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "public", Namespace: "app"},
		},
		DeploymentName:      "public-dubbo",
		ServiceAccount:      "public-dubbo",
		Ports:               []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt(15080)}},
		ServiceType:         corev1.ServiceTypeLoadBalancer,
		Revision:            "default",
		BootstrapConfig:     "{\n  \"xds_address\": \"https://dubbod.dubbo-system.svc:26012\",\n  \"listener_names\": [\n    \"public-dubbo.app.svc.cluster.local:80\"\n  ],\n  \"cluster_id\": \"Kubernetes\",\n  \"dns_domain\": \"cluster.local\"\n}\n",
		BootstrapConfigHash: "abc123",
		GatewayImage:        "apache/dubbo-gateway:test",
		SystemNamespace:     "dubbo-system",
		ClusterID:           "Kubernetes",
		DomainSuffix:        "cluster.local",
		OtelServiceName:     "gateway.app.public",
		OtelSampling:        "100",
		AccessLog:           "true",
		AccessLogFormat:     "text",
	}
	rendered, err := controller.render("gateway", input)
	if err != nil {
		t.Fatal(err)
	}
	if len(rendered) != 6 {
		t.Fatalf("expected 6 rendered resources, got %d", len(rendered))
	}
	if strings.Contains(string(raw), "{{") {
		t.Fatal("the bundled gateway resource base still uses Go template syntax")
	}
	var cm corev1.ConfigMap
	var sa corev1.ServiceAccount
	var role rbacv1.Role
	var binding rbacv1.RoleBinding
	var deployment appsv1.Deployment
	var service corev1.Service
	for i, obj := range []any{&cm, &sa, &role, &binding, &deployment, &service} {
		if err := yaml.UnmarshalStrict([]byte(rendered[i]), obj); err != nil {
			t.Fatalf("decode gateway resource %d: %v", i, err)
		}
	}
	if cm.Namespace != "app" || cm.Name != "public-dubbo-bootstrap" || cm.Data["bootstrap.json"] != input.BootstrapConfig {
		t.Fatalf("gateway bootstrap ConfigMap mismatch: %+v", cm)
	}
	if sa.Name != input.ServiceAccount || sa.AutomountServiceAccountToken == nil || !*sa.AutomountServiceAccountToken ||
		role.Name != "public-dubbo-credentials" || len(role.Rules) != 1 || strings.Join(role.Rules[0].Resources, ",") != "secrets" ||
		binding.RoleRef.Name != role.Name || len(binding.Subjects) != 1 || binding.Subjects[0].Name != sa.Name || binding.Subjects[0].Namespace != "app" {
		t.Fatal("gateway ServiceAccount and credential RBAC references do not match")
	}
	pod := deployment.Spec.Template
	if deployment.Name != "public-dubbo" || deployment.Namespace != "app" || pod.Spec.ServiceAccountName != sa.Name ||
		pod.Labels["inherent.dubbo.apache.org/inject"] != "true" || pod.Annotations["inject.dubbo.apache.org/templates"] != "triple-engine" ||
		pod.Annotations["gateway.dubbo.apache.org/bootstrap-hash"] != input.BootstrapConfigHash ||
		pod.Annotations["prometheus.io/scrape"] != "true" || pod.Annotations["prometheus.io/path"] != "/metrics" ||
		pod.Annotations["prometheus.io/port"] != "26021" || pod.Spec.Volumes[0].ConfigMap.Name != cm.Name {
		t.Fatalf("gateway pod settings did not render: %+v", pod)
	}
	instance := "app.kubernetes.io/instance"
	if deployment.Spec.Selector.MatchLabels[instance] != "public-dubbo" ||
		pod.Labels[instance] != "public-dubbo" || service.Spec.Selector[instance] != "public-dubbo" {
		t.Fatal("gateway selectors do not match pod instance labels")
	}
	c := pod.Spec.Containers[0]
	if c.Image != input.GatewayImage || c.Ports[0].ContainerPort != 15080 ||
		service.Spec.Ports[0].TargetPort.IntValue() != 15080 || service.Spec.Ports[0].Protocol != corev1.ProtocolTCP ||
		service.Labels["inherent.dubbo.apache.org/inject"] != "false" {
		t.Fatal("gateway listener or Service did not render")
	}
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	for k, want := range map[string]string{
		"GATEWAY_BOOTSTRAP": "/etc/gateway/bootstrap.json", "GATEWAY_HTTP_ADDR": "0.0.0.0:15080",
		"GATEWAY_NAME": "public", "GATEWAY_OTEL_SERVICE_NAME": "gateway.app.public",
		"GATEWAY_OTEL_SAMPLING_PERCENTAGE": "100", "GATEWAY_ACCESS_LOG": "true", "GATEWAY_ACCESS_LOG_FORMAT": "text",
	} {
		if env[k] != want {
			t.Fatalf("%s = %q, want %q", k, env[k], want)
		}
	}
	if _, ok := env["GATEWAY_OTEL_ENDPOINT"]; ok {
		t.Fatal("an unset optional OTLP endpoint should be omitted")
	}

	// Render a different Gateway from the same configuration, not a second static copy.
	input.Gateway = &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "other"}}
	input.DeploymentName, input.ServiceAccount = "edge-dubbo", "edge-identity"
	input.Replicas, input.ServiceType = 2, corev1.ServiceTypeNodePort
	input.Ports = []corev1.ServicePort{
		{Name: "http", Port: 8080, TargetPort: intstr.FromInt(18080), NodePort: 31080},
		{Name: "extra", Port: 8081, TargetPort: intstr.FromString("http"), NodePort: 31081},
	}
	input.OtelEndpoint = "http://tracing.dubbo-system.svc:4317"
	input.AccessLogFilter = "response.code >= 500"
	rendered, err = controller.render("gateway", input)
	if err != nil {
		t.Fatal(err)
	}
	if len(rendered) != 7 {
		t.Fatalf("expected a PDB at two replicas, got %d resources", len(rendered))
	}
	var second appsv1.Deployment
	var secondService corev1.Service
	if err := yaml.UnmarshalStrict([]byte(rendered[4]), &second); err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict([]byte(rendered[5]), &secondService); err != nil {
		t.Fatal(err)
	}
	if second.Namespace != "other" || second.Name != "edge-dubbo" || secondService.Name != second.Name ||
		second.Spec.Template.Spec.ServiceAccountName != "edge-identity" || *second.Spec.Replicas != 2 ||
		second.Spec.Template.Spec.TopologySpreadConstraints[0].LabelSelector.MatchLabels[instance] != second.Name ||
		secondService.Spec.Type != corev1.ServiceTypeNodePort || len(secondService.Spec.Ports) != 2 ||
		secondService.Spec.Ports[0].Port != 8080 || secondService.Spec.Ports[0].TargetPort.IntValue() != 18080 ||
		secondService.Spec.Ports[0].NodePort != 31080 || secondService.Spec.Ports[1].TargetPort.StrVal != "http" {
		t.Fatalf("unexpected second gateway: %+v / %+v", second.Spec, secondService.Spec)
	}
	env = map[string]string{}
	for _, e := range second.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env["GATEWAY_NAME"] != "edge" || env["GATEWAY_OTEL_ENDPOINT"] != input.OtelEndpoint ||
		env["GATEWAY_ACCESS_LOG_FILTER"] != input.AccessLogFilter {
		t.Fatalf("gateway env not updated: %v", env)
	}
}

// TestKubeGatewayTemplateRendersHighAvailabilityResources covers the path a
// real reconcile takes: gatewayReplicas defaults to 2, which must produce a
// disruption budget and spread the pods. At one replica the budget has to be
// omitted, or minAvailable 1 blocks every voluntary eviction of that pod.
func TestKubeGatewayTemplateRendersHighAvailabilityResources(t *testing.T) {
	templatePath := filepath.Join("..", "..", "..", "..", "..", "..", "manifests", "charts", "dubbod", "files", "kube-gateway.yaml")
	raw, err := os.ReadFile(templatePath)
	if err != nil {
		t.Fatal(err)
	}
	cfgYAML, err := yaml.Marshal(inject.Config{RawTemplates: inject.RawTemplates{"gateway": string(raw)}})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := inject.UnmarshalConfig(cfgYAML)
	if err != nil {
		t.Fatal(err)
	}
	controller := &DeploymentController{
		injectConfig: func() inject.Config {
			return cfg
		},
	}
	input := TemplateInput{
		Gateway: &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "public", Namespace: "app"},
		},
		DeploymentName:      "public-dubbo",
		ServiceAccount:      "public-dubbo",
		Ports:               []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt(15080)}},
		ServiceType:         corev1.ServiceTypeLoadBalancer,
		Replicas:            gatewayReplicas(gatewayv1.Gateway{}),
		Revision:            "default",
		BootstrapConfig:     "{}\n",
		BootstrapConfigHash: "abc123",
		GatewayImage:        "apache/dubbo-gateway:test",
	}

	rendered, err := controller.render("gateway", input)
	if err != nil {
		t.Fatal(err)
	}
	if len(rendered) != 7 {
		t.Fatalf("rendered %d resources, want 7 including credential RBAC and disruption budget", len(rendered))
	}
	joined := strings.Join(rendered, "\n---\n")
	for _, want := range []string{
		"replicas: 2",
		"kind: PodDisruptionBudget",
		"minAvailable: 1",
		"podAntiAffinity",
		"topologySpreadConstraints",
		"whenUnsatisfiable: ScheduleAnyway",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("high availability output missing %q:\n%s", want, joined)
		}
	}

	input.Replicas = 1
	rendered, err = controller.render("gateway", input)
	if err != nil {
		t.Fatal(err)
	}
	if len(rendered) != 6 {
		t.Fatalf("rendered %d resources at one replica, want 6 without a disruption budget", len(rendered))
	}
	joined = strings.Join(rendered, "\n---\n")
	if strings.Contains(joined, "kind: PodDisruptionBudget") {
		t.Fatalf("disruption budget rendered for a single replica:\n%s", joined)
	}
	if strings.Contains(joined, "topologySpreadConstraints") {
		t.Fatalf("topology spread rendered for a single replica:\n%s", joined)
	}
}

func TestResolveGatewayObservabilityTelemetryHierarchy(t *testing.T) {
	resources := []telemetryconfig.Resource{
		{
			Name: "mesh-default", Namespace: "dubbo-system", CreationTimestamp: time.Unix(1, 0),
			Spec: &apitelemetry.Telemetry{Tracing: []*apitelemetry.Tracing{{
				Providers:                []*apitelemetry.Tracing_TracingProvider{{Name: "localtrace"}},
				Tags:                     []*apitelemetry.Tracing_Tag{{Name: "foo", Value: "bar"}},
				RandomSamplingPercentage: wrapperspb.Double(100),
			}}, Logging: []*apitelemetry.Logging{{
				Providers: []*apitelemetry.Logging_LoggingProvider{{Name: telemetryconfig.OTELLogProvider}},
				Match:     &apitelemetry.Logging_Match{Mode: apitelemetry.Logging_Match_SERVER},
				Filter:    &apitelemetry.Logging_Filter{Expression: "response.code >= 500"},
				Tags:      []*apitelemetry.Logging_Tag{{Name: "environment", Value: "test"}},
			}}},
		},
		{
			Name: "namespace-override", Namespace: "app", CreationTimestamp: time.Unix(2, 0),
			Spec: &apitelemetry.Telemetry{Tracing: []*apitelemetry.Tracing{{
				Tags:                     []*apitelemetry.Tracing_Tag{{Name: "userId", Value: "unknown"}},
				RandomSamplingPercentage: wrapperspb.Double(25),
			}}},
		},
	}
	gw := gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{
		Name: "public", Namespace: "app", Labels: map[string]string{"app": "frontend"},
	}}

	cfg := resolveGatewayObservability(gw, "dubbo-system", resources)
	if want := "http://tracing.dubbo-system.svc:4317"; cfg.OtelEndpoint != want {
		t.Fatalf("otel endpoint = %q, want %q", cfg.OtelEndpoint, want)
	}
	if cfg.OtelSampling != "25" {
		t.Fatalf("otel sampling = %q, want 25", cfg.OtelSampling)
	}
	if cfg.OtelTags != `{"userId":"unknown"}` {
		t.Fatalf("otel tags = %q", cfg.OtelTags)
	}
	if cfg.OtelLogsEndpoint != "http://opentelemetry-collector.dubbo-system.svc:4317" ||
		cfg.AccessLog != "true" || cfg.AccessLogMode != "SERVER" ||
		cfg.AccessLogFilter != "response.code >= 500" ||
		cfg.AccessLogTags != `{"environment":"test"}` {
		t.Fatalf("access logging = %#v", cfg)
	}
	resources = append(resources, telemetryconfig.Resource{
		Name: "workload-override", Namespace: "app", CreationTimestamp: time.Unix(3, 0),
		Spec: &apitelemetry.Telemetry{
			Selector: &typeapi.WorkloadSelector{MatchLabels: map[string]string{"app": "frontend"}},
			Tracing:  []*apitelemetry.Tracing{{DisableSpanReporting: wrapperspb.Bool(true)}},
		},
	})
	if cfg := resolveGatewayObservability(gw, "dubbo-system", resources); cfg.OtelEndpoint != "" {
		t.Fatalf("otel endpoint = %q, want empty when workload disables reporting", cfg.OtelEndpoint)
	}
}

func TestGatewayRenderKeepsLegacyTemplate(t *testing.T) {
	cfg, err := inject.UnmarshalConfig([]byte("templates:\n  gateway: |\n    kind: Service\n    metadata:\n      name: {{ .DeploymentName }}\n"))
	if err != nil {
		t.Fatal(err)
	}
	controller := &DeploymentController{injectConfig: func() inject.Config { return cfg }}
	out, err := controller.render("gateway", TemplateInput{DeploymentName: "legacy-dubbo"})
	if err != nil || len(out) != 1 || !strings.Contains(out[0], "name: legacy-dubbo") {
		t.Fatalf("legacy gateway template did not render: %v, %v", out, err)
	}
}
