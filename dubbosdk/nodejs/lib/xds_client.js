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

const http2 = require('node:http2');
const {
  ADS_PATH,
  TYPE_LISTENER,
  TYPE_ROUTE,
  TYPE_CLUSTER,
  TYPE_ENDPOINT,
  encodeDiscoveryRequest,
  decodeDiscoveryResponse,
  decodeListener,
  decodeRouteConfiguration,
  decodeCluster,
  decodeClusterLoadAssignment,
  frameGrpcMessage,
  GrpcFrameDecoder,
} = require('./proto_wire');

class XdsSnapshot {
  constructor(version = '', routesByDomain = {}, endpointsByCluster = {}) {
    this.version = version;
    this.routesByDomain = routesByDomain;
    this.endpointsByCluster = endpointsByCluster;
    this._rr = new Map();
  }

  resolveCluster(domain, reqPath = '/') {
    let rules = this.routesByDomain[domain];
    if ((!rules || rules.length === 0) && domain && domain.includes(':')) {
      rules = this.routesByDomain[domain.slice(0, domain.lastIndexOf(':'))];
    }
    if (!rules || rules.length === 0) {
      rules = this.routesByDomain['*'] || [];
    }
    const matching = rules.filter((r) => !r.pathPrefix || reqPath.startsWith(r.pathPrefix));
    if (matching.length === 0) return null;
    if (matching.length === 1) return matching[0].clusterName;

    const total = matching.reduce((acc, r) => acc + Math.max(1, r.weight || 1), 0);
    const key = `route:${domain}`;
    const counter = this._rr.get(key) || 0;
    this._rr.set(key, counter + 1);
    const idx = counter % total;
    let cursor = 0;
    for (const r of matching) {
      cursor += Math.max(1, r.weight || 1);
      if (idx < cursor) return r.clusterName;
    }
    return matching[0].clusterName;
  }

  selectEndpoint(clusterName) {
    const raw = this.endpointsByCluster[clusterName] || [];
    const healthy = raw.filter((ep) => ep.healthy !== false);
    if (healthy.length === 0) return null;
    const total = healthy.reduce((acc, ep) => acc + Math.max(1, ep.weight || 1), 0);
    const key = `ep:${clusterName}`;
    const counter = this._rr.get(key) || 0;
    this._rr.set(key, counter + 1);
    const idx = counter % total;
    let cursor = 0;
    for (const ep of healthy) {
      cursor += Math.max(1, ep.weight || 1);
      if (idx < cursor) {
        return { ...ep, address: `${ep.host}:${ep.port}` };
      }
    }
    const first = healthy[0];
    return { ...first, address: `${first.host}:${first.port}` };
  }
}

class TripleXdsClient {
  constructor(config, certManager) {
    this.config = config;
    this.certManager = certManager || null;
    this.snapshot = new XdsSnapshot();
    this.connected = false;
    this.listenerNames = [];
    this._closed = false;
    this._retryTimer = null;
    this._activeSession = null;
  }

  setListenerNames(names) {
    this.listenerNames = Array.isArray(names) ? [...names] : [];
  }

  updateSnapshot(snapshot) {
    this.snapshot = snapshot;
  }

  start(initialBackoffMs = 100) {
    if (this._closed) return;
    const minBackoff = Math.min(Math.max(50, initialBackoffMs), 5000);
    let backoff = minBackoff;
    const loop = async () => {
      if (this._closed) return;
      const ok = await this.syncOnce();
      if (this._closed) return;
      backoff = ok ? 5000 : Math.min(backoff * 2, 5000);
      this._retryTimer = setTimeout(loop, backoff);
      this._retryTimer.unref();
    };
    loop();
  }

  async syncOnce(timeoutMs = 5000) {
    const targetUrl = buildAdsOrigin(this.config.xdsServerUri, this.config.tlsEnabled);
    const connectOpts = {};
    if (targetUrl.startsWith('https://') && this.certManager) {
      const tlsOpts = this.certManager.getTlsOptions();
      if (tlsOpts) {
        connectOpts.ca = tlsOpts.ca;
        connectOpts.cert = tlsOpts.cert;
        connectOpts.key = tlsOpts.key;
        connectOpts.rejectUnauthorized = true;
      }
    }

    return new Promise((resolve) => {
      let settled = false;
      const finish = (ok) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        try {
          session.destroy();
        } catch (_) {}
        if (this._activeSession === session) {
          this._activeSession = null;
        }
        this.connected = ok;
        resolve(ok);
      };

      const session = http2.connect(targetUrl, connectOpts);
      this._activeSession = session;
      const timer = setTimeout(() => finish(false), timeoutMs);
      timer.unref();

      session.on('error', () => finish(false));

      const stream = session.request({
        ':method': 'POST',
        ':path': ADS_PATH,
        'content-type': 'application/grpc',
        te: 'trailers',
      });
      stream.on('error', () => finish(false));

      const decoder = new GrpcFrameDecoder();
      const routesByDomain = {};
      const endpointsByCluster = {};
      const rdsNames = new Set();
      const edsNames = new Set();
      let lastVersion = this.snapshot.version;
      let stage = 'lds';

      const sendReq = (typeUrl, resourceNames, versionInfo = '', responseNonce = '', errorMessage = '') => {
        const msg = encodeDiscoveryRequest({
          versionInfo,
          nodeId: this.config.nodeId,
          namespace: this.config.namespace,
          resourceNames,
          typeUrl,
          responseNonce,
          errorMessage,
        });
        stream.write(frameGrpcMessage(msg));
      };

      const finishSnapshot = () => {
        this.snapshot = new XdsSnapshot(lastVersion, routesByDomain, endpointsByCluster);
        try {
          stream.end();
        } catch (_) {}
        finish(true);
      };

      const requestNextAfterRoutes = () => {
        const clusters = new Set();
        for (const rules of Object.values(routesByDomain)) {
          for (const r of rules) {
            if (r.clusterName) clusters.add(r.clusterName);
          }
        }
        if (clusters.size > 0) {
          stage = 'cds';
          sendReq(TYPE_CLUSTER, Array.from(clusters).sort());
        } else {
          finishSnapshot();
        }
      };

      stream.on('data', (chunk) => {
        const frames = decoder.push(chunk);
        for (const frame of frames) {
          let resp;
          try {
            resp = decodeDiscoveryResponse(frame);
          } catch (err) {
            sendReq(TYPE_LISTENER, this.listenerNames, lastVersion, '', err.message);
            continue;
          }
          if (resp.versionInfo) lastVersion = resp.versionInfo;

          if (resp.typeUrl === TYPE_LISTENER) {
            for (const res of resp.resources) {
              const l = decodeListener(res.value);
              for (const rds of l.rdsNames) rdsNames.add(rds);
              for (const inlineMap of l.inlineRoutes) {
                for (const [d, rules] of Object.entries(inlineMap)) {
                  routesByDomain[d] = (routesByDomain[d] || []).concat(rules);
                }
              }
            }
            sendReq(TYPE_LISTENER, this.listenerNames, resp.versionInfo, resp.nonce);
            if (stage === 'lds') {
              if (rdsNames.size > 0) {
                stage = 'rds';
                sendReq(TYPE_ROUTE, Array.from(rdsNames).sort());
              } else {
                requestNextAfterRoutes();
              }
            }
          } else if (resp.typeUrl === TYPE_ROUTE) {
            for (const res of resp.resources) {
              const map = decodeRouteConfiguration(res.value);
              for (const [d, rules] of Object.entries(map)) {
                routesByDomain[d] = (routesByDomain[d] || []).concat(rules);
              }
            }
            sendReq(TYPE_ROUTE, Array.from(rdsNames).sort(), resp.versionInfo, resp.nonce);
            if (stage === 'rds') {
              requestNextAfterRoutes();
            }
          } else if (resp.typeUrl === TYPE_CLUSTER) {
            for (const res of resp.resources) {
              const cl = decodeCluster(res.value);
              if (cl.edsServiceName) edsNames.add(cl.edsServiceName);
            }
            sendReq(TYPE_CLUSTER, Array.from(edsNames).sort(), resp.versionInfo, resp.nonce);
            if (stage === 'cds') {
              if (edsNames.size > 0) {
                stage = 'eds';
                sendReq(TYPE_ENDPOINT, Array.from(edsNames).sort());
              } else {
                finishSnapshot();
              }
            }
          } else if (resp.typeUrl === TYPE_ENDPOINT) {
            for (const res of resp.resources) {
              const cla = decodeClusterLoadAssignment(res.value);
              if (cla.clusterName) {
                endpointsByCluster[cla.clusterName] = cla.endpoints;
              }
            }
            sendReq(TYPE_ENDPOINT, Array.from(edsNames).sort(), resp.versionInfo, resp.nonce);
            if (stage === 'eds') {
              finishSnapshot();
            }
          } else {
            sendReq(resp.typeUrl, [], lastVersion, resp.nonce, `unsupported type_url ${resp.typeUrl}`);
          }
        }
      });

      stream.on('end', () => {
        if (!settled) finish(false);
      });

      sendReq(TYPE_LISTENER, this.listenerNames);
    });
  }

  resolveTarget(domain, reqPath = '/') {
    const cluster = this.snapshot.resolveCluster(domain, reqPath);
    if (!cluster) return null;
    return this.snapshot.selectEndpoint(cluster);
  }

  close() {
    this._closed = true;
    if (this._retryTimer) {
      clearTimeout(this._retryTimer);
      this._retryTimer = null;
    }
    if (this._activeSession) {
      try {
        this._activeSession.close();
      } catch (_) {}
      this._activeSession = null;
    }
    this.connected = false;
  }
}

function buildAdsOrigin(rawUri, tlsEnabled) {
  const trimmed = String(rawUri || '').trim().replace(/\/+$/, '');
  if (trimmed.startsWith('http://') || trimmed.startsWith('https://')) {
    return trimmed;
  }
  const scheme = tlsEnabled ? 'https://' : 'http://';
  return `${scheme}${trimmed}`;
}

module.exports = { XdsSnapshot, TripleXdsClient, buildAdsOrigin };
