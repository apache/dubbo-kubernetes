// Licensed to the Apache Software Foundation (ASF) under one or more
// contributor license agreements.  See the NOTICE file distributed with
// this work for additional information regarding copyright ownership.
// The ASF licenses this file to You under the Apache License, Version 2.0
// (the "License"); you may not use this file except in compliance with
// the License.  You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

'use strict';

const http = require('node:http');
const https = require('node:https');

class XdsSnapshot {
  constructor(version = '', routesByDomain = {}, endpointsByCluster = {}) {
    this.version = version;
    this.routesByDomain = routesByDomain;
    this.endpointsByCluster = endpointsByCluster;
    this._cursor = 0;
  }

  resolveCluster(domain, path = '/') {
    const rules = this.routesByDomain[domain] || this.routesByDomain['*'];
    if (!Array.isArray(rules) || rules.length === 0) {
      return null;
    }
    const normalized = path || '/';
    let best = null;
    for (const rule of rules) {
      const prefix = rule.pathPrefix || '/';
      if (normalized.startsWith(prefix)) {
        if (!best || prefix.length > (best.pathPrefix || '/').length) {
          best = rule;
        }
      }
    }
    return best ? best.clusterName : null;
  }

  selectEndpoint(clusterName) {
    const all = this.endpointsByCluster[clusterName];
    if (!Array.isArray(all) || all.length === 0) {
      return null;
    }
    const healthy = all.filter((ep) => ep.healthy !== false);
    if (healthy.length === 0) {
      return null;
    }
    let totalWeight = 0;
    for (const ep of healthy) {
      totalWeight += Math.max(1, Number(ep.weight) || 1);
    }
    const slot = this._cursor++ % totalWeight;
    let cumulative = 0;
    for (const ep of healthy) {
      cumulative += Math.max(1, Number(ep.weight) || 1);
      if (slot < cumulative) {
        return ep;
      }
    }
    return healthy[0];
  }
}

class TripleXdsClient {
  constructor(config, certManager = null) {
    this.config = config;
    this.certManager = certManager;
    this.snapshot = new XdsSnapshot();
    this.connected = false;
    this.timer = null;
  }

  start(pollIntervalMs = 15000) {
    if (pollIntervalMs <= 0 || this.timer) {
      return;
    }
    this.syncOnce().catch(() => {});
    this.timer = setInterval(() => {
      this.syncOnce().catch(() => {});
    }, pollIntervalMs);
    this.timer.unref();
  }

  async syncOnce() {
    const url = buildDiscoveryUrl(this.config.xdsServerUri, this.config.tlsEnabled);
    const payload = JSON.stringify({
      node_id: this.config.nodeId,
      generator: 'triple',
      version_info: this.snapshot.version,
    });

    const isHttps = url.protocol === 'https:';
    const transport = isHttps ? https : http;
    const reqOpts = {
      method: 'POST',
      hostname: url.hostname,
      port: url.port || (isHttps ? 443 : 80),
      path: url.pathname + url.search,
      timeout: 5000,
      headers: {
        'content-type': 'application/json',
        'content-length': Buffer.byteLength(payload),
        'x-dubbo-node-id': this.config.nodeId,
      },
    };
    if (isHttps && this.certManager) {
      const tlsOpts = this.certManager.getTlsOptions();
      reqOpts.cert = tlsOpts.cert;
      reqOpts.key = tlsOpts.key;
      reqOpts.ca = tlsOpts.ca;
    }

    return new Promise((resolve) => {
      const req = transport.request(reqOpts, (res) => {
        const chunks = [];
        res.on('data', (c) => chunks.push(c));
        res.on('end', () => {
          if (res.statusCode >= 200 && res.statusCode < 300) {
            this.connected = true;
            const body = Buffer.concat(chunks).toString('utf8').trim();
            if (body) {
              try {
                this.applyDiscoveryResponseJson(body);
              } catch {
                // Retain last valid snapshot.
              }
            }
            resolve(true);
            return;
          }
          this.connected = false;
          resolve(false);
        });
      });
      req.on('timeout', () => {
        req.destroy();
        this.connected = false;
        resolve(false);
      });
      req.on('error', () => {
        this.connected = false;
        resolve(false);
      });
      req.write(payload);
      req.end();
    });
  }

  applyDiscoveryResponseJson(jsonStr) {
    const raw = JSON.parse(jsonStr);
    const version = typeof raw.version_info === 'string' ? raw.version_info : this.snapshot.version;
    const routes = {};
    if (raw.routes && typeof raw.routes === 'object') {
      for (const [domain, rules] of Object.entries(raw.routes)) {
        if (!Array.isArray(rules)) continue;
        routes[domain] = rules
          .filter((r) => r && typeof r.cluster === 'string' && r.cluster.trim() !== '')
          .map((r) => ({
            pathPrefix: typeof r.path_prefix === 'string' ? r.path_prefix : '/',
            clusterName: r.cluster,
            weight: Number(r.weight) || 100,
          }));
      }
    }
    const endpoints = {};
    if (raw.endpoints && typeof raw.endpoints === 'object') {
      for (const [cluster, eps] of Object.entries(raw.endpoints)) {
        if (!Array.isArray(eps)) continue;
        endpoints[cluster] = eps
          .filter((ep) => ep && typeof ep.host === 'string' && Number(ep.port) > 0)
          .map((ep) => ({
            host: ep.host,
            port: Number(ep.port),
            weight: Number(ep.weight) || 1,
            healthy: ep.healthy !== false,
            address: `${ep.host}:${Number(ep.port)}`,
          }));
      }
    }
    this.snapshot = new XdsSnapshot(version, routes, endpoints);
  }

  updateSnapshot(next) {
    if (next) {
      this.snapshot = next;
    }
  }

  resolveTarget(serviceDomain, path = '/') {
    const cluster = this.snapshot.resolveCluster(serviceDomain, path);
    if (!cluster) {
      return null;
    }
    return this.snapshot.selectEndpoint(cluster);
  }

  close() {
    if (this.timer) {
      clearInterval(this.timer);
      this.timer = null;
    }
  }
}

function buildDiscoveryUrl(rawServerUri, tlsEnabled) {
  const trimmed = rawServerUri.trim();
  if (trimmed.startsWith('http://') || trimmed.startsWith('https://')) {
    return new URL(trimmed.endsWith('/v3/discovery:triple') ? trimmed : `${trimmed}/v3/discovery:triple`);
  }
  const scheme = tlsEnabled ? 'https://' : 'http://';
  return new URL(`${scheme}${trimmed}/v3/discovery:triple`);
}

module.exports = { XdsSnapshot, TripleXdsClient, buildDiscoveryUrl };
