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
package org.apache.dubbo.sdk.agent.xds;

import org.apache.dubbo.sdk.agent.config.BootstrapConfig;
import org.apache.dubbo.sdk.agent.security.CertificateManager;
import org.apache.dubbo.sdk.agent.util.MiniJson;

import java.io.Closeable;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.time.Duration;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicReference;

/**
 * Proxyless Triple xDS client communicating with dubbod over HTTP/2 (with mTLS
 * when CertificateManager is configured) and maintaining the active routing
 * and endpoint snapshot.
 */
public final class TripleXdsClient implements Closeable {

    private final BootstrapConfig config;
    private final HttpClient httpClient;
    private final AtomicReference<XdsSnapshot> snapshot = new AtomicReference<>(XdsSnapshot.empty());
    private final AtomicBoolean connected = new AtomicBoolean(false);
    private final ScheduledExecutorService scheduler;

    public TripleXdsClient(BootstrapConfig config, CertificateManager certManager) {
        this.config = config;
        HttpClient.Builder builder = HttpClient.newBuilder()
                .version(HttpClient.Version.HTTP_2)
                .connectTimeout(Duration.ofSeconds(5));
        if (config.isTlsEnabled() && certManager != null) {
            builder.sslContext(certManager.getSslContext());
        }
        this.httpClient = builder.build();
        this.scheduler = Executors.newSingleThreadScheduledExecutor(r -> {
            Thread t = new Thread(r, "dubbo-sdk-agent-xds");
            t.setDaemon(true);
            return t;
        });
    }

    public void start(long pollIntervalSeconds) {
        if (pollIntervalSeconds <= 0) {
            return;
        }
        scheduler.scheduleWithFixedDelay(this::syncOnceSafe, 0, pollIntervalSeconds, TimeUnit.SECONDS);
    }

    public boolean syncOnce() {
        try {
            URI endpoint = buildDiscoveryUri(config.getXdsServerUri(), config.isTlsEnabled());
            Map<String, Object> reqBody = new LinkedHashMap<>();
            reqBody.put("node_id", config.getNodeId());
            reqBody.put("generator", "triple");
            reqBody.put("version_info", snapshot.get().getVersion());

            HttpRequest request = HttpRequest.newBuilder(endpoint)
                    .timeout(Duration.ofSeconds(5))
                    .header("content-type", "application/json")
                    .header("x-dubbo-node-id", config.getNodeId())
                    .POST(HttpRequest.BodyPublishers.ofString(MiniJson.stringify(reqBody)))
                    .build();

            HttpResponse<String> response = httpClient.send(request, HttpResponse.BodyHandlers.ofString());
            if (response.statusCode() >= 200 && response.statusCode() < 300) {
                connected.set(true);
                String body = response.body();
                if (body != null && !body.isBlank()) {
                    applyDiscoveryResponseJson(body);
                }
                return true;
            }
            connected.set(false);
            return false;
        } catch (Exception e) {
            connected.set(false);
            return false;
        }
    }

    private void syncOnceSafe() {
        syncOnce();
    }

    @SuppressWarnings("unchecked")
    public void applyDiscoveryResponseJson(String json) {
        Map<String, Object> root = MiniJson.parseObject(json);
        String version = root.get("version_info") instanceof String v ? v : snapshot.get().getVersion();

        Map<String, List<XdsSnapshot.RouteRule>> routes = new LinkedHashMap<>();
        if (root.get("routes") instanceof Map<?, ?> routeMap) {
            for (Map.Entry<?, ?> entry : routeMap.entrySet()) {
                String domain = String.valueOf(entry.getKey());
                List<XdsSnapshot.RouteRule> list = new ArrayList<>();
                if (entry.getValue() instanceof List<?> rawList) {
                    for (Object item : rawList) {
                        if (item instanceof Map<?, ?> r) {
                            String prefix = r.get("path_prefix") instanceof String p ? p : "/";
                            String cluster = r.get("cluster") instanceof String c ? c : "";
                            int weight = r.get("weight") instanceof Number n ? n.intValue() : 100;
                            if (!cluster.isBlank()) {
                                list.add(new XdsSnapshot.RouteRule(prefix, cluster, weight));
                            }
                        }
                    }
                }
                routes.put(domain, list);
            }
        }

        Map<String, List<XdsSnapshot.Endpoint>> endpoints = new LinkedHashMap<>();
        if (root.get("endpoints") instanceof Map<?, ?> epMap) {
            for (Map.Entry<?, ?> entry : epMap.entrySet()) {
                String cluster = String.valueOf(entry.getKey());
                List<XdsSnapshot.Endpoint> list = new ArrayList<>();
                if (entry.getValue() instanceof List<?> rawList) {
                    for (Object item : rawList) {
                        if (item instanceof Map<?, ?> ep) {
                            String host = ep.get("host") instanceof String h ? h : "";
                            int port = ep.get("port") instanceof Number n ? n.intValue() : 0;
                            int weight = ep.get("weight") instanceof Number n ? n.intValue() : 1;
                            boolean healthy = !(ep.get("healthy") instanceof Boolean b) || b;
                            if (!host.isBlank() && port > 0) {
                                list.add(new XdsSnapshot.Endpoint(host, port, weight, healthy));
                            }
                        }
                    }
                }
                endpoints.put(cluster, list);
            }
        }

        snapshot.set(new XdsSnapshot(version, routes, endpoints));
    }

    public void updateSnapshot(XdsSnapshot next) {
        if (next != null) {
            snapshot.set(next);
        }
    }

    public Optional<XdsSnapshot.Endpoint> resolveTarget(String serviceDomain, String path) {
        XdsSnapshot cur = snapshot.get();
        return cur.resolveCluster(serviceDomain, path).flatMap(cur::selectEndpoint);
    }

    public XdsSnapshot getSnapshot() {
        return snapshot.get();
    }

    public boolean isConnected() {
        return connected.get();
    }

    static URI buildDiscoveryUri(String rawServerUri, boolean tlsEnabled) {
        String uri = rawServerUri.trim();
        if (uri.startsWith("http://") || uri.startsWith("https://")) {
            return uri.endsWith("/v3/discovery:triple") ? URI.create(uri) : URI.create(uri + "/v3/discovery:triple");
        }
        String scheme = tlsEnabled ? "https://" : "http://";
        return URI.create(scheme + uri + "/v3/discovery:triple");
    }

    @Override
    public void close() {
        scheduler.shutdownNow();
    }
}
