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
package org.apache.dubbo.sdk.agent.telemetry;

import com.sun.net.httpserver.HttpServer;
import org.apache.dubbo.sdk.agent.config.BootstrapConfig;
import org.apache.dubbo.sdk.agent.util.MiniJson;

import java.io.Closeable;
import java.io.IOException;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Queue;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.ConcurrentLinkedQueue;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.LongAdder;

/**
 * Collects in-process Triple RPC metrics, traces, and access logs, exports
 * traces via OTLP/HTTP JSON, and optionally exposes a Prometheus /metrics
 * status endpoint matching DUBBO_TRIPLE_STATUS_ADDRESS.
 */
public final class OtelTelemetryReporter implements Closeable {

    private static final int MAX_BUFFERED_SPANS = 2048;

    public record RecordedSpan(
            SpanContext context,
            String name,
            long startTimeUnixNano,
            long endTimeUnixNano,
            boolean error,
            Map<String, String> attributes) {
    }

    private final BootstrapConfig config;
    private final HttpClient httpClient;
    private final Queue<RecordedSpan> pendingSpans = new ConcurrentLinkedQueue<>();
    private final AtomicLong bufferedSpanCount = new AtomicLong();
    private final ConcurrentHashMap<String, LongAdder> requestCounts = new ConcurrentHashMap<>();
    private final ConcurrentHashMap<String, LongAdder> errorCounts = new ConcurrentHashMap<>();
    private final ConcurrentHashMap<String, LongAdder> latencyMicrosSum = new ConcurrentHashMap<>();
    private final AtomicLong exportedSpans = new AtomicLong();
    private final ScheduledExecutorService flusher;
    private HttpServer statusServer;

    public OtelTelemetryReporter(BootstrapConfig config) {
        this.config = config;
        this.httpClient = HttpClient.newBuilder()
                .connectTimeout(Duration.ofSeconds(3))
                .build();
        this.flusher = Executors.newSingleThreadScheduledExecutor(r -> {
            Thread t = new Thread(r, "dubbo-sdk-agent-otel-flush");
            t.setDaemon(true);
            return t;
        });
    }

    public void start(long flushIntervalSeconds) {
        if (config.isTracingEnabled() && config.getOtlpEndpoint() != null && flushIntervalSeconds > 0) {
            flusher.scheduleWithFixedDelay(this::flushSpans, flushIntervalSeconds, flushIntervalSeconds, TimeUnit.SECONDS);
        }
        String statusAddr = config.getStatusAddress();
        if (config.isMetricsEnabled() && statusAddr != null && !statusAddr.isBlank()) {
            startStatusServer(statusAddr);
        }
    }

    public SpanContext startSpan(String incomingTraceParent) {
        return SpanContext.parseTraceParent(incomingTraceParent)
                .map(SpanContext::childOf)
                .orElseGet(() -> SpanContext.newRoot(config.getSamplingRatio()));
    }

    public void recordRpc(
            SpanContext ctx,
            String service,
            String method,
            long startTimeUnixNano,
            long endTimeUnixNano,
            boolean error,
            Map<String, String> extraAttrs) {
        String key = service + "/" + method;
        if (config.isMetricsEnabled()) {
            requestCounts.computeIfAbsent(key, k -> new LongAdder()).increment();
            if (error) {
                errorCounts.computeIfAbsent(key, k -> new LongAdder()).increment();
            }
            long durationMicros = Math.max(0L, (endTimeUnixNano - startTimeUnixNano) / 1_000L);
            latencyMicrosSum.computeIfAbsent(key, k -> new LongAdder()).add(durationMicros);
        }

        if (config.isTracingEnabled() && ctx != null && ctx.sampled()) {
            if (bufferedSpanCount.incrementAndGet() <= MAX_BUFFERED_SPANS) {
                Map<String, String> attrs = new LinkedHashMap<>();
                attrs.put("rpc.system", "triple");
                attrs.put("rpc.service", service);
                attrs.put("rpc.method", method);
                if (extraAttrs != null) {
                    attrs.putAll(extraAttrs);
                }
                pendingSpans.add(new RecordedSpan(ctx, service + "/" + method, startTimeUnixNano, endTimeUnixNano, error, attrs));
            } else {
                bufferedSpanCount.decrementAndGet();
            }
        }
    }

    public int flushSpans() {
        if (!config.isTracingEnabled() || config.getOtlpEndpoint() == null || config.getOtlpEndpoint().isBlank()) {
            return 0;
        }
        List<RecordedSpan> batch = new ArrayList<>();
        RecordedSpan span;
        while (batch.size() < 256 && (span = pendingSpans.poll()) != null) {
            bufferedSpanCount.decrementAndGet();
            batch.add(span);
        }
        if (batch.isEmpty()) {
            return 0;
        }

        String payload = buildOtlpTracePayload(batch);
        try {
            URI uri = buildOtlpTracesUri(config.getOtlpEndpoint());
            HttpRequest request = HttpRequest.newBuilder(uri)
                    .timeout(Duration.ofSeconds(3))
                    .header("content-type", "application/json")
                    .POST(HttpRequest.BodyPublishers.ofString(payload, StandardCharsets.UTF_8))
                    .build();
            HttpResponse<Void> resp = httpClient.send(request, HttpResponse.BodyHandlers.discarding());
            if (resp.statusCode() >= 200 && resp.statusCode() < 300) {
                exportedSpans.addAndGet(batch.size());
                return batch.size();
            }
        } catch (Exception ignored) {
            // Drop batch on transient exporter failure to protect application JVM memory.
        }
        return 0;
    }

    public String renderPrometheusMetrics() {
        StringBuilder sb = new StringBuilder();
        sb.append("# HELP dubbo_sdk_agent_rpc_requests_total Total Triple RPC calls observed by dubbo-sdk-agent\n");
        sb.append("# TYPE dubbo_sdk_agent_rpc_requests_total counter\n");
        requestCounts.forEach((k, v) -> sb.append("dubbo_sdk_agent_rpc_requests_total{method=\"")
                .append(escapeLabel(k)).append("\"} ").append(v.sum()).append('\n'));

        sb.append("# HELP dubbo_sdk_agent_rpc_errors_total Total failed Triple RPC calls observed by dubbo-sdk-agent\n");
        sb.append("# TYPE dubbo_sdk_agent_rpc_errors_total counter\n");
        errorCounts.forEach((k, v) -> sb.append("dubbo_sdk_agent_rpc_errors_total{method=\"")
                .append(escapeLabel(k)).append("\"} ").append(v.sum()).append('\n'));

        sb.append("# HELP dubbo_sdk_agent_rpc_latency_microseconds_sum Cumulative Triple RPC latency in microseconds\n");
        sb.append("# TYPE dubbo_sdk_agent_rpc_latency_microseconds_sum counter\n");
        latencyMicrosSum.forEach((k, v) -> sb.append("dubbo_sdk_agent_rpc_latency_microseconds_sum{method=\"")
                .append(escapeLabel(k)).append("\"} ").append(v.sum()).append('\n'));

        sb.append("# HELP dubbo_sdk_agent_exported_spans_total Total spans exported via OTLP\n");
        sb.append("# TYPE dubbo_sdk_agent_exported_spans_total counter\n");
        sb.append("dubbo_sdk_agent_exported_spans_total ").append(exportedSpans.get()).append('\n');
        return sb.toString();
    }

    public long getExportedSpanCount() {
        return exportedSpans.get();
    }

    private void startStatusServer(String addr) {
        try {
            int idx = addr.lastIndexOf(':');
            String host = idx > 0 ? addr.substring(0, idx) : "0.0.0.0";
            int port = idx >= 0 ? Integer.parseInt(addr.substring(idx + 1)) : 9090;
            HttpServer server = HttpServer.create(new InetSocketAddress(host, port), 0);
            server.createContext("/metrics", exchange -> {
                byte[] body = renderPrometheusMetrics().getBytes(StandardCharsets.UTF_8);
                exchange.getResponseHeaders().set("Content-Type", "text/plain; version=0.0.4; charset=utf-8");
                exchange.sendResponseHeaders(200, body.length);
                try (OutputStream os = exchange.getResponseBody()) {
                    os.write(body);
                }
            });
            server.setExecutor(Executors.newSingleThreadExecutor(r -> {
                Thread t = new Thread(r, "dubbo-sdk-agent-status");
                t.setDaemon(true);
                return t;
            }));
            server.start();
            this.statusServer = server;
        } catch (IOException | IllegalArgumentException ignored) {
            // Fail open if metrics port is unavailable in the application container.
        }
    }

    String buildOtlpTracePayload(List<RecordedSpan> spans) {
        List<Map<String, Object>> resourceAttrs = new ArrayList<>();
        resourceAttrs.add(otlpAttr("service.name", config.getServiceName()));
        resourceAttrs.add(otlpAttr("service.namespace", config.getNamespace()));
        resourceAttrs.add(otlpAttr("dubbo.sdk.agent.runtime", "java"));
        config.getResourceAttributes().forEach((k, v) -> resourceAttrs.add(otlpAttr(k, v)));

        List<Map<String, Object>> otlpSpans = new ArrayList<>();
        for (RecordedSpan s : spans) {
            Map<String, Object> sp = new LinkedHashMap<>();
            sp.put("traceId", s.context().traceId());
            sp.put("spanId", s.context().spanId());
            if (!s.context().parentSpanId().isEmpty()) {
                sp.put("parentSpanId", s.context().parentSpanId());
            }
            sp.put("name", s.name());
            sp.put("kind", 2);
            sp.put("startTimeUnixNano", Long.toString(s.startTimeUnixNano()));
            sp.put("endTimeUnixNano", Long.toString(s.endTimeUnixNano()));
            List<Map<String, Object>> spanAttrs = new ArrayList<>();
            s.attributes().forEach((k, v) -> spanAttrs.add(otlpAttr(k, v)));
            sp.put("attributes", spanAttrs);
            Map<String, Object> status = new LinkedHashMap<>();
            status.put("code", s.error() ? 2 : 1);
            sp.put("status", status);
            otlpSpans.add(sp);
        }

        Map<String, Object> scope = Map.of("name", "org.apache.dubbo.sdk.agent");
        Map<String, Object> scopeSpan = Map.of("scope", scope, "spans", otlpSpans);
        Map<String, Object> resource = Map.of("attributes", resourceAttrs);
        Map<String, Object> resourceSpan = Map.of("resource", resource, "scopeSpans", List.of(scopeSpan));
        return MiniJson.stringify(Map.of("resourceSpans", List.of(resourceSpan)));
    }

    private static Map<String, Object> otlpAttr(String key, String value) {
        return Map.of("key", key, "value", Map.of("stringValue", value == null ? "" : value));
    }

    static URI buildOtlpTracesUri(String endpoint) {
        String trimmed = endpoint.trim();
        if (!trimmed.startsWith("http://") && !trimmed.startsWith("https://")) {
            trimmed = "http://" + trimmed;
        }
        if (trimmed.endsWith("/v1/traces")) {
            return URI.create(trimmed);
        }
        return URI.create(trimmed.endsWith("/") ? trimmed + "v1/traces" : trimmed + "/v1/traces");
    }

    private static String escapeLabel(String value) {
        return value.replace("\\", "\\\\").replace("\"", "\\\"");
    }

    @Override
    public void close() {
        flusher.shutdownNow();
        flushSpans();
        if (statusServer != null) {
            statusServer.stop(0);
        }
    }
}
