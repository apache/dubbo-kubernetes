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

package inject

import (
	"encoding/json"
	"strings"
	"testing"

	telemetryconfig "github.com/apache/dubbo-kubernetes/pkg/config/telemetry"
	meshv1alpha1 "github.com/dubml/api/mesh/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func testSDKAgentTemplates(t *testing.T) Templates {
	t.Helper()
	templates, err := ParseTemplates(RawTemplates{
		InherentTripleTemplateName: `
metadata:
  annotations:
    cni.dubbo.apache.org/redirection: enabled
spec:
  volumes:
    - name: dubbo-xds
      secret:
        secretName: dubbo-xds
        defaultMode: 420
`,
	})
	if err != nil {
		t.Fatalf("ParseTemplates() failed: %v", err)
	}
	return templates
}

func injectAndDecodePod(t *testing.T, params InjectionParameters) *corev1.Pod {
	t.Helper()
	if params.valuesConfig.raw == "" {
		vc, err := NewValuesConfig("{}")
		if err != nil {
			t.Fatalf("NewValuesConfig() failed: %v", err)
		}
		params.valuesConfig = vc
	}
	patchBytes, err := injectPod(params)
	if err != nil {
		t.Fatalf("injectPod() failed: %v", err)
	}
	if len(patchBytes) == 0 {
		t.Fatalf("injectPod() returned empty patch")
	}
	mergedPod, injectedPod, err := RunTemplate(params)
	if err != nil {
		t.Fatalf("RunTemplate() failed: %v", err)
	}
	if err := postProcessPod(mergedPod, *injectedPod, params); err != nil {
		t.Fatalf("postProcessPod() failed: %v", err)
	}
	return mergedPod
}

func TestSDKAgentInjectJavaRuntime(t *testing.T) {
	templates := testSDKAgentTemplates(t)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "order-svc-1",
			Namespace: "shop",
			Annotations: map[string]string{
				SDKAgentInjectAnnotation:  "true",
				SDKAgentRuntimeAnnotation: "java",
				SDKAgentOptsAnnotation:    "logLevel=debug",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "example/order-svc:v1",
				Env: []corev1.EnvVar{{
					Name:  "JAVA_TOOL_OPTIONS",
					Value: "-Xmx512m",
				}},
			}},
		},
	}

	patched := injectAndDecodePod(t, InjectionParameters{
		pod:             pod,
		requestUID:      types.UID("req-java-1"),
		deployMeta:      types.NamespacedName{Name: "order-svc", Namespace: "shop"},
		templates:       templates,
		defaultTemplate: []string{InherentTripleTemplateName},
		meshConfig: &meshv1alpha1.MeshConfig{
			TrustDomain: "cluster.local",
			DefaultConfig: &meshv1alpha1.ProxyConfig{
				DiscoveryAddress: "dubbod.dubbo-system.svc:26012",
			},
		},
		agentConfig: SDKAgentConfig{
			Image:               "registry.example.com/dubbo-sdk-agent-java:0.5.0",
			ImagePullPolicy:     "Always",
			DefaultOTLPEndpoint: "http://opentelemetry-collector.dubbo-system.svc:4317",
		},
	})

	if len(patched.Spec.Containers) != 1 {
		t.Fatalf("runtime containers = %d, want 1 (1/1 proxyless pod)", len(patched.Spec.Containers))
	}
	if len(patched.Spec.InitContainers) != 1 {
		t.Fatalf("initContainers = %d, want 1", len(patched.Spec.InitContainers))
	}
	initC := patched.Spec.InitContainers[0]
	if initC.Name != SDKAgentInitContainerName {
		t.Fatalf("initContainer name = %q, want %q", initC.Name, SDKAgentInitContainerName)
	}
	if initC.Image != "registry.example.com/dubbo-sdk-agent-java:0.5.0" {
		t.Fatalf("initContainer image = %q", initC.Image)
	}
	if initC.ImagePullPolicy != corev1.PullAlways {
		t.Fatalf("initContainer pullPolicy = %q, want Always", initC.ImagePullPolicy)
	}
	if !hasMount(initC.VolumeMounts, SDKAgentVolumeName, SDKAgentMountPath, false) {
		t.Fatalf("initContainer missing writable mount for %s", SDKAgentVolumeName)
	}

	app := patched.Spec.Containers[0]
	if !hasMount(app.VolumeMounts, SDKAgentVolumeName, SDKAgentMountPath, true) {
		t.Fatalf("app container missing read-only mount for %s", SDKAgentVolumeName)
	}
	wantJavaOpts := "-javaagent:/var/run/dubbo/sdk-agent/dubbo-sdk-agent.jar=logLevel=debug -Xmx512m"
	if !hasEnv(app.Env, "JAVA_TOOL_OPTIONS", wantJavaOpts) {
		t.Fatalf("JAVA_TOOL_OPTIONS not merged properly; got envs: %+v", app.Env)
	}
	for _, want := range []struct{ k, v string }{
		{"DUBBO_SDK_AGENT_ENABLED", "true"},
		{"DUBBO_SDK_AGENT_RUNTIME", "java"},
		{"DUBBO_SDK_AGENT_BOOTSTRAP", InherentTripleBootstrapPath},
		{"DUBBO_CA_ROOT_CERT", "/etc/dubbo/proxy/root-cert.pem"},
		{"DUBBO_CERT_CHAIN", "/etc/dubbo/proxy/cert-chain.pem"},
		{"DUBBO_PRIVATE_KEY", "/etc/dubbo/proxy/key.pem"},
		{"OTEL_EXPORTER_OTLP_ENDPOINT", "http://opentelemetry-collector.dubbo-system.svc:4317"},
		{"OTEL_SERVICE_NAME", "order-svc.shop"},
	} {
		if !hasEnv(app.Env, want.k, want.v) {
			t.Fatalf("expected env %s=%q", want.k, want.v)
		}
	}
	if got := patched.Annotations[CNIRedirectionAnnotation]; got != "disabled" {
		t.Fatalf("cni redirection = %q, want disabled for pure proxyless sdk-agent pod", got)
	}

	var status SDKAgentInjectionStatus
	if err := json.Unmarshal([]byte(patched.Annotations[SDKAgentStatusAnnotation]), &status); err != nil {
		t.Fatalf("unmarshal sdk-agent status: %v", err)
	}
	if status.Runtime != "java" || status.Mode != "init-agent" || status.InitContainer != SDKAgentInitContainerName {
		t.Fatalf("unexpected status: %+v", status)
	}
}

func TestSDKAgentInjectNodeAndPythonRuntimes(t *testing.T) {
	templates := testSDKAgentTemplates(t)
	cases := []struct {
		name        string
		runtime     string
		existingEnv corev1.EnvVar
		wantEnvName string
		wantEnvVal  string
		wantImage   string
	}{
		{
			name:        "nodejs",
			runtime:     "node",
			existingEnv: corev1.EnvVar{Name: "NODE_OPTIONS", Value: "--max-old-space-size=1024"},
			wantEnvName: "NODE_OPTIONS",
			wantEnvVal:  "--require /var/run/dubbo/sdk-agent/preload.js --max-old-space-size=1024",
			wantImage:   "registry.example.com/custom-node-agent:test",
		},
		{
			name:        "python",
			runtime:     "python",
			existingEnv: corev1.EnvVar{Name: "PYTHONPATH", Value: "/app/lib"},
			wantEnvName: "PYTHONPATH",
			wantEnvVal:  "/var/run/dubbo/sdk-agent/python:/app/lib",
			wantImage:   "registry.example.com/custom-python-agent:test",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "svc-" + tc.name,
					Namespace: "default",
					Annotations: map[string]string{
						SDKAgentRuntimeAnnotation: tc.runtime,
						SDKAgentImageAnnotation:   tc.wantImage,
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "app",
						Image: "example/app:v1",
						Env:   []corev1.EnvVar{tc.existingEnv},
					}},
				},
			}
			patched := injectAndDecodePod(t, InjectionParameters{
				pod:             pod,
				requestUID:      types.UID("req-" + tc.name),
				templates:       templates,
				defaultTemplate: []string{InherentTripleTemplateName},
				agentConfig: SDKAgentConfig{
					Image: "registry.example.com/shared-agent:test",
				},
			})
			if len(patched.Spec.InitContainers) != 1 || patched.Spec.InitContainers[0].Image != tc.wantImage {
				t.Fatalf("unexpected initContainers: %+v", patched.Spec.InitContainers)
			}
			if !hasEnv(patched.Spec.Containers[0].Env, tc.wantEnvName, tc.wantEnvVal) {
				t.Fatalf("expected %s=%q, got %+v", tc.wantEnvName, tc.wantEnvVal, patched.Spec.Containers[0].Env)
			}
		})
	}
}

func TestSDKAgentInjectGoConfigOnlyAndTelemetry(t *testing.T) {
	templates := testSDKAgentTemplates(t)
	enableMetrics := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "go-svc-1",
			Namespace: "default",
			Annotations: map[string]string{
				SDKAgentRuntimeAnnotation: "go",
				CNIRedirectionAnnotation:  "enabled",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "example/go-svc:v1",
			}},
		},
	}

	patched := injectAndDecodePod(t, InjectionParameters{
		pod:             pod,
		requestUID:      types.UID("req-go-1"),
		deployMeta:      types.NamespacedName{Name: "go-svc", Namespace: "default"},
		templates:       templates,
		defaultTemplate: []string{InherentTripleTemplateName},
		telemetry: telemetryconfig.EffectiveTracing{
			Configured:        true,
			Providers:         []string{telemetryconfig.LocalTraceProvider},
			MetricsConfigured: true,
			EnableMetrics:     &enableMetrics,
			MetricProviders:   []string{telemetryconfig.PrometheusProvider},
			Logging: []telemetryconfig.LoggingRule{{
				Providers: []string{telemetryconfig.OTELLogProvider},
			}},
		},
	})

	if len(patched.Spec.InitContainers) != 0 {
		t.Fatalf("go runtime should not inject initContainer, got %d", len(patched.Spec.InitContainers))
	}
	if len(patched.Spec.Volumes) != 1 {
		t.Fatalf("go runtime should only keep dubbo-xds volume, got %d", len(patched.Spec.Volumes))
	}
	// Explicit user CNI redirection annotation must be preserved.
	if got := patched.Annotations[CNIRedirectionAnnotation]; got != "enabled" {
		t.Fatalf("explicit cni redirection overwritten: got %q, want enabled", got)
	}
	app := patched.Spec.Containers[0]
	for _, want := range []struct{ k, v string }{
		{"DUBBO_SDK_AGENT_RUNTIME", "go"},
		{"OTEL_METRICS_EXPORTER", "prometheus"},
		{"OTEL_LOGS_EXPORTER", "otlp"},
		{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "http://opentelemetry-collector.dubbo-system.svc:4317"},
	} {
		if !hasEnv(app.Env, want.k, want.v) {
			t.Fatalf("expected env %s=%q", want.k, want.v)
		}
	}
}

func TestSDKAgentInjectValidationAndOptOut(t *testing.T) {
	templates := testSDKAgentTemplates(t)

	invalidPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "bad-runtime",
			Namespace: "default",
			Annotations: map[string]string{
				SDKAgentRuntimeAnnotation: "cobol",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "example/app:v1"}},
		},
	}
	vc, err := NewValuesConfig("{}")
	if err != nil {
		t.Fatalf("NewValuesConfig() failed: %v", err)
	}
	if _, err := injectPod(InjectionParameters{
		pod:             invalidPod,
		requestUID:      types.UID("req-bad"),
		templates:       templates,
		valuesConfig:    vc,
		defaultTemplate: []string{InherentTripleTemplateName},
	}); err == nil || !strings.Contains(err.Error(), "unsupported runtime") {
		t.Fatalf("expected unsupported runtime error, got %v", err)
	}

	optOutPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "opt-out",
			Namespace: "default",
			Annotations: map[string]string{
				SDKAgentInjectAnnotation:  "false",
				SDKAgentRuntimeAnnotation: "java",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "example/app:v1"}},
		},
	}
	patched := injectAndDecodePod(t, InjectionParameters{
		pod:             optOutPod,
		requestUID:      types.UID("req-optout"),
		templates:       templates,
		defaultTemplate: []string{InherentTripleTemplateName},
	})
	if len(patched.Spec.InitContainers) != 0 {
		t.Fatalf("opt-out pod must not inject initContainer")
	}
}

func TestUnmarshalConfigWithAgent(t *testing.T) {
	cfg, err := UnmarshalConfig([]byte(`
agent:
  imagePullPolicy: Never
  image: repo/new:1
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agent.ImagePullPolicy != "Never" || cfg.Agent.Image != "repo/new:1" {
		t.Fatalf("unexpected agent config: %+v", cfg.Agent)
	}
}

func TestSDKAgentSharedImageRequiresBundledRuntime(t *testing.T) {
	cfg, err := UnmarshalConfig([]byte("agent:\n  image: registry.example.com/shared-agent:test\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := defaultSDKAgentImage(SDKAgentRuntimeJava, cfg.Agent); got != cfg.Agent.Image || got == "" {
		t.Fatalf("Java should use the shared image, got %q", got)
	}
	for _, runtime := range []string{SDKAgentRuntimePython, SDKAgentRuntimeNodeJS, SDKAgentRuntimeGo} {
		if got := defaultSDKAgentImage(runtime, cfg.Agent); got != "" {
			t.Fatalf("%s must not automatically use the Java-only shared image, got %q", runtime, got)
		}
	}
}
