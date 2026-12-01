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

import org.apache.dubbo.sdk.agent.config.BootstrapConfig;
import org.apache.dubbo.sdk.agent.instrument.DubboSdkRuntimeBridge;
import org.apache.dubbo.sdk.agent.instrument.TripleInstrumentationTransformer;
import org.apache.dubbo.sdk.agent.security.CertificateManager;
import org.apache.dubbo.sdk.agent.telemetry.OtelTelemetryReporter;
import org.apache.dubbo.sdk.agent.xds.TripleXdsClient;

import java.io.Closeable;
import java.lang.instrument.Instrumentation;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Map;
import java.util.concurrent.atomic.AtomicReference;

/**
 * Java agent entrypoint for dubbo-sdk-agent injected via
 * JAVA_TOOL_OPTIONS=-javaagent:/var/run/dubbo/sdk-agent/dubbo-sdk-agent.jar.
 */
public final class DubboSdkAgent implements Closeable {

    private static final AtomicReference<DubboSdkAgent> INSTANCE = new AtomicReference<>();

    private final BootstrapConfig config;
    private final CertificateManager certificateManager;
    private final TripleXdsClient xdsClient;
    private final OtelTelemetryReporter telemetryReporter;
    private final TripleInstrumentationTransformer transformer;

    private DubboSdkAgent(
            BootstrapConfig config,
            CertificateManager certificateManager,
            TripleXdsClient xdsClient,
            OtelTelemetryReporter telemetryReporter,
            TripleInstrumentationTransformer transformer) {
        this.config = config;
        this.certificateManager = certificateManager;
        this.xdsClient = xdsClient;
        this.telemetryReporter = telemetryReporter;
        this.transformer = transformer;
    }

    public static void premain(String agentArgs, Instrumentation inst) {
        startFailOpen(agentArgs, inst, System.getenv(), true);
    }

    public static void agentmain(String agentArgs, Instrumentation inst) {
        startFailOpen(agentArgs, inst, System.getenv(), true);
    }

    public static DubboSdkAgent startFailOpen(
            String agentArgs,
            Instrumentation inst,
            Map<String, String> env,
            boolean startBackgroundLoops) {
        try {
            BootstrapConfig config = BootstrapConfig.load(env, agentArgs);
            CertificateManager certManager = loadCertManagerIfPresent(config);
            TripleXdsClient xdsClient = new TripleXdsClient(config, certManager);
            OtelTelemetryReporter telemetry = new OtelTelemetryReporter(config);
            TripleInstrumentationTransformer transformer = new TripleInstrumentationTransformer();

            if (inst != null) {
                inst.addTransformer(transformer, true);
            }
            DubboSdkRuntimeBridge.install(xdsClient, certManager, telemetry);

            if (startBackgroundLoops) {
                if (certManager != null) {
                    certManager.startAutoReload(60);
                }
                xdsClient.start(15);
                telemetry.start(5);
            }

            DubboSdkAgent agent = new DubboSdkAgent(config, certManager, xdsClient, telemetry, transformer);
            DubboSdkAgent prev = INSTANCE.getAndSet(agent);
            if (prev != null) {
                prev.close();
            }
            if (startBackgroundLoops) {
                Runtime.getRuntime().addShutdownHook(new Thread(agent::close, "dubbo-sdk-agent-shutdown"));
            }
            return agent;
        } catch (Exception e) {
            System.err.println("[dubbo-sdk-agent] initialization failed (fail-open): " + e.getMessage());
            return null;
        }
    }

    private static CertificateManager loadCertManagerIfPresent(BootstrapConfig config) {
        Path cert = Path.of(config.getCertChainPath());
        Path key = Path.of(config.getPrivateKeyPath());
        Path root = Path.of(config.getRootCertPath());
        if (!Files.isRegularFile(cert) || !Files.isRegularFile(key) || !Files.isRegularFile(root)) {
            return null;
        }
        try {
            return new CertificateManager(cert, key, root);
        } catch (Exception e) {
            System.err.println("[dubbo-sdk-agent] workload certificate load skipped: " + e.getMessage());
            return null;
        }
    }

    public static DubboSdkAgent getInstance() {
        return INSTANCE.get();
    }

    public BootstrapConfig getConfig() { return config; }
    public CertificateManager getCertificateManager() { return certificateManager; }
    public TripleXdsClient getXdsClient() { return xdsClient; }
    public OtelTelemetryReporter getTelemetryReporter() { return telemetryReporter; }
    public TripleInstrumentationTransformer getTransformer() { return transformer; }

    @Override
    public void close() {
        DubboSdkRuntimeBridge.reset();
        telemetryReporter.close();
        xdsClient.close();
        if (certificateManager != null) {
            certificateManager.close();
        }
        INSTANCE.compareAndSet(this, null);
    }
}
