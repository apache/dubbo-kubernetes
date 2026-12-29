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
import org.apache.dubbo.sdk.agent.xds.ProtoWire;
import org.apache.dubbo.sdk.agent.xds.TripleXdsClient;
import org.apache.dubbo.sdk.agent.xds.XdsSnapshot;
import org.junit.jupiter.api.Test;

import java.io.ByteArrayOutputStream;
import java.io.DataInputStream;
import java.io.OutputStream;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;

import static org.junit.jupiter.api.Assertions.*;

class TripleXdsClientTest {

    @Test
    void syncsAdsOverHttp2ProtobufAndRoutesWeightedHealthyEndpoints() throws Exception {
        String clusterName = "outbound|50051||order.shop.svc.cluster.local";
        String routeName = "50051";

        ByteArrayOutputStream rdsRef = new ByteArrayOutputStream();
        ProtoWire.writeString(rdsRef, 2, routeName);
        ByteArrayOutputStream hcm = new ByteArrayOutputStream();
        ProtoWire.writeBytes(hcm, 3, rdsRef.toByteArray());
        ByteArrayOutputStream apiListener = new ByteArrayOutputStream();
        ProtoWire.writeBytes(apiListener, 1, ProtoWire.encodeAny(ProtoWire.TYPE_HCM, hcm.toByteArray()));
        ByteArrayOutputStream listener = new ByteArrayOutputStream();
        ProtoWire.writeString(listener, 1, "order.shop.svc.cluster.local:50051");
        ProtoWire.writeBytes(listener, 19, apiListener.toByteArray());
        byte[] listenerMsg = listener.toByteArray();

        ByteArrayOutputStream match = new ByteArrayOutputStream();
        ProtoWire.writeString(match, 1, "/org.apache.dubbo.OrderService/");
        ByteArrayOutputStream action = new ByteArrayOutputStream();
        ProtoWire.writeString(action, 1, clusterName);
        ByteArrayOutputStream route = new ByteArrayOutputStream();
        ProtoWire.writeBytes(route, 2, match.toByteArray());
        ProtoWire.writeBytes(route, 3, action.toByteArray());
        ByteArrayOutputStream vh = new ByteArrayOutputStream();
        ProtoWire.writeString(vh, 1, "order-vh");
        ProtoWire.writeString(vh, 2, "order.shop.svc.cluster.local");
        ProtoWire.writeBytes(vh, 3, route.toByteArray());
        ByteArrayOutputStream routeCfg = new ByteArrayOutputStream();
        ProtoWire.writeString(routeCfg, 1, routeName);
        ProtoWire.writeBytes(routeCfg, 2, vh.toByteArray());
        byte[] routeCfgMsg = routeCfg.toByteArray();

        ByteArrayOutputStream edsCfg = new ByteArrayOutputStream();
        ProtoWire.writeString(edsCfg, 2, clusterName);
        ByteArrayOutputStream cluster = new ByteArrayOutputStream();
        ProtoWire.writeString(cluster, 1, clusterName);
        ProtoWire.writeBytes(cluster, 3, edsCfg.toByteArray());
        byte[] clusterMsg = cluster.toByteArray();

        ByteArrayOutputStream locality = new ByteArrayOutputStream();
        ProtoWire.writeBytes(locality, 2, makeLbEndpoint("10.0.0.1", 50051, 2, 1));
        ProtoWire.writeBytes(locality, 2, makeLbEndpoint("10.0.0.2", 50051, 1, 1));
        ProtoWire.writeBytes(locality, 2, makeLbEndpoint("10.0.0.3", 50051, 5, 2));
        ByteArrayOutputStream cla = new ByteArrayOutputStream();
        ProtoWire.writeString(cla, 1, clusterName);
        ProtoWire.writeBytes(cla, 2, locality.toByteArray());
        byte[] claMsg = cla.toByteArray();

        try (ServerSocket server = new ServerSocket(0, 1, InetAddress.getByName("127.0.0.1"))) {
            int port = server.getLocalPort();
            Thread serverThread = new Thread(() -> {
                try (Socket conn = server.accept()) {
                    conn.setSoTimeout(5000);
                    DataInputStream in = new DataInputStream(conn.getInputStream());
                    OutputStream out = conn.getOutputStream();
                    byte[] preface = new byte[ProtoWire.H2_PREFACE.length];
                    in.readFully(preface);
                    out.write(ProtoWire.h2Frame(ProtoWire.FRAME_SETTINGS, 0, 0, new byte[0]));
                    out.flush();

                    ByteArrayOutputStream rx = new ByteArrayOutputStream();
                    Set<String> sent = new HashSet<>();
                    boolean hdrSent = false;
                    while (true) {
                        byte[] hdr = new byte[9];
                        in.readFully(hdr);
                        int len = ((hdr[0] & 0xFF) << 16) | ((hdr[1] & 0xFF) << 8) | (hdr[2] & 0xFF);
                        int ftype = hdr[3] & 0xFF;
                        int flags = hdr[4] & 0xFF;
                        int sid = ((hdr[5] & 0x7F) << 24) | ((hdr[6] & 0xFF) << 16) | ((hdr[7] & 0xFF) << 8) | (hdr[8] & 0xFF);
                        byte[] payload = new byte[len];
                        if (len > 0) {
                            in.readFully(payload);
                        }
                        if (ftype == ProtoWire.FRAME_DATA && (flags & ProtoWire.FLAG_END_STREAM) != 0 && len == 0) {
                            break;
                        }
                        if (ftype == ProtoWire.FRAME_SETTINGS && (flags & ProtoWire.FLAG_ACK) == 0) {
                            out.write(ProtoWire.h2Frame(ProtoWire.FRAME_SETTINGS, ProtoWire.FLAG_ACK, 0, new byte[0]));
                            out.flush();
                        } else if (ftype == ProtoWire.FRAME_HEADERS && !hdrSent) {
                            hdrSent = true;
                            byte[] respHdrs = ProtoWire.encodeHpackLiteralHeaders(List.of(
                                    Map.entry(":status", "200"),
                                    Map.entry("content-type", "application/grpc")
                            ));
                            out.write(ProtoWire.h2Frame(ProtoWire.FRAME_HEADERS, ProtoWire.FLAG_END_HEADERS, sid, respHdrs));
                            out.flush();
                        } else if (ftype == ProtoWire.FRAME_DATA) {
                            rx.write(payload);
                            byte[] buf = rx.toByteArray();
                            int pos = 0;
                            while (buf.length - pos >= 5) {
                                int mlen = ((buf[pos + 1] & 0xFF) << 24) | ((buf[pos + 2] & 0xFF) << 16)
                                        | ((buf[pos + 3] & 0xFF) << 8) | (buf[pos + 4] & 0xFF);
                                if (buf.length - pos < 5 + mlen) {
                                    break;
                                }
                                String text = new String(buf, pos + 5, mlen, StandardCharsets.UTF_8);
                                pos += 5 + mlen;
                                String outType = null;
                                byte[] outRes = null;
                                if (text.contains(ProtoWire.TYPE_LISTENER) && sent.add("lds")) {
                                    outType = ProtoWire.TYPE_LISTENER;
                                    outRes = listenerMsg;
                                } else if (text.contains(ProtoWire.TYPE_ROUTE) && sent.add("rds")) {
                                    outType = ProtoWire.TYPE_ROUTE;
                                    outRes = routeCfgMsg;
                                } else if (text.contains(ProtoWire.TYPE_CLUSTER) && sent.add("cds")) {
                                    outType = ProtoWire.TYPE_CLUSTER;
                                    outRes = clusterMsg;
                                } else if (text.contains(ProtoWire.TYPE_ENDPOINT) && sent.add("eds")) {
                                    outType = ProtoWire.TYPE_ENDPOINT;
                                    outRes = claMsg;
                                }
                                if (outType != null) {
                                    byte[] resp = ProtoWire.encodeDiscoveryResponse(
                                            "v42", outType, "n-" + outType,
                                            List.of(new ProtoWire.AnyMessage(outType, outRes)));
                                    out.write(ProtoWire.h2Frame(ProtoWire.FRAME_DATA, 0, sid, ProtoWire.frameGrpcMessage(resp)));
                                    out.flush();
                                }
                            }
                            rx.reset();
                            rx.write(buf, pos, buf.length - pos);
                        }
                    }
                } catch (Exception ignored) {
                }
            });
            serverThread.setDaemon(true);
            serverThread.start();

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
            serverThread.join(2000);
        }
    }

    private static byte[] makeLbEndpoint(String host, int port, int weight, int health) {
        ByteArrayOutputStream sa = new ByteArrayOutputStream();
        ProtoWire.writeString(sa, 2, host);
        ProtoWire.writeUint32(sa, 3, port);
        ByteArrayOutputStream addr = new ByteArrayOutputStream();
        ProtoWire.writeBytes(addr, 1, sa.toByteArray());
        ByteArrayOutputStream ep = new ByteArrayOutputStream();
        ProtoWire.writeBytes(ep, 1, addr.toByteArray());
        ByteArrayOutputStream w = new ByteArrayOutputStream();
        ProtoWire.writeUint32(w, 1, weight);
        ByteArrayOutputStream lb = new ByteArrayOutputStream();
        ProtoWire.writeBytes(lb, 1, ep.toByteArray());
        ProtoWire.writeUint32(lb, 2, health);
        ProtoWire.writeBytes(lb, 4, w.toByteArray());
        return lb.toByteArray();
    }
}
