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
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

const (
	labelInstance    = "app.kubernetes.io/instance"
	labelGatewayName = "gateway.networking.k8s.io/gateway-name"
)

func isGatewayYAMLBase(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return trimmed != "" && !strings.Contains(trimmed, "{{")
}

func renderGatewayYAMLBase(raw string, mi TemplateInput) ([]string, error) {
	if mi.Gateway == nil {
		return nil, fmt.Errorf("gateway input is nil")
	}
	docs := splitYAMLDocuments(raw)
	if len(docs) == 0 {
		return nil, fmt.Errorf("empty gateway YAML base")
	}

	replicas := mi.Replicas
	if replicas <= 0 {
		replicas = 1
	}
	bootstrapCMName := mi.DeploymentName + "-bootstrap"
	roleName := mi.DeploymentName + "-credentials"

	out := make([]string, 0, len(docs))
	for _, doc := range docs {
		var meta metav1.TypeMeta
		if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
			return nil, fmt.Errorf("decode gateway resource metadata: %w", err)
		}
		if meta.Kind == "" {
			continue
		}

		var renderedObj any
		switch meta.Kind {
		case "ConfigMap":
			var cm corev1.ConfigMap
			if err := yaml.UnmarshalStrict([]byte(doc), &cm); err != nil {
				return nil, fmt.Errorf("decode ConfigMap: %w", err)
			}
			applyCommonMeta(&cm.ObjectMeta, bootstrapCMName, mi.Namespace, mi.DeploymentName, mi.Name)
			if cm.Data == nil {
				cm.Data = map[string]string{}
			}
			cm.Data["bootstrap.json"] = mi.BootstrapConfig
			renderedObj = &cm

		case "ServiceAccount":
			var sa corev1.ServiceAccount
			if err := yaml.UnmarshalStrict([]byte(doc), &sa); err != nil {
				return nil, fmt.Errorf("decode ServiceAccount: %w", err)
			}
			applyCommonMeta(&sa.ObjectMeta, mi.ServiceAccount, mi.Namespace, mi.DeploymentName, mi.Name)
			renderedObj = &sa

		case "Role":
			var role rbacv1.Role
			if err := yaml.UnmarshalStrict([]byte(doc), &role); err != nil {
				return nil, fmt.Errorf("decode Role: %w", err)
			}
			applyCommonMeta(&role.ObjectMeta, roleName, mi.Namespace, mi.DeploymentName, mi.Name)
			renderedObj = &role

		case "RoleBinding":
			var rb rbacv1.RoleBinding
			if err := yaml.UnmarshalStrict([]byte(doc), &rb); err != nil {
				return nil, fmt.Errorf("decode RoleBinding: %w", err)
			}
			applyCommonMeta(&rb.ObjectMeta, roleName, mi.Namespace, mi.DeploymentName, mi.Name)
			rb.RoleRef.Name = roleName
			for i := range rb.Subjects {
				rb.Subjects[i].Name = mi.ServiceAccount
				rb.Subjects[i].Namespace = mi.Namespace
			}
			renderedObj = &rb

		case "Deployment":
			var dep appsv1.Deployment
			if err := yaml.UnmarshalStrict([]byte(doc), &dep); err != nil {
				return nil, fmt.Errorf("decode Deployment: %w", err)
			}
			applyCommonMeta(&dep.ObjectMeta, mi.DeploymentName, mi.Namespace, mi.DeploymentName, mi.Name)
			dep.Spec.Replicas = &replicas
			if dep.Spec.Selector != nil && dep.Spec.Selector.MatchLabels != nil {
				dep.Spec.Selector.MatchLabels[labelInstance] = mi.DeploymentName
			}

			podMeta := &dep.Spec.Template.ObjectMeta
			if podMeta.Labels == nil {
				podMeta.Labels = map[string]string{}
			}
			podMeta.Labels[labelInstance] = mi.DeploymentName
			podMeta.Labels[labelGatewayName] = mi.Name
			if mi.ControllerLabel != "" {
				podMeta.Labels["gateway.dubbo.apache.org/managed"] = mi.ControllerLabel
			}
			if podMeta.Annotations == nil {
				podMeta.Annotations = map[string]string{}
			}
			if mi.Revision != "" {
				podMeta.Annotations["dubbo.apache.org/rev"] = mi.Revision
			} else {
				delete(podMeta.Annotations, "dubbo.apache.org/rev")
			}
			podMeta.Annotations["gateway.dubbo.apache.org/bootstrap-hash"] = mi.BootstrapConfigHash

			podSpec := &dep.Spec.Template.Spec
			podSpec.ServiceAccountName = mi.ServiceAccount
			if podSpec.Affinity != nil && podSpec.Affinity.PodAntiAffinity != nil {
				for i := range podSpec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution {
					sel := podSpec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[i].PodAffinityTerm.LabelSelector
					if sel != nil && sel.MatchLabels != nil {
						sel.MatchLabels[labelInstance] = mi.DeploymentName
					}
				}
			}
			for i := range podSpec.TopologySpreadConstraints {
				sel := podSpec.TopologySpreadConstraints[i].LabelSelector
				if sel != nil && sel.MatchLabels != nil {
					sel.MatchLabels[labelInstance] = mi.DeploymentName
				}
			}
			if replicas < 2 {
				podSpec.TopologySpreadConstraints = nil
			}
			for i := range podSpec.Volumes {
				if podSpec.Volumes[i].Name == "bootstrap" && podSpec.Volumes[i].ConfigMap != nil {
					podSpec.Volumes[i].ConfigMap.Name = bootstrapCMName
				}
			}
			if len(podSpec.Containers) > 0 {
				c := &podSpec.Containers[0]
				c.Image = mi.GatewayImage
				c.Env = renderGatewayEnv(c.Env, mi)
			}
			renderedObj = &dep

		case "Service":
			var svc corev1.Service
			if err := yaml.UnmarshalStrict([]byte(doc), &svc); err != nil {
				return nil, fmt.Errorf("decode Service: %w", err)
			}
			applyCommonMeta(&svc.ObjectMeta, mi.DeploymentName, mi.Namespace, mi.DeploymentName, mi.Name)
			svc.Spec.Type = mi.ServiceType
			if svc.Spec.Selector != nil {
				svc.Spec.Selector[labelInstance] = mi.DeploymentName
			}
			ports := make([]corev1.ServicePort, len(mi.Ports))
			copy(ports, mi.Ports)
			for i := range ports {
				if ports[i].Protocol == "" {
					ports[i].Protocol = corev1.ProtocolTCP
				}
			}
			svc.Spec.Ports = ports
			renderedObj = &svc

		case "PodDisruptionBudget":
			if replicas < 2 {
				continue
			}
			var pdb policyv1.PodDisruptionBudget
			if err := yaml.UnmarshalStrict([]byte(doc), &pdb); err != nil {
				return nil, fmt.Errorf("decode PodDisruptionBudget: %w", err)
			}
			applyCommonMeta(&pdb.ObjectMeta, mi.DeploymentName, mi.Namespace, mi.DeploymentName, mi.Name)
			if pdb.Spec.Selector != nil && pdb.Spec.Selector.MatchLabels != nil {
				pdb.Spec.Selector.MatchLabels[labelInstance] = mi.DeploymentName
			}
			renderedObj = &pdb

		default:
			out = append(out, doc)
			continue
		}

		encoded, err := yaml.Marshal(renderedObj)
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", meta.Kind, err)
		}
		out = append(out, string(encoded))
	}
	return out, nil
}

func applyCommonMeta(meta *metav1.ObjectMeta, name, namespace, instance, gatewayName string) {
	meta.Name = name
	meta.Namespace = namespace
	if meta.Labels == nil {
		meta.Labels = map[string]string{}
	}
	meta.Labels[labelInstance] = instance
	meta.Labels[labelGatewayName] = gatewayName
}

func renderGatewayEnv(base []corev1.EnvVar, mi TemplateInput) []corev1.EnvVar {
	overrides := map[string]string{
		"GATEWAY_NAME":                     mi.Name,
		"GATEWAY_OTEL_SERVICE_NAME":        mi.OtelServiceName,
		"GATEWAY_OTEL_SAMPLING_PERCENTAGE": mi.OtelSampling,
		"GATEWAY_OTEL_TAGS":                mi.OtelTags,
		"GATEWAY_OTEL_ENDPOINT":            mi.OtelEndpoint,
		"GATEWAY_OTEL_LOGS_ENDPOINT":       mi.OtelLogsEndpoint,
		"GATEWAY_ACCESS_LOG":               mi.AccessLog,
		"GATEWAY_ACCESS_LOG_FORMAT":        mi.AccessLogFormat,
		"GATEWAY_ACCESS_LOG_MODE":          mi.AccessLogMode,
		"GATEWAY_ACCESS_LOG_FILTER":        mi.AccessLogFilter,
		"GATEWAY_ACCESS_LOG_TAGS":          mi.AccessLogTags,
	}
	out := make([]corev1.EnvVar, 0, len(base))
	for _, env := range base {
		if val, managed := overrides[env.Name]; managed {
			if strings.TrimSpace(val) == "" {
				continue
			}
			env.Value = val
		}
		out = append(out, env)
	}
	return out
}

func splitYAMLDocuments(raw string) []string {
	var docs []string
	var cur strings.Builder
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "---" {
			if s := strings.TrimSpace(cur.String()); s != "" {
				docs = append(docs, s)
			}
			cur.Reset()
			continue
		}
		cur.WriteString(line)
		cur.WriteByte('\n')
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		docs = append(docs, s)
	}
	return docs
}
