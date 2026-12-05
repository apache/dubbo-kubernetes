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
	"fmt"
	"path"
	"strings"

	"github.com/apache/dubbo-kubernetes/pkg/config/constants"
	corev1 "k8s.io/api/core/v1"
)

const (
	SDKAgentInjectAnnotation    = "sdk-agent.dubbo.apache.org/inject"
	SDKAgentRuntimeAnnotation   = "sdk-agent.dubbo.apache.org/runtime"
	SDKAgentImageAnnotation     = "sdk-agent.dubbo.apache.org/image"
	SDKAgentContainerAnnotation = "sdk-agent.dubbo.apache.org/container"
	SDKAgentOptsAnnotation      = "sdk-agent.dubbo.apache.org/opts"
	SDKAgentStatusAnnotation    = "sdk-agent.dubbo.apache.org/status"

	SDKAgentRuntimeJava   = "java"
	SDKAgentRuntimePython = "python"
	SDKAgentRuntimeNodeJS = "nodejs"
	SDKAgentRuntimeGo     = "go"

	SDKAgentVolumeName        = "dubbo-sdk-agent"
	SDKAgentMountPath         = "/var/run/dubbo/sdk-agent"
	SDKAgentInitContainerName = "dubbo-sdk-agent-init"

	SDKAgentJavaJarName     = "dubbo-sdk-agent.jar"
	SDKAgentJavaJarPath     = SDKAgentMountPath + "/" + SDKAgentJavaJarName
	SDKAgentNodePreloadPath = SDKAgentMountPath + "/preload.js"
	SDKAgentPythonSitePath  = SDKAgentMountPath + "/python"

	DefaultSDKAgentJavaImage   = "dubml/dubbo-sdk-agent-java:latest"
	DefaultSDKAgentPythonImage = "dubml/dubbo-sdk-agent-python:latest"
	DefaultSDKAgentNodeJSImage = "dubml/dubbo-sdk-agent-nodejs:latest"

	CNIRedirectionAnnotation = "cni.dubbo.apache.org/redirection"
)

type SDKAgentConfig struct {
	Images              map[string]string `json:"images,omitempty"`
	ImagePullPolicy     string            `json:"imagePullPolicy,omitempty"`
	DefaultOTLPEndpoint string            `json:"defaultOtlpEndpoint,omitempty"`
}

type SDKAgentInjectionStatus struct {
	Runtime       string `json:"runtime"`
	Image         string `json:"image,omitempty"`
	InitContainer string `json:"initContainer,omitempty"`
	Container     string `json:"container"`
	Mode          string `json:"mode"`
}

func init() {
	AnnotationValidation[SDKAgentInjectAnnotation] = validateSDKAgentBool
	AnnotationValidation[SDKAgentRuntimeAnnotation] = validateSDKAgentRuntime
}

func validateSDKAgentBool(value string) error {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "true", "false":
		return nil
	default:
		return fmt.Errorf("expected \"true\" or \"false\"")
	}
}

func validateSDKAgentRuntime(value string) error {
	switch normalizeSDKAgentRuntime(value) {
	case "", SDKAgentRuntimeJava, SDKAgentRuntimePython, SDKAgentRuntimeNodeJS, SDKAgentRuntimeGo:
		return nil
	default:
		return fmt.Errorf("unsupported runtime %q (supported: java, python, nodejs, go)", value)
	}
}

func normalizeSDKAgentRuntime(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "java", "jvm":
		return SDKAgentRuntimeJava
	case "python", "py":
		return SDKAgentRuntimePython
	case "nodejs", "node", "js":
		return SDKAgentRuntimeNodeJS
	case "go", "golang":
		return SDKAgentRuntimeGo
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

func sdkAgentRequested(annotations map[string]string) (bool, string) {
	if len(annotations) == 0 {
		return false, ""
	}
	injectVal := strings.ToLower(strings.TrimSpace(annotations[SDKAgentInjectAnnotation]))
	if injectVal == "false" {
		return false, ""
	}
	runtime := normalizeSDKAgentRuntime(annotations[SDKAgentRuntimeAnnotation])
	if injectVal == "true" {
		if runtime == "" {
			runtime = SDKAgentRuntimeJava
		}
		return true, runtime
	}
	if runtime != "" {
		return true, runtime
	}
	return false, ""
}

func defaultSDKAgentImage(runtime string, cfg SDKAgentConfig) string {
	if cfg.Images != nil {
		if img := strings.TrimSpace(cfg.Images[runtime]); img != "" {
			return img
		}
	}
	switch runtime {
	case SDKAgentRuntimeJava:
		return DefaultSDKAgentJavaImage
	case SDKAgentRuntimePython:
		return DefaultSDKAgentPythonImage
	case SDKAgentRuntimeNodeJS:
		return DefaultSDKAgentNodeJSImage
	default:
		return ""
	}
}

func resolveSDKAgentTargetContainer(pod *corev1.Pod, annotations map[string]string) (*corev1.Container, error) {
	if len(pod.Spec.Containers) == 0 {
		return nil, fmt.Errorf("pod has no application containers for sdk-agent injection")
	}
	targetName := strings.TrimSpace(annotations[SDKAgentContainerAnnotation])
	if targetName == "" {
		return &pod.Spec.Containers[0], nil
	}
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == targetName {
			return &pod.Spec.Containers[i], nil
		}
	}
	return nil, fmt.Errorf("sdk-agent target container %q not found in pod", targetName)
}

func applySDKAgentInjection(pod *corev1.Pod, req InjectionParameters) error {
	enabled, runtime := sdkAgentRequested(pod.Annotations)
	if !enabled {
		return nil
	}
	if err := validateSDKAgentRuntime(runtime); err != nil {
		return err
	}
	target, err := resolveSDKAgentTargetContainer(pod, pod.Annotations)
	if err != nil {
		return err
	}

	commonEnvs := []corev1.EnvVar{
		{Name: "DUBBO_SDK_AGENT_ENABLED", Value: "true"},
		{Name: "DUBBO_SDK_AGENT_RUNTIME", Value: runtime},
		{Name: "DUBBO_SDK_AGENT_BOOTSTRAP", Value: InherentTripleBootstrapPath},
		{Name: "DUBBO_CA_ROOT_CERT", Value: path.Join(InherentXDSMountPath, constants.CACertNamespaceConfigMapDataName)},
		{Name: "DUBBO_CERT_CHAIN", Value: path.Join(InherentXDSMountPath, constants.CertChainFilename)},
		{Name: "DUBBO_PRIVATE_KEY", Value: path.Join(InherentXDSMountPath, constants.KeyFilename)},
	}
	for _, env := range commonEnvs {
		target.Env = ensureEnvVar(target.Env, env)
	}

	status := SDKAgentInjectionStatus{
		Runtime:   runtime,
		Container: target.Name,
		Mode:      "config-only",
	}

	if runtime != SDKAgentRuntimeGo {
		image := strings.TrimSpace(pod.Annotations[SDKAgentImageAnnotation])
		if image == "" {
			image = defaultSDKAgentImage(runtime, req.sdkAgent)
		}
		if image == "" {
			return fmt.Errorf("no dubbo-sdk-agent image configured for runtime %q", runtime)
		}

		ensureEmptyDirVolume(pod, SDKAgentVolumeName)
		ensureSDKAgentInitContainer(pod, runtime, image, req.sdkAgent.ImagePullPolicy)
		ensureVolumeMount(target, corev1.VolumeMount{
			Name:      SDKAgentVolumeName,
			MountPath: SDKAgentMountPath,
			ReadOnly:  true,
		})

		extraOpts := strings.TrimSpace(pod.Annotations[SDKAgentOptsAnnotation])
		injectRuntimeStartupEnv(target, runtime, extraOpts)

		status.Image = image
		status.InitContainer = SDKAgentInitContainerName
		status.Mode = "init-agent"
	}

	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	// Pure proxyless sdk-agent workloads bypass node-level CNI redirection unless
	// explicitly requested on the original Pod.
	userSetCNI := false
	if req.pod != nil && req.pod.Annotations != nil {
		_, userSetCNI = req.pod.Annotations[CNIRedirectionAnnotation]
	}
	if !userSetCNI {
		pod.Annotations[CNIRedirectionAnnotation] = "disabled"
	}

	if statusJSON, err := json.Marshal(status); err == nil {
		pod.Annotations[SDKAgentStatusAnnotation] = string(statusJSON)
	}
	return nil
}

func ensureEmptyDirVolume(pod *corev1.Pod, name string) {
	for _, vol := range pod.Spec.Volumes {
		if vol.Name == name {
			return
		}
	}
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	})
}

func ensureVolumeMount(container *corev1.Container, mount corev1.VolumeMount) {
	for _, existing := range container.VolumeMounts {
		if existing.Name == mount.Name {
			return
		}
	}
	container.VolumeMounts = append(container.VolumeMounts, mount)
}

func ensureSDKAgentInitContainer(pod *corev1.Pod, runtime, image, pullPolicy string) {
	for _, existing := range pod.Spec.InitContainers {
		if existing.Name == SDKAgentInitContainerName {
			return
		}
	}
	cmd := sdkAgentCopyCommand(runtime)
	initC := corev1.Container{
		Name:    SDKAgentInitContainerName,
		Image:   image,
		Command: cmd,
		VolumeMounts: []corev1.VolumeMount{{
			Name:      SDKAgentVolumeName,
			MountPath: SDKAgentMountPath,
		}},
	}
	if pullPolicy != "" {
		initC.ImagePullPolicy = corev1.PullPolicy(pullPolicy)
	}
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, initC)
}

func sdkAgentCopyCommand(runtime string) []string {
	switch runtime {
	case SDKAgentRuntimeJava:
		return []string{"cp", "/agent/" + SDKAgentJavaJarName, SDKAgentJavaJarPath}
	case SDKAgentRuntimeNodeJS:
		return []string{"cp", "-r", "/agent/.", SDKAgentMountPath}
	case SDKAgentRuntimePython:
		return []string{"cp", "-r", "/agent/.", SDKAgentPythonSitePath}
	default:
		return []string{"cp", "-r", "/agent/.", SDKAgentMountPath}
	}
}

func injectRuntimeStartupEnv(container *corev1.Container, runtime, extraOpts string) {
	switch runtime {
	case SDKAgentRuntimeJava:
		flag := "-javaagent:" + SDKAgentJavaJarPath
		if extraOpts != "" {
			flag = flag + "=" + extraOpts
		}
		prependOrAppendEnvFlag(container, "JAVA_TOOL_OPTIONS", flag, " ")
	case SDKAgentRuntimeNodeJS:
		flag := "--require " + SDKAgentNodePreloadPath
		if extraOpts != "" {
			flag = flag + " " + extraOpts
		}
		prependOrAppendEnvFlag(container, "NODE_OPTIONS", flag, " ")
	case SDKAgentRuntimePython:
		prependOrAppendEnvFlag(container, "PYTHONPATH", SDKAgentPythonSitePath, ":")
		if extraOpts != "" {
			container.Env = ensureEnvVar(container.Env, corev1.EnvVar{
				Name:  "DUBBO_SDK_AGENT_OPTS",
				Value: extraOpts,
			})
		}
	}
}

func prependOrAppendEnvFlag(container *corev1.Container, name, addition, sep string) {
	for i := range container.Env {
		if container.Env[i].Name == name {
			if strings.Contains(container.Env[i].Value, addition) {
				return
			}
			if strings.TrimSpace(container.Env[i].Value) == "" {
				container.Env[i].Value = addition
			} else {
				container.Env[i].Value = addition + sep + container.Env[i].Value
			}
			return
		}
	}
	container.Env = append(container.Env, corev1.EnvVar{
		Name:  name,
		Value: addition,
	})
}
