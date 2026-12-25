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
const http2 = require('node:http2');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');

const { loadBootstrapConfig } = require('../lib/bootstrap');
const { CertificateManager } = require('../lib/cert_manager');
const { TripleXdsClient, XdsSnapshot } = require('../lib/xds_client');
const { DubboSdkAgent } = require('../lib/agent');
const { wrapDubboNodeExports } = require('../lib/dubbo_hook');
const proto = require('../lib/proto_wire');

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

test('syncs Triple ADS over HTTP/2 protobuf and selects weighted healthy endpoints', async () => {
  const clusterName = 'outbound|50051||order.shop.svc.cluster.local';
  const routeName = '50051';

  const hcmMsg = proto.encodeBytes(3, proto.encodeString(2, routeName));
  const apiListener = proto.encodeBytes(1, proto.encodeAny(proto.TYPE_HCM, hcmMsg));
  const listenerMsg = Buffer.concat([
    proto.encodeString(1, 'order.shop.svc.cluster.local:50051'),
    proto.encodeBytes(19, apiListener),
  ]);

  const routeMatch = proto.encodeString(1, '/org.apache.dubbo.OrderService/');
  const routeAction = proto.encodeString(1, clusterName);
  const routeEntry = Buffer.concat([proto.encodeBytes(2, routeMatch), proto.encodeBytes(3, routeAction)]);
  const vh = Buffer.concat([
    proto.encodeString(1, 'order-vh'),
    proto.encodeString(2, 'order.shop.svc.cluster.local'),
    proto.encodeBytes(3, routeEntry),
  ]);
  const routeConfigMsg = Buffer.concat([proto.encodeString(1, routeName), proto.encodeBytes(2, vh)]);

  const clusterMsg = Buffer.concat([
    proto.encodeString(1, clusterName),
    proto.encodeBytes(3, proto.encodeString(2, clusterName)),
  ]);

  const makeLbEp = (host, port, weight, healthStatus) => {
    const sa = Buffer.concat([proto.encodeString(2, host), proto.encodeUint32(3, port)]);
    const addr = proto.encodeBytes(1, sa);
    const ep = proto.encodeBytes(1, addr);
    const w = proto.encodeUint32(1, weight);
    return Buffer.concat([
      proto.encodeBytes(1, ep),
      proto.encodeUint32(2, healthStatus),
      proto.encodeBytes(4, w),
    ]);
  };
  const locality = Buffer.concat([
    proto.encodeBytes(2, makeLbEp('10.0.0.1', 50051, 2, 1)),
    proto.encodeBytes(2, makeLbEp('10.0.0.2', 50051, 1, 1)),
    proto.encodeBytes(2, makeLbEp('10.0.0.3', 50051, 5, 2)),
  ]);
  const claMsg = Buffer.concat([proto.encodeString(1, clusterName), proto.encodeBytes(2, locality)]);

  const server = http2.createServer();
  const activeSessions = new Set();
  server.on('session', (sess) => {
    activeSessions.add(sess);
    sess.on('close', () => activeSessions.delete(sess));
  });
  server.on('stream', (stream, headers) => {
    assert.equal(headers[':path'], proto.ADS_PATH);
    stream.respond({ ':status': 200, 'content-type': 'application/grpc' });
    const dec = new proto.GrpcFrameDecoder();
    const sent = new Set();
    stream.on('data', (chunk) => {
      for (const msg of dec.push(chunk)) {
        const text = msg.toString('utf8');
        let typeUrl = '';
        let res = null;
        if (text.includes(proto.TYPE_LISTENER) && !sent.has('lds')) {
          sent.add('lds');
          typeUrl = proto.TYPE_LISTENER;
          res = listenerMsg;
        } else if (text.includes(proto.TYPE_ROUTE) && !sent.has('rds')) {
          sent.add('rds');
          typeUrl = proto.TYPE_ROUTE;
          res = routeConfigMsg;
        } else if (text.includes(proto.TYPE_CLUSTER) && !sent.has('cds')) {
          sent.add('cds');
          typeUrl = proto.TYPE_CLUSTER;
          res = clusterMsg;
        } else if (text.includes(proto.TYPE_ENDPOINT) && !sent.has('eds')) {
          sent.add('eds');
          typeUrl = proto.TYPE_ENDPOINT;
          res = claMsg;
        }
        if (res) {
          const resp = proto.encodeDiscoveryResponse({
            versionInfo: 'v7',
            typeUrl,
            nonce: `n-${typeUrl}`,
            resources: [{ typeUrl, value: res }],
          });
          stream.write(proto.frameGrpcMessage(resp));
        }
      }
    });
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
    for (const sess of activeSessions) {
      try { sess.destroy(); } catch (_) {}
    }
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

test('dubbo_hook wraps @apachedubbo/dubbo-node createDubboTransport with xDS endpoint and mTLS', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dubbo-node-hook-'));
  try {
    const certPath = path.join(dir, 'cert-chain.pem');
    const keyPath = path.join(dir, 'key.pem');
    const rootPath = path.join(dir, 'root-cert.pem');
    execFileSync('openssl', [
      'req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:prime256v1',
      '-nodes', '-keyout', keyPath, '-out', certPath, '-days', '1', '-subj', '/CN=node-hook-test',
    ], { stdio: 'ignore' });
    fs.copyFileSync(certPath, rootPath);

    const agent = DubboSdkAgent.startFailOpen({
      XDS_ADDRESS: 'dubbod.dubbo-system.svc:26012',
      DUBBO_CERT_CHAIN: certPath,
      DUBBO_PRIVATE_KEY: keyPath,
      DUBBO_CA_ROOT_CERT: rootPath,
    }, false);
    assert.ok(agent);
    try {
      agent.xdsClient.updateSnapshot(new XdsSnapshot(
        'v1',
        { 'order.shop.svc.cluster.local:50051': [{ pathPrefix: '/', clusterName: 'c1', weight: 100 }] },
        { c1: [{ host: '10.20.0.8', port: 50051, weight: 1, healthy: true }] },
      ));

      let capturedOptions = null;
      const mockDubboNode = {
        createDubboTransport(opts) {
          capturedOptions = opts;
          return { transport: true, opts };
        },
      };
      const wrapped = wrapDubboNodeExports(mockDubboNode, () => agent);
      wrapped.createDubboTransport({
        baseUrl: 'https://order.shop.svc.cluster.local:50051',
        httpVersion: '2',
      });
      assert.ok(capturedOptions);
      assert.equal(capturedOptions.baseUrl, 'https://10.20.0.8:50051');
      assert.equal(capturedOptions.nodeOptions.servername, 'order.shop.svc.cluster.local');
      assert.ok(capturedOptions.nodeOptions.ca);
      assert.ok(capturedOptions.nodeOptions.cert);
      assert.ok(capturedOptions.nodeOptions.key);
    } finally {
      agent.close();
    }
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('dubbo_hook wraps createTripleTransport with per-request LB, SNI preservation, and ESM import', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dubbo-node-esm-'));
  try {
    const certPath = path.join(dir, 'cert-chain.pem');
    const keyPath = path.join(dir, 'key.pem');
    const rootPath = path.join(dir, 'root-cert.pem');
    execFileSync('openssl', [
      'req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:prime256v1',
      '-nodes', '-keyout', keyPath, '-out', certPath, '-days', '1', '-subj', '/CN=node-esm-test',
    ], { stdio: 'ignore' });
    fs.copyFileSync(certPath, rootPath);

    const agent = DubboSdkAgent.startFailOpen({
      XDS_ADDRESS: 'dubbod.dubbo-system.svc:26012',
      DUBBO_CERT_CHAIN: certPath,
      DUBBO_PRIVATE_KEY: keyPath,
      DUBBO_CA_ROOT_CERT: rootPath,
    }, false);
    assert.ok(agent);
    try {
      agent.xdsClient.updateSnapshot(new XdsSnapshot(
        'v2',
        { 'order.shop.svc.cluster.local:50051': [{ pathPrefix: '/', clusterName: 'c1', weight: 100 }] },
        {
          c1: [
            { host: '10.20.0.1', port: 50051, weight: 1, healthy: true },
            { host: '10.20.0.2', port: 50051, weight: 1, healthy: true },
          ],
        },
      ));

      const seenUrls = [];
      let closedCount = 0;
      const mockExports = {
        createTripleTransport(opts) {
          return {
            async unary() {
              seenUrls.push({ baseUrl: opts.baseUrl, servername: opts.nodeOptions && opts.nodeOptions.servername });
              return { ok: true };
            },
            async stream() { return { ok: true }; },
            close() { closedCount++; },
          };
        },
      };
      const wrapped = wrapDubboNodeExports(mockExports, () => agent);
      const transport = wrapped.createTripleTransport({
        baseUrl: 'https://order.shop.svc.cluster.local:50051',
      });
      transport.unary({ typeName: 'org.apache.dubbo.OrderService' }, { name: 'Create' });
      transport.unary({ typeName: 'org.apache.dubbo.OrderService' }, { name: 'Create' });
      transport.close();

      assert.equal(seenUrls.length, 2);
      const uniqueHosts = new Set(seenUrls.map((x) => x.baseUrl));
      assert.equal(uniqueHosts.size, 2, 'expected round-robin across both EDS endpoints');
      for (const item of seenUrls) {
        assert.equal(item.servername, 'order.shop.svc.cluster.local');
      }
      assert.ok(closedCount >= 2, 'expected close() to close all cached transports');
    } finally {
      agent.close();
    }

    // Verify real ESM `import { createTripleTransport } from '@apachedubbo/dubbo-node'`
    // via preload.js (which registers esm_loader.mjs via Module.register).
    const pkgDir = path.join(dir, 'node_modules', '@apachedubbo', 'dubbo-node');
    fs.mkdirSync(pkgDir, { recursive: true });
    fs.writeFileSync(path.join(pkgDir, 'package.json'), JSON.stringify({
      name: '@apachedubbo/dubbo-node',
      type: 'module',
      exports: './index.mjs',
    }));
    fs.writeFileSync(path.join(pkgDir, 'index.mjs'), `
export function createTripleTransport(opts) {
  return { opts };
}
export function createGrpcTransport(opts) {
  return { opts };
}
export const helperValue = 'preserved-export';
`);
    const appFile = path.join(dir, 'app.mjs');
    fs.writeFileSync(appFile, `
import { createTripleTransport, helperValue } from '@apachedubbo/dubbo-node';
const agent = globalThis.__DUBBO_SDK_AGENT__;
agent.xdsClient.updateSnapshot(new (agent.xdsClient.snapshot.constructor)(
  'v1',
  { 'order.shop.svc.cluster.local:50051': [{ pathPrefix: '/', clusterName: 'c1', weight: 100 }] },
  { c1: [{ host: '10.99.0.7', port: 50051, weight: 1, healthy: true }] },
));
const res = createTripleTransport({ baseUrl: 'https://order.shop.svc.cluster.local:50051' });
console.log(JSON.stringify({
  baseUrl: res.opts.baseUrl,
  servername: res.opts.nodeOptions?.servername,
  hasCa: Boolean(res.opts.nodeOptions?.ca),
  helperValue,
  caps: agent.getDetectedCapabilities(),
}));
agent.close();
`);
    const preloadPath = path.resolve(__dirname, '..', 'preload.js');
    const out = execFileSync(process.execPath, ['--require', preloadPath, appFile], {
      cwd: dir,
      env: {
        ...process.env,
        XDS_ADDRESS: '127.0.0.1:1',
        DUBBO_CERT_CHAIN: certPath,
        DUBBO_PRIVATE_KEY: keyPath,
        DUBBO_CA_ROOT_CERT: rootPath,
      },
      encoding: 'utf8',
    }).trim();
    const parsed = JSON.parse(out);
    assert.equal(parsed.baseUrl, 'https://10.99.0.7:50051');
    assert.equal(parsed.servername, 'order.shop.svc.cluster.local');
    assert.equal(parsed.hasCa, true);
    assert.equal(parsed.helperValue, 'preserved-export');
    assert.ok(parsed.caps.includes('dubbo-js-node'));

    // Also verify high-level createDubbo().createReference() xDS + SNI + mTLS wrapping.
    const mockAppExports = {
      createDubbo() {
        return {
          createReference(_svc, opts) {
            return { client: { opts } };
          },
          reference(svc, opts) {
            return this.createReference(svc, opts).client;
          },
        };
      },
    };
    const agent2 = DubboSdkAgent.startFailOpen({
      XDS_ADDRESS: 'dubbod.dubbo-system.svc:26012',
      DUBBO_CERT_CHAIN: certPath,
      DUBBO_PRIVATE_KEY: keyPath,
      DUBBO_CA_ROOT_CERT: rootPath,
    }, false);
    try {
      agent2.xdsClient.updateSnapshot(new XdsSnapshot(
        'v3',
        { 'order.shop.svc.cluster.local:50051': [{ pathPrefix: '/', clusterName: 'c1', weight: 100 }] },
        { c1: [{ host: '10.88.0.5', port: 50051, weight: 1, healthy: true }] },
      ));
      const wrappedApp = wrapDubboNodeExports(mockAppExports, () => agent2);
      const app = wrappedApp.createDubbo({});
      const client = app.reference({ typeName: 'OrderService' }, {
        target: { url: 'https://order.shop.svc.cluster.local:50051' },
      });
      assert.equal(client.opts.target.url, 'https://10.88.0.5:50051');
      assert.equal(client.opts.connection.tls.servername, 'order.shop.svc.cluster.local');
      assert.ok(client.opts.connection.tls.ca);
      assert.ok(client.opts.connection.tls.cert);
      assert.ok(client.opts.connection.tls.key);
    } finally {
      agent2.close();
    }
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});
