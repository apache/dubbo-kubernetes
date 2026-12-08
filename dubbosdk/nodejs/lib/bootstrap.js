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

const fs = require('node:fs');

const DEFAULT_XDS_ADDRESS = 'dubbod.dubbo-system.svc:26012';
const DEFAULT_BOOTSTRAP_PATH = '/etc/dubbo/proxy/triple-bootstrap.json';
const DEFAULT_CERT_DIR = '/etc/dubbo/proxy';

function firstNonBlank(...vals) {
  for (const v of vals) {
    if (typeof v === 'string' && v.trim() !== '') {
      return v.trim();
    }
  }
  return '';
}

function loadBootstrapConfig(env = process.env) {
  const cfg = {
    xdsServerUri: '',
    nodeId: '',
    trustDomain: 'cluster.local',
    namespace: 'default',
    certChainPath: `${DEFAULT_CERT_DIR}/cert-chain.pem`,
    privateKeyPath: `${DEFAULT_CERT_DIR}/key.pem`,
    rootCertPath: `${DEFAULT_CERT_DIR}/root-cert.pem`,
    tlsEnabled: true,
  };

  const bootstrapPath = firstNonBlank(
    env.DUBBO_SDK_AGENT_BOOTSTRAP,
    env.TRIPLE_XDS_BOOTSTRAP,
    DEFAULT_BOOTSTRAP_PATH
  );

  if (bootstrapPath && fs.existsSync(bootstrapPath) && fs.statSync(bootstrapPath).isFile()) {
    const raw = JSON.parse(fs.readFileSync(bootstrapPath, 'utf8'));
    if (Array.isArray(raw.xds_servers) && raw.xds_servers.length > 0) {
      const srv = raw.xds_servers[0];
      if (srv && typeof srv.server_uri === 'string' && srv.server_uri.trim()) {
        cfg.xdsServerUri = srv.server_uri.trim();
      }
      if (srv && Array.isArray(srv.channel_creds) && srv.channel_creds.length > 0) {
        const cred = srv.channel_creds[0];
        if (cred && typeof cred.type === 'string') {
          cfg.tlsEnabled = cred.type.toLowerCase() !== 'insecure';
        }
        if (cred && cred.config) {
          applyCertConfig(cfg, cred.config);
        }
      }
    }
    if (raw.node && typeof raw.node.id === 'string' && raw.node.id.trim()) {
      cfg.nodeId = raw.node.id.trim();
    }
    if (raw.certificate_providers && raw.certificate_providers.default && raw.certificate_providers.default.config) {
      applyCertConfig(cfg, raw.certificate_providers.default.config);
    }
  }

  cfg.xdsServerUri = firstNonBlank(cfg.xdsServerUri, env.XDS_ADDRESS, DEFAULT_XDS_ADDRESS);
  cfg.trustDomain = firstNonBlank(env.TRUST_DOMAIN, env.DUBBO_META_MESH_ID, cfg.trustDomain);
  cfg.namespace = firstNonBlank(env.POD_NAMESPACE, cfg.namespace);
  if (!cfg.nodeId) {
    const ip = firstNonBlank(env.INSTANCE_IP, '127.0.0.1');
    cfg.nodeId = `inherent~${ip}~dubbo-app.${cfg.namespace}~${cfg.namespace}.svc.${cfg.trustDomain}`;
  }

  cfg.certChainPath = firstNonBlank(env.DUBBO_CERT_CHAIN, cfg.certChainPath);
  cfg.privateKeyPath = firstNonBlank(env.DUBBO_PRIVATE_KEY, cfg.privateKeyPath);
  cfg.rootCertPath = firstNonBlank(env.DUBBO_CA_ROOT_CERT, cfg.rootCertPath);

  return Object.freeze(cfg);
}

function applyCertConfig(cfg, certCfg) {
  if (typeof certCfg.certificate_file === 'string' && certCfg.certificate_file.trim()) {
    cfg.certChainPath = certCfg.certificate_file.trim();
  }
  if (typeof certCfg.private_key_file === 'string' && certCfg.private_key_file.trim()) {
    cfg.privateKeyPath = certCfg.private_key_file.trim();
  }
  if (typeof certCfg.ca_certificate_file === 'string' && certCfg.ca_certificate_file.trim()) {
    cfg.rootCertPath = certCfg.ca_certificate_file.trim();
  }
}

module.exports = {
  DEFAULT_XDS_ADDRESS,
  DEFAULT_BOOTSTRAP_PATH,
  DEFAULT_CERT_DIR,
  loadBootstrapConfig,
};
