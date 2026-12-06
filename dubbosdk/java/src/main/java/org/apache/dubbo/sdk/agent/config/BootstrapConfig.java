/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */
package org.apache.dubbo.sdk.agent.config;

import org.apache.dubbo.sdk.agent.util.MiniJson;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Loads the Proxyless Triple xDS bootstrap configuration and webhook-injected
 * environment variables (matching pkg/xdsbootstrap and pkg/kube/inject).
 */
public final class BootstrapConfig {

    public static final String DEFAULT_XDS_ADDRESS = "dubbod.dubbo-system.svc:26012";
    public static final String DEFAULT_BOOTSTRAP_PATH = "/etc/dubbo/proxy/triple-bootstrap.json";
    public static final String DEFAULT_CERT_DIR = "/etc/dubbo/proxy";

    private final String xdsServerUri;
    private final String nodeId;
    private final String trustDomain;
    private final String serviceName;
    private final String namespace;
    private final String certChainPath;
    private final String privateKeyPath;
    private final String rootCertPath;
    private final boolean tlsEnabled;
    private final String statusAddress;
    private final boolean tracingEnabled;
    private final boolean metricsEnabled;
    private final boolean loggingEnabled;
    private final String otlpEndpoint;
    private final String otlpLogsEndpoint;
    private final double samplingRatio;
    private final Map<String, String> resourceAttributes;

    private BootstrapConfig(Builder b) {
        this.xdsServerUri = b.xdsServerUri;
        this.nodeId = b.nodeId;
        this.trustDomain = b.trustDomain;
        this.serviceName = b.serviceName;
        this.namespace = b.namespace;
        this.certChainPath = b.certChainPath;
        this.privateKeyPath = b.privateKeyPath;
        this.rootCertPath = b.rootCertPath;
        this.tlsEnabled = b.tlsEnabled;
        this.statusAddress = b.statusAddress;
        this.tracingEnabled = b.tracingEnabled;
        this.metricsEnabled = b.metricsEnabled;
        this.loggingEnabled = b.loggingEnabled;
        this.otlpEndpoint = b.otlpEndpoint;
        this.otlpLogsEndpoint = b.otlpLogsEndpoint;
        this.samplingRatio = b.samplingRatio;
        this.resourceAttributes = Collections.unmodifiableMap(new LinkedHashMap<>(b.resourceAttributes));
    }

    public static BootstrapConfig load(Map<String, String> env, String agentArgs) throws IOException {
        Builder b = new Builder();
        Map<String, String> opts = parseAgentArgs(agentArgs);

        String bootstrapPath = firstNonBlank(
                opts.get("bootstrap"),
                env.get("DUBBO_SDK_AGENT_BOOTSTRAP"),
                env.get("TRIPLE_XDS_BOOTSTRAP"),
                DEFAULT_BOOTSTRAP_PATH);

        if (bootstrapPath != null && Files.isRegularFile(Path.of(bootstrapPath))) {
            String raw = Files.readString(Path.of(bootstrapPath), StandardCharsets.UTF_8);
            applyBootstrapJson(b, raw);
        }

        // Environment overrides (Webhook injected)
        String envXds = firstNonBlank(opts.get("xdsAddress"), env.get("XDS_ADDRESS"));
        if (envXds != null && b.xdsServerUri == null) {
            b.xdsServerUri = envXds;
        }
        if (b.xdsServerUri == null) {
            b.xdsServerUri = DEFAULT_XDS_ADDRESS;
        }

        b.trustDomain = firstNonBlank(env.get("TRUST_DOMAIN"), env.get("DUBBO_META_MESH_ID"), b.trustDomain, "cluster.local");
        b.namespace = firstNonBlank(env.get("POD_NAMESPACE"), b.namespace, "default");
        b.serviceName = firstNonBlank(env.get("OTEL_SERVICE_NAME"), b.serviceName, "dubbo-app." + b.namespace);
        if (b.nodeId == null || b.nodeId.isBlank()) {
            String ip = firstNonBlank(env.get("INSTANCE_IP"), "127.0.0.1");
            b.nodeId = "inherent~" + ip + "~" + b.serviceName + "~" + b.namespace + ".svc." + b.trustDomain;
        }

        b.certChainPath = firstNonBlank(env.get("DUBBO_CERT_CHAIN"), b.certChainPath, DEFAULT_CERT_DIR + "/cert-chain.pem");
        b.privateKeyPath = firstNonBlank(env.get("DUBBO_PRIVATE_KEY"), b.privateKeyPath, DEFAULT_CERT_DIR + "/key.pem");
        b.rootCertPath = firstNonBlank(env.get("DUBBO_CA_ROOT_CERT"), b.rootCertPath, DEFAULT_CERT_DIR + "/root-cert.pem");
        b.statusAddress = firstNonBlank(opts.get("statusAddress"), env.get("DUBBO_TRIPLE_STATUS_ADDRESS"), "");

        // Telemetry env vars
        String tracesExporter = env.get("OTEL_TRACES_EXPORTER");
        if ("none".equalsIgnoreCase(tracesExporter)) {
            b.tracingEnabled = false;
        } else if (tracesExporter != null && !tracesExporter.isBlank()) {
            b.tracingEnabled = true;
        }
        String otlpEndpoint = firstNonBlank(opts.get("otlpEndpoint"), env.get("OTEL_EXPORTER_OTLP_ENDPOINT"), b.otlpEndpoint);
        if (otlpEndpoint != null) {
            b.otlpEndpoint = otlpEndpoint;
            if (!"none".equalsIgnoreCase(tracesExporter)) {
                b.tracingEnabled = true;
            }
        }
        String logsEndpoint = firstNonBlank(env.get("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"), b.otlpLogsEndpoint);
        if (logsEndpoint != null) {
            b.otlpLogsEndpoint = logsEndpoint;
        }
        String metricsExporter = env.get("OTEL_METRICS_EXPORTER");
        if ("none".equalsIgnoreCase(metricsExporter)) {
            b.metricsEnabled = false;
        } else if (metricsExporter != null && !metricsExporter.isBlank()) {
            b.metricsEnabled = true;
        }
        String logsExporter = env.get("OTEL_LOGS_EXPORTER");
        if ("none".equalsIgnoreCase(logsExporter)) {
            b.loggingEnabled = false;
        } else if (logsExporter != null && !logsExporter.isBlank()) {
            b.loggingEnabled = true;
        }
        String samplerArg = env.get("OTEL_TRACES_SAMPLER_ARG");
        if (samplerArg != null && !samplerArg.isBlank()) {
            try {
                b.samplingRatio = clampRatio(Double.parseDouble(samplerArg.trim()));
            } catch (NumberFormatException ignored) {
                // Keep previous sampling ratio
            }
        }
        String rawAttrs = env.get("OTEL_RESOURCE_ATTRIBUTES");
        if (rawAttrs != null && !rawAttrs.isBlank()) {
            for (String pair : rawAttrs.split(",")) {
                int idx = pair.indexOf('=');
                if (idx > 0 && idx < pair.length() - 1) {
                    b.resourceAttributes.put(pair.substring(0, idx).trim(), pair.substring(idx + 1).trim());
                }
            }
        }
        return new BootstrapConfig(b);
    }

    @SuppressWarnings("unchecked")
    private static void applyBootstrapJson(Builder b, String raw) {
        Map<String, Object> root = MiniJson.parseObject(raw);
        if (root.get("xds_servers") instanceof List<?> servers && !servers.isEmpty()) {
            Object first = servers.get(0);
            if (first instanceof Map<?, ?> srv) {
                if (srv.get("server_uri") instanceof String uri && !uri.isBlank()) {
                    b.xdsServerUri = uri;
                }
                if (srv.get("channel_creds") instanceof List<?> creds && !creds.isEmpty()) {
                    Object credObj = creds.get(0);
                    if (credObj instanceof Map<?, ?> cred) {
                        String type = asString(cred.get("type"));
                        b.tlsEnabled = !"insecure".equalsIgnoreCase(type);
                        if (cred.get("config") instanceof Map<?, ?> cfg) {
                            applyCertConfig(b, (Map<String, Object>) cfg);
                        }
                    }
                }
            }
        }
        if (root.get("node") instanceof Map<?, ?> node) {
            b.nodeId = asString(node.get("id"));
        }
        if (root.get("certificate_providers") instanceof Map<?, ?> providers) {
            Object def = providers.get("default");
            if (def instanceof Map<?, ?> defMap && defMap.get("config") instanceof Map<?, ?> cfg) {
                applyCertConfig(b, (Map<String, Object>) cfg);
            }
        }
        if (root.get("telemetry") instanceof Map<?, ?> tel) {
            if (tel.get("tracing_enabled") instanceof Boolean v) {
                b.tracingEnabled = v;
            }
            if (tel.get("metrics_enabled") instanceof Boolean v) {
                b.metricsEnabled = v;
            }
            if (tel.get("logging_enabled") instanceof Boolean v) {
                b.loggingEnabled = v;
            }
            if (tel.get("otlp_endpoint") instanceof String s && !s.isBlank()) {
                b.otlpEndpoint = s;
            }
            if (tel.get("otlp_logs_endpoint") instanceof String s && !s.isBlank()) {
                b.otlpLogsEndpoint = s;
            }
            if (tel.get("sampling_ratio") instanceof Number n) {
                b.samplingRatio = clampRatio(n.doubleValue());
            }
            if (tel.get("resource_attributes") instanceof Map<?, ?> attrs) {
                for (Map.Entry<?, ?> e : attrs.entrySet()) {
                    b.resourceAttributes.put(String.valueOf(e.getKey()), String.valueOf(e.getValue()));
                }
            }
        }
    }

    private static void applyCertConfig(Builder b, Map<String, Object> cfg) {
        String cert = asString(cfg.get("certificate_file"));
        String key = asString(cfg.get("private_key_file"));
        String ca = asString(cfg.get("ca_certificate_file"));
        if (cert != null) {
            b.certChainPath = cert;
        }
        if (key != null) {
            b.privateKeyPath = key;
        }
        if (ca != null) {
            b.rootCertPath = ca;
        }
    }

    private static Map<String, String> parseAgentArgs(String args) {
        if (args == null || args.isBlank()) {
            return Collections.emptyMap();
        }
        Map<String, String> out = new LinkedHashMap<>();
        for (String token : args.split(",")) {
            int idx = token.indexOf('=');
            if (idx > 0) {
                out.put(token.substring(0, idx).trim(), token.substring(idx + 1).trim());
            }
        }
        return out;
    }

    private static double clampRatio(double ratio) {
        if (ratio < 0.0) {
            return 0.0;
        }
        if (ratio > 1.0) {
            return 1.0;
        }
        return ratio;
    }

    private static String asString(Object o) {
        return o instanceof String s && !s.isBlank() ? s : null;
    }

    private static String firstNonBlank(String... values) {
        for (String v : values) {
            if (v != null && !v.isBlank()) {
                return v.trim();
            }
        }
        return null;
    }

    public String getXdsServerUri() { return xdsServerUri; }
    public String getNodeId() { return nodeId; }
    public String getTrustDomain() { return trustDomain; }
    public String getServiceName() { return serviceName; }
    public String getNamespace() { return namespace; }
    public String getCertChainPath() { return certChainPath; }
    public String getPrivateKeyPath() { return privateKeyPath; }
    public String getRootCertPath() { return rootCertPath; }
    public boolean isTlsEnabled() { return tlsEnabled; }
    public String getStatusAddress() { return statusAddress; }
    public boolean isTracingEnabled() { return tracingEnabled; }
    public boolean isMetricsEnabled() { return metricsEnabled; }
    public boolean isLoggingEnabled() { return loggingEnabled; }
    public String getOtlpEndpoint() { return otlpEndpoint; }
    public String getOtlpLogsEndpoint() { return otlpLogsEndpoint; }
    public double getSamplingRatio() { return samplingRatio; }
    public Map<String, String> getResourceAttributes() { return resourceAttributes; }

    private static final class Builder {
        String xdsServerUri;
        String nodeId;
        String trustDomain;
        String serviceName;
        String namespace;
        String certChainPath;
        String privateKeyPath;
        String rootCertPath;
        boolean tlsEnabled = true;
        String statusAddress = "";
        boolean tracingEnabled = false;
        boolean metricsEnabled = true;
        boolean loggingEnabled = false;
        String otlpEndpoint;
        String otlpLogsEndpoint;
        double samplingRatio = 1.0;
        final Map<String, String> resourceAttributes = new LinkedHashMap<>();
    }
}
