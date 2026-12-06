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
package org.apache.dubbo.sdk.agent.instrument;

import org.apache.dubbo.sdk.agent.security.CertificateManager;
import org.apache.dubbo.sdk.agent.telemetry.OtelTelemetryReporter;
import org.apache.dubbo.sdk.agent.telemetry.SpanContext;
import org.apache.dubbo.sdk.agent.xds.TripleXdsClient;
import org.apache.dubbo.sdk.agent.xds.XdsSnapshot;

import javax.net.ssl.SSLContext;
import java.util.Map;
import java.util.Optional;
import java.util.concurrent.atomic.AtomicReference;

/**
 * Global in-process bridge exposing active xDS resolution, mTLS SSLContext,
 * and OTel RPC recording to instrumented Dubbo/Triple classes.
 */
public final class DubboSdkRuntimeBridge {

    private static final AtomicReference<TripleXdsClient> XDS_CLIENT = new AtomicReference<>();
    private static final AtomicReference<CertificateManager> CERT_MANAGER = new AtomicReference<>();
    private static final AtomicReference<OtelTelemetryReporter> TELEMETRY = new AtomicReference<>();

    private DubboSdkRuntimeBridge() {
    }

    public static void install(TripleXdsClient xds, CertificateManager certs, OtelTelemetryReporter telemetry) {
        XDS_CLIENT.set(xds);
        CERT_MANAGER.set(certs);
        TELEMETRY.set(telemetry);
    }

    public static void reset() {
        XDS_CLIENT.set(null);
        CERT_MANAGER.set(null);
        TELEMETRY.set(null);
    }

    public static Optional<XdsSnapshot.Endpoint> resolveEndpoint(String serviceDomain, String path) {
        TripleXdsClient client = XDS_CLIENT.get();
        return client == null ? Optional.empty() : client.resolveTarget(serviceDomain, path);
    }

    public static Optional<SSLContext> getSslContext() {
        CertificateManager cm = CERT_MANAGER.get();
        return cm == null ? Optional.empty() : Optional.of(cm.getSslContext());
    }

    public static SpanContext beginTripleCall(String incomingTraceParent) {
        OtelTelemetryReporter reporter = TELEMETRY.get();
        return reporter == null ? SpanContext.newRoot(0.0) : reporter.startSpan(incomingTraceParent);
    }

    public static void finishTripleCall(
            SpanContext ctx,
            String service,
            String method,
            long startNanos,
            long endNanos,
            boolean error,
            Map<String, String> attrs) {
        OtelTelemetryReporter reporter = TELEMETRY.get();
        if (reporter != null) {
            reporter.recordRpc(ctx, service, method, startNanos, endNanos, error, attrs);
        }
    }
}
