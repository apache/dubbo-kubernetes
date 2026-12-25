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
const { loadBootstrapConfig } = require('./bootstrap');
const { CertificateManager } = require('./cert_manager');
const { TripleXdsClient } = require('./xds_client');
const { SdkDetector } = require('./sdk_detector');

class DubboSdkAgent {
  constructor(config, certManager, xdsClient, sdkDetector) {
    this.config = config;
    this.certManager = certManager;
    this.xdsClient = xdsClient;
    this.sdkDetector = sdkDetector || new SdkDetector();
  }

  static startFailOpen(env = process.env, startBackgroundLoops = true) {
    try {
      const config = loadBootstrapConfig(env);
      const certManager = loadCertManagerIfPresent(config);
      const xdsClient = new TripleXdsClient(config, certManager);
      const sdkDetector = new SdkDetector();
      sdkDetector.install();

      if (startBackgroundLoops) {
        if (certManager) {
          certManager.startAutoReload(60000);
        }
        xdsClient.start(15000);
      }

      const agent = new DubboSdkAgent(config, certManager, xdsClient, sdkDetector);
      globalThis.__DUBBO_SDK_AGENT__ = agent;
      return agent;
    } catch (err) {
      process.stderr.write(`[dubbo-sdk-agent-nodejs] initialization failed (fail-open): ${err.message}\n`);
      return null;
    }
  }

  resolveEndpoint(serviceDomain, path = '/') {
    return this.xdsClient.resolveTarget(serviceDomain, path);
  }

  getTlsOptions() {
    return this.certManager ? this.certManager.getTlsOptions() : null;
  }

  getObservedModules() {
    return this.sdkDetector ? this.sdkDetector.getObservedModules() : [];
  }

  getDetectedCapabilities() {
    return this.sdkDetector ? this.sdkDetector.getDetectedCapabilities() : [];
  }

  close() {
    if (this.sdkDetector) {
      this.sdkDetector.uninstall();
    }
    this.xdsClient.close();
    if (this.certManager) {
      this.certManager.close();
    }
    if (globalThis.__DUBBO_SDK_AGENT__ === this) {
      delete globalThis.__DUBBO_SDK_AGENT__;
    }
  }
}

function loadCertManagerIfPresent(config) {
  const paths = [config.certChainPath, config.privateKeyPath, config.rootCertPath];
  if (!paths.every((p) => p && fs.existsSync(p) && fs.statSync(p).isFile())) {
    return null;
  }
  try {
    return new CertificateManager(config.certChainPath, config.privateKeyPath, config.rootCertPath);
  } catch (err) {
    process.stderr.write(`[dubbo-sdk-agent-nodejs] workload certificate load skipped: ${err.message}\n`);
    return null;
  }
}

module.exports = { DubboSdkAgent };
