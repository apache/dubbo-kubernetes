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

import javax.net.ssl.SSLContext;
import java.io.Closeable;
import java.io.IOException;
import java.net.URI;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.TreeSet;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicReference;

/**
 * Lightweight Triple ADS client speaking HTTP/2 Protobuf
 * (/service.discovery.v1.AggregatedDiscoveryService/StreamAggregatedResources)
 * directly to dubbod with optional mTLS credentials and bounded backoff.
 */
public final class TripleXdsClient implements Closeable {

    private final BootstrapConfig config;
    private final CertificateManager certManager;
    private final AtomicReference<XdsSnapshot> snapshot = new AtomicReference<>(XdsSnapshot.empty());
    private final AtomicBoolean connected = new AtomicBoolean(false);
    private final AtomicReference<List<String>> listenerNames = new AtomicReference<>(List.of());
    private final AtomicBoolean closed = new AtomicBoolean(false);
    private final ScheduledExecutorService scheduler = Executors.newSingleThreadScheduledExecutor(r -> {
        Thread t = new Thread(r, "dubbo-sdk-agent-xds");
        t.setDaemon(true);
        return t;
    });

    public TripleXdsClient(BootstrapConfig config, CertificateManager certManager) {
        this.config = config;
        this.certManager = certManager;
    }

    public void setListenerNames(List<String> names) {
        listenerNames.set(names == null ? List.of() : List.copyOf(names));
    }

    public void start(long initialBackoffSeconds) {
        if (closed.get()) {
            return;
        }
        long minMs = Math.max(100L, Math.min(initialBackoffSeconds * 1000L, 5000L));
        scheduleNext(0L, minMs);
    }

    private void scheduleNext(long delayMs, long currentBackoffMs) {
        if (closed.get() || scheduler.isShutdown()) {
            return;
        }
        scheduler.schedule(() -> {
            if (closed.get()) {
                return;
            }
            boolean ok = syncOnce();
            long nextDelay = ok ? 5000L : currentBackoffMs;
            long nextBackoff = ok ? 100L : Math.min(currentBackoffMs * 2L, 5000L);
            scheduleNext(nextDelay, nextBackoff);
        }, delayMs, TimeUnit.MILLISECONDS);
    }

    public boolean syncOnce() {
        return syncOnce(5000);
    }

    public boolean syncOnce(int timeoutMs) {
        Target target = parseAdsTarget(config.getXdsServerUri(), config.isTlsEnabled());
        SSLContext sslCtx = (target.tls() && certManager != null) ? certManager.getSslContext() : null;
        List<String> subscribedListeners = listenerNames.get();
        String lastVersion = snapshot.get().getVersion();

        try (ProtoWire.H2GrpcAdsStream stream = new ProtoWire.H2GrpcAdsStream(
                target.host(), target.port(), target.tls(), sslCtx, timeoutMs)) {
            Map<String, List<XdsSnapshot.RouteRule>> routesByDomain = new LinkedHashMap<>();
            Map<String, List<XdsSnapshot.Endpoint>> endpointsByCluster = new LinkedHashMap<>();
            Set<String> rdsNames = new TreeSet<>();

            // 1. LDS
            ProtoWire.DiscoveryResponse ldsResp = sendAndRecv(stream, ProtoWire.TYPE_LISTENER, subscribedListeners);
            if (!ldsResp.versionInfo().isEmpty()) {
                lastVersion = ldsResp.versionInfo();
            }
            for (ProtoWire.AnyMessage res : ldsResp.resources()) {
                ProtoWire.ListenerInfo info = ProtoWire.decodeListener(res.value());
                rdsNames.addAll(info.rdsNames());
                for (Map<String, List<XdsSnapshot.RouteRule>> inline : info.inlineRoutes()) {
                    mergeRoutes(routesByDomain, inline);
                }
            }

            // 2. RDS
            if (!rdsNames.isEmpty()) {
                ProtoWire.DiscoveryResponse rdsResp = sendAndRecv(stream, ProtoWire.TYPE_ROUTE, new ArrayList<>(rdsNames));
                if (!rdsResp.versionInfo().isEmpty()) {
                    lastVersion = rdsResp.versionInfo();
                }
                for (ProtoWire.AnyMessage res : rdsResp.resources()) {
                    mergeRoutes(routesByDomain, ProtoWire.decodeRouteConfiguration(res.value()));
                }
            }

            // 3. CDS -> 4. EDS
            Set<String> clusterNames = new TreeSet<>();
            for (List<XdsSnapshot.RouteRule> rules : routesByDomain.values()) {
                for (XdsSnapshot.RouteRule r : rules) {
                    if (!r.clusterName().isEmpty()) {
                        clusterNames.add(r.clusterName());
                    }
                }
            }
            if (!clusterNames.isEmpty()) {
                ProtoWire.DiscoveryResponse cdsResp = sendAndRecv(stream, ProtoWire.TYPE_CLUSTER, new ArrayList<>(clusterNames));
                Set<String> edsNames = new LinkedHashSet<>();
                for (ProtoWire.AnyMessage res : cdsResp.resources()) {
                    ProtoWire.ClusterInfo ci = ProtoWire.decodeCluster(res.value());
                    if (!ci.edsServiceName().isEmpty()) {
                        edsNames.add(ci.edsServiceName());
                    }
                }
                if (!edsNames.isEmpty()) {
                    ProtoWire.DiscoveryResponse edsResp = sendAndRecv(stream, ProtoWire.TYPE_ENDPOINT, new ArrayList<>(edsNames));
                    if (!edsResp.versionInfo().isEmpty()) {
                        lastVersion = edsResp.versionInfo();
                    }
                    for (ProtoWire.AnyMessage res : edsResp.resources()) {
                        ProtoWire.ClaInfo cla = ProtoWire.decodeClusterLoadAssignment(res.value());
                        if (!cla.clusterName().isEmpty()) {
                            endpointsByCluster.put(cla.clusterName(), cla.endpoints());
                        }
                    }
                }
            }

            snapshot.set(new XdsSnapshot(lastVersion, routesByDomain, endpointsByCluster));
            connected.set(true);
            return true;
        } catch (Exception e) {
            connected.set(false);
            return false;
        }
    }

    private ProtoWire.DiscoveryResponse sendAndRecv(
            ProtoWire.H2GrpcAdsStream stream,
            String typeUrl,
            List<String> resourceNames) throws IOException {
        byte[] req = ProtoWire.encodeDiscoveryRequest(
                "", config.getNodeId(), config.getNamespace(), resourceNames, typeUrl, "", "");
        stream.sendMessage(req);
        while (true) {
            byte[] raw = stream.recvMessage();
            ProtoWire.DiscoveryResponse resp = ProtoWire.decodeDiscoveryResponse(raw);
            if (typeUrl.equals(resp.typeUrl())) {
                byte[] ack = ProtoWire.encodeDiscoveryRequest(
                        resp.versionInfo(), config.getNodeId(), config.getNamespace(),
                        resourceNames, typeUrl, resp.nonce(), "");
                stream.sendMessage(ack);
                return resp;
            }
        }
    }

    private static void mergeRoutes(
            Map<String, List<XdsSnapshot.RouteRule>> dst,
            Map<String, List<XdsSnapshot.RouteRule>> src) {
        for (Map.Entry<String, List<XdsSnapshot.RouteRule>> entry : src.entrySet()) {
            dst.computeIfAbsent(entry.getKey(), k -> new ArrayList<>()).addAll(entry.getValue());
        }
    }

    public void updateSnapshot(XdsSnapshot next) {
        if (next != null) {
            snapshot.set(next);
        }
    }

    public Optional<XdsSnapshot.Endpoint> resolveTarget(String domain, String path) {
        XdsSnapshot current = snapshot.get();
        return current.resolveCluster(domain, path).flatMap(current::selectEndpoint);
    }

    public XdsSnapshot getSnapshot() {
        return snapshot.get();
    }

    public boolean isConnected() {
        return connected.get();
    }

    @Override
    public void close() {
        closed.set(true);
        scheduler.shutdownNow();
        connected.set(false);
    }

    record Target(String host, int port, boolean tls) {
    }

    static Target parseAdsTarget(String rawUri, boolean defaultTls) {
        String trimmed = rawUri == null ? "" : rawUri.trim();
        while (trimmed.endsWith("/")) {
            trimmed = trimmed.substring(0, trimmed.length() - 1);
        }
        boolean tls = defaultTls;
        String withScheme = trimmed;
        if (trimmed.startsWith("http://")) {
            tls = false;
        } else if (trimmed.startsWith("https://")) {
            tls = true;
        } else {
            withScheme = (tls ? "https://" : "http://") + trimmed;
        }
        URI uri = URI.create(withScheme);
        String host = uri.getHost() != null ? uri.getHost() : "127.0.0.1";
        int port = uri.getPort();
        if (port <= 0) {
            port = tls ? 26012 : 15010;
        }
        return new Target(host, port, tls);
    }
}
