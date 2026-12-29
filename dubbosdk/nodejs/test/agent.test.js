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

const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');
const fs = require('node:fs');
const http = require('node:http');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');

const { loadBootstrapConfig } = require('../lib/bootstrap');
const { CertificateManager } = require('../lib/cert_manager');
const { TripleXdsClient } = require('../lib/xds_client');
const { DubboSdkAgent } = require('../lib/agent');

test('loads bootstrap JSON and env overrides', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dubbo-node-bs-'));
  try {
    const file = path.join(dir, 'triple-bootstrap.json');
    fs.writeFileSync(file, JSON.stringify({
      xds_servers: [{
        server_uri: 'dubbod.dubbo-system.svc:26012',
        channel_creds: [{
          type: 'tls',
          config: {
            certificate_file: '/etc/dubbo/proxy/cert-chain.pem',
            private_key_file: '/etc/dubbo/proxy/key.pem',
            ca_certificate_file: '/etc/dubbo/proxy/root-cert.pem',
          },
        }],
      }],
      node: { id: 'inherent~10.0.0.8~order.shop~shop.svc.cluster.local' },
    }));

    const cfg = loadBootstrapConfig({
      DUBBO_SDK_AGENT_BOOTSTRAP: file,
      POD_NAMESPACE: 'shop',
    });
    assert.equal(cfg.xdsServerUri, 'dubbod.dubbo-system.svc:26012');
    assert.equal(cfg.nodeId, 'inherent~10.0.0.8~order.shop~shop.svc.cluster.local');
    assert.equal(cfg.tlsEnabled, true);
    assert.equal(cfg.rootCertPath, '/etc/dubbo/proxy/root-cert.pem');
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('loads PEM credentials and hot-reloads on rotation', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dubbo-node-cert-'));
  try {
    const certPath = path.join(dir, 'cert-chain.pem');
    const keyPath = path.join(dir, 'key.pem');
    const rootPath = path.join(dir, 'root-cert.pem');

    const gen = (cn) => {
      execFileSync('openssl', [
        'req', '-x509', '-newkey', 'rsa:2048', '-nodes',
        '-keyout', keyPath, '-out', certPath,
        '-days', '1', '-subj', `/CN=${cn}`,
      ], { stdio: 'ignore' });
      fs.copyFileSync(certPath, rootPath);
    };

    gen('workload-v1');
    const cm = new CertificateManager(certPath, keyPath, rootPath);
    try {
      assert.equal(cm.reloadCount, 1);
      assert.equal(cm.reloadIfChanged(), false);
      assert.ok(cm.getTlsOptions().secureContext);

      gen('workload-v2');
      assert.equal(cm.reloadIfChanged(), true);
      assert.equal(cm.reloadCount, 2);
    } finally {
      cm.close();
    }
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('syncs Triple xDS snapshot and selects weighted healthy endpoints', async () => {
  const payload = JSON.stringify({
    version_info: 'v7',
    routes: {
      'order.shop.svc.cluster.local': [
        { path_prefix: '/org.apache.dubbo.OrderService/', cluster: 'outbound|50051||order.shop.svc.cluster.local', weight: 100 },
      ],
    },
    endpoints: {
      'outbound|50051||order.shop.svc.cluster.local': [
        { host: '10.0.0.1', port: 50051, weight: 2, healthy: true },
        { host: '10.0.0.2', port: 50051, weight: 1, healthy: true },
        { host: '10.0.0.3', port: 50051, weight: 5, healthy: false },
      ],
    },
  });

  const server = http.createServer((req, res) => {
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(payload);
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));

  try {
    const { port } = server.address();
    const cfg = loadBootstrapConfig({ XDS_ADDRESS: `http://127.0.0.1:${port}`, POD_NAMESPACE: 'shop' });
    const client = new TripleXdsClient(cfg, null);
    try {
      const ok = await client.syncOnce();
      assert.equal(ok, true);
      assert.equal(client.connected, true);
      assert.equal(client.snapshot.version, 'v7');

      const hits = {};
      for (let i = 0; i < 6; i++) {
        const ep = client.resolveTarget('order.shop.svc.cluster.local', '/org.apache.dubbo.OrderService/Create');
        assert.ok(ep);
        assert.notEqual(ep.host, '10.0.0.3');
        hits[ep.address] = (hits[ep.address] || 0) + 1;
      }
      assert.equal(hits['10.0.0.1:50051'], 4);
      assert.equal(hits['10.0.0.2:50051'], 2);
    } finally {
      client.close();
    }
  } finally {
    await new Promise((resolve) => server.close(resolve));
  }
});

test('agent boots fail-open, detects @apachedubbo packages, and cleans up global bridge', () => {
  const agent = DubboSdkAgent.startFailOpen({ XDS_ADDRESS: 'dubbod.dubbo-system.svc:26012' }, false);
  assert.ok(agent);
  assert.equal(globalThis.__DUBBO_SDK_AGENT__, agent);
  try {
    try {
      require('@apachedubbo/dubbo-node');
    } catch (_) {
      // Package does not need to be installed for Module._load observation.
    }
    try {
      require('@apachedubbo/dubbo/protocol-triple');
    } catch (_) {
      // Expected in standalone unit test.
    }
    assert.ok(agent.getObservedModules().includes('@apachedubbo/dubbo-node'));
    assert.ok(agent.getObservedModules().includes('@apachedubbo/dubbo/protocol-triple'));
    assert.ok(agent.getDetectedCapabilities().includes('dubbo-js-node'));
    assert.ok(agent.getDetectedCapabilities().includes('dubbo-js-triple'));
  } finally {
    agent.close();
  }
  assert.equal(globalThis.__DUBBO_SDK_AGENT__, undefined);
});
