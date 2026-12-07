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
import org.apache.dubbo.sdk.agent.xds.TripleXdsClient;
import org.apache.dubbo.sdk.agent.xds.XdsSnapshot;
import org.junit.jupiter.api.Test;

import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.util.HashMap;
import java.util.Map;

import static org.junit.jupiter.api.Assertions.*;

class TripleXdsClientTest {

    @Test
    void syncsDiscoverySnapshotAndRoutesWeightedHealthyEndpoints() throws Exception {
        HttpServer mockControlPlane = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        String xdsJson = """
                {
                  "version_info": "v42",
                  "routes": {
                    "order.shop.svc.cluster.local": [
                      {"path_prefix": "/org.apache.dubbo.OrderService/", "cluster": "outbound|50051||order.shop.svc.cluster.local", "weight": 100}
                    ]
                  },
                  "endpoints": {
                    "outbound|50051||order.shop.svc.cluster.local": [
                      {"host": "10.0.0.1", "port": 50051, "weight": 2, "healthy": true},
                      {"host": "10.0.0.2", "port": 50051, "weight": 1, "healthy": true},
                      {"host": "10.0.0.3", "port": 50051, "weight": 5, "healthy": false}
                    ]
                  }
                }
                """;
        mockControlPlane.createContext("/v3/discovery:triple", exchange -> {
            byte[] resp = xdsJson.getBytes(StandardCharsets.UTF_8);
            exchange.sendResponseHeaders(200, resp.length);
            try (OutputStream os = exchange.getResponseBody()) {
                os.write(resp);
            }
        });
        mockControlPlane.start();
        try {
            int port = mockControlPlane.getAddress().getPort();
            BootstrapConfig cfg = BootstrapConfig.load(Map.of(
                    "XDS_ADDRESS", "http://127.0.0.1:" + port,
                    "POD_NAMESPACE", "shop"
            ), "");

            try (TripleXdsClient client = new TripleXdsClient(cfg, null)) {
                assertTrue(client.syncOnce());
                assertTrue(client.isConnected());
                assertEquals("v42", client.getSnapshot().getVersion());

                Map<String, Integer> hits = new HashMap<>();
                for (int i = 0; i < 6; i++) {
                    XdsSnapshot.Endpoint ep = client.resolveTarget("order.shop.svc.cluster.local", "/org.apache.dubbo.OrderService/Create")
                            .orElseThrow();
                    assertNotEquals("10.0.0.3", ep.host(), "Unhealthy endpoint must never be selected");
                    hits.merge(ep.address(), 1, Integer::sum);
                }
                assertEquals(4, hits.get("10.0.0.1:50051"));
                assertEquals(2, hits.get("10.0.0.2:50051"));
            }
        } finally {
            mockControlPlane.stop(0);
        }
    }
}
