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
package org.apache.dubbo.sdk.agent;

import com.sun.net.httpserver.HttpServer;
import org.apache.dubbo.sdk.agent.config.BootstrapConfig;
import org.apache.dubbo.sdk.agent.telemetry.OtelTelemetryReporter;
import org.apache.dubbo.sdk.agent.telemetry.SpanContext;
import org.junit.jupiter.api.Test;

import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.util.Map;
import java.util.concurrent.atomic.AtomicReference;

import static org.junit.jupiter.api.Assertions.*;

class OtelTelemetryReporterTest {

    @Test
    void exportsOtlpTracesAndRendersPrometheusMetrics() throws Exception {
        AtomicReference<String> receivedPayload = new AtomicReference<>();
        HttpServer collector = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        collector.createContext("/v1/traces", exchange -> {
            receivedPayload.set(new String(exchange.getRequestBody().readAllBytes(), StandardCharsets.UTF_8));
            exchange.sendResponseHeaders(200, -1);
            exchange.close();
        });
        collector.start();

        try {
            int port = collector.getAddress().getPort();
            BootstrapConfig cfg = BootstrapConfig.load(Map.of(
                    "OTEL_SERVICE_NAME", "payment.shop",
                    "POD_NAMESPACE", "shop",
                    "OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:" + port,
                    "OTEL_TRACES_SAMPLER_ARG", "1.0",
                    "OTEL_RESOURCE_ATTRIBUTES", "env=prod"
            ), "");

            try (OtelTelemetryReporter reporter = new OtelTelemetryReporter(cfg)) {
                String incoming = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";
                SpanContext span = reporter.startSpan(incoming);
                assertEquals("4bf92f3577b34da6a3ce929d0e0e4736", span.traceId());
                assertEquals("00f067aa0ba902b7", span.parentSpanId());
                assertTrue(span.sampled());

                long start = System.currentTimeMillis() * 1_000_000L;
                reporter.recordRpc(span, "org.apache.dubbo.PaymentService", "Charge", start, start + 5_000_000L, false, Map.of("peer", "10.0.0.9"));
                reporter.recordRpc(span, "org.apache.dubbo.PaymentService", "Charge", start, start + 2_000_000L, true, null);

                int exported = reporter.flushSpans();
                assertEquals(2, exported);
                assertEquals(2L, reporter.getExportedSpanCount());

                String payload = receivedPayload.get();
                assertNotNull(payload);
                assertTrue(payload.contains("4bf92f3577b34da6a3ce929d0e0e4736"));
                assertTrue(payload.contains("payment.shop"));
                assertTrue(payload.contains("org.apache.dubbo.PaymentService/Charge"));

                String metrics = reporter.renderPrometheusMetrics();
                assertTrue(metrics.contains("dubbo_sdk_agent_rpc_requests_total{method=\"org.apache.dubbo.PaymentService/Charge\"} 2"));
                assertTrue(metrics.contains("dubbo_sdk_agent_rpc_errors_total{method=\"org.apache.dubbo.PaymentService/Charge\"} 1"));
                assertTrue(metrics.contains("dubbo_sdk_agent_exported_spans_total 2"));
            }
        } finally {
            collector.stop(0);
        }
    }
}
