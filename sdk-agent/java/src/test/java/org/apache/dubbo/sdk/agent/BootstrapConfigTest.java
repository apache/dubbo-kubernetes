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
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;

import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Map;

import static org.junit.jupiter.api.Assertions.*;

class BootstrapConfigTest {

    @Test
    void loadsBootstrapJsonAndEnvOverrides(@TempDir Path tempDir) throws Exception {
        Path bootstrapFile = tempDir.resolve("triple-bootstrap.json");
        Files.writeString(bootstrapFile, """
                {
                  "xds_servers": [
                    {
                      "server_uri": "dubbod.dubbo-system.svc:26012",
                      "channel_creds": [
                        {
                          "type": "tls",
                          "config": {
                            "certificate_file": "/etc/dubbo/proxy/cert-chain.pem",
                            "private_key_file": "/etc/dubbo/proxy/key.pem",
                            "ca_certificate_file": "/etc/dubbo/proxy/root-cert.pem"
                          }
                        }
                      ]
                    }
                  ],
                  "node": {
                    "id": "inherent~10.0.0.8~order.shop~shop.svc.cluster.local"
                  },
                  "telemetry": {
                    "tracing_enabled": true,
                    "metrics_enabled": true,
                    "otlp_endpoint": "http://otel.dubbo-system.svc:4318",
                    "sampling_ratio": 0.5,
                    "resource_attributes": {"env": "staging"}
                  }
                }
                """);

        BootstrapConfig cfg = BootstrapConfig.load(Map.of(
                "DUBBO_SDK_AGENT_BOOTSTRAP", bootstrapFile.toString(),
                "POD_NAMESPACE", "shop",
                "OTEL_SERVICE_NAME", "order.shop",
                "OTEL_TRACES_SAMPLER_ARG", "0.25",
                "OTEL_RESOURCE_ATTRIBUTES", "team=core,region=us-east"
        ), "");

        assertEquals("dubbod.dubbo-system.svc:26012", cfg.getXdsServerUri());
        assertEquals("inherent~10.0.0.8~order.shop~shop.svc.cluster.local", cfg.getNodeId());
        assertTrue(cfg.isTlsEnabled());
        assertEquals("/etc/dubbo/proxy/cert-chain.pem", cfg.getCertChainPath());
        assertEquals("/etc/dubbo/proxy/key.pem", cfg.getPrivateKeyPath());
        assertEquals("/etc/dubbo/proxy/root-cert.pem", cfg.getRootCertPath());
        assertTrue(cfg.isTracingEnabled());
        assertEquals("http://otel.dubbo-system.svc:4318", cfg.getOtlpEndpoint());
        assertEquals(0.25, cfg.getSamplingRatio(), 0.0001);
        assertEquals("staging", cfg.getResourceAttributes().get("env"));
        assertEquals("core", cfg.getResourceAttributes().get("team"));
        assertEquals("us-east", cfg.getResourceAttributes().get("region"));
    }

    @Test
    void respectsExporterDisableFlags() throws Exception {
        BootstrapConfig cfg = BootstrapConfig.load(Map.of(
                "XDS_ADDRESS", "127.0.0.1:26012",
                "OTEL_TRACES_EXPORTER", "none",
                "OTEL_METRICS_EXPORTER", "none",
                "OTEL_LOGS_EXPORTER", "none"
        ), "");

        assertEquals("127.0.0.1:26012", cfg.getXdsServerUri());
        assertFalse(cfg.isTracingEnabled());
        assertFalse(cfg.isMetricsEnabled());
        assertFalse(cfg.isLoggingEnabled());
    }
}
