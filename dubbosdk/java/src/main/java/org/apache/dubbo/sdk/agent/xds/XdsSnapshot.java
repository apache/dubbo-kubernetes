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

import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.concurrent.atomic.AtomicInteger;

/**
 * Thread-safe snapshot of LDS/RDS/CDS/EDS resources for Proxyless Triple routing.
 */
public final class XdsSnapshot {

    public record Endpoint(String host, int port, int weight, boolean healthy) {
        public String address() {
            return host + ":" + port;
        }
    }

    public record RouteRule(String pathPrefix, String clusterName, int weight) {
    }

    private final String version;
    private final Map<String, List<RouteRule>> routesByDomain;
    private final Map<String, List<Endpoint>> endpointsByCluster;
    private final AtomicInteger roundRobinCursor = new AtomicInteger();

    public XdsSnapshot(
            String version,
            Map<String, List<RouteRule>> routesByDomain,
            Map<String, List<Endpoint>> endpointsByCluster) {
        this.version = version == null ? "" : version;
        Map<String, List<RouteRule>> rCopy = new LinkedHashMap<>();
        if (routesByDomain != null) {
            routesByDomain.forEach((k, v) -> rCopy.put(k, List.copyOf(v)));
        }
        this.routesByDomain = Collections.unmodifiableMap(rCopy);

        Map<String, List<Endpoint>> eCopy = new LinkedHashMap<>();
        if (endpointsByCluster != null) {
            endpointsByCluster.forEach((k, v) -> eCopy.put(k, List.copyOf(v)));
        }
        this.endpointsByCluster = Collections.unmodifiableMap(eCopy);
    }

    public static XdsSnapshot empty() {
        return new XdsSnapshot("", Collections.emptyMap(), Collections.emptyMap());
    }

    public String getVersion() {
        return version;
    }

    public Optional<String> resolveCluster(String domain, String path) {
        List<RouteRule> rules = routesByDomain.get(domain);
        if (rules == null) {
            rules = routesByDomain.get("*");
        }
        if (rules == null || rules.isEmpty()) {
            return Optional.empty();
        }
        String normalizedPath = path == null ? "/" : path;
        RouteRule best = null;
        for (RouteRule rule : rules) {
            String prefix = rule.pathPrefix() == null ? "/" : rule.pathPrefix();
            if (normalizedPath.startsWith(prefix)) {
                if (best == null || prefix.length() > best.pathPrefix().length()) {
                    best = rule;
                }
            }
        }
        return best == null ? Optional.empty() : Optional.of(best.clusterName());
    }

    public Optional<Endpoint> selectEndpoint(String clusterName) {
        List<Endpoint> all = endpointsByCluster.get(clusterName);
        if (all == null || all.isEmpty()) {
            return Optional.empty();
        }
        List<Endpoint> healthy = new ArrayList<>();
        int totalWeight = 0;
        for (Endpoint ep : all) {
            if (ep.healthy()) {
                healthy.add(ep);
                totalWeight += Math.max(1, ep.weight());
            }
        }
        if (healthy.isEmpty()) {
            return Optional.empty();
        }
        int slot = Math.floorMod(roundRobinCursor.getAndIncrement(), totalWeight);
        int cumulative = 0;
        for (Endpoint ep : healthy) {
            cumulative += Math.max(1, ep.weight());
            if (slot < cumulative) {
                return Optional.of(ep);
            }
        }
        return Optional.of(healthy.get(0));
    }

    public Map<String, List<RouteRule>> getRoutesByDomain() {
        return routesByDomain;
    }

    public Map<String, List<Endpoint>> getEndpointsByCluster() {
        return endpointsByCluster;
    }
}
