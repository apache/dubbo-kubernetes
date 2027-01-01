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

const Module = require('node:module');
const path = require('node:path');
const { pathToFileURL } = require('node:url');
const { wrapDubboNodeExports } = require('./dubbo_hook');

let esmLoaderRegistered = false;

const TARGET_CAPABILITIES = [
  ['@apachedubbo/dubbo/protocol-triple', 'dubbo-js-triple'],
  ['@apachedubbo/dubbo-node', 'dubbo-js-node'],
  ['@apachedubbo/dubbo-express', 'dubbo-js-express'],
  ['@apachedubbo/dubbo-fastify', 'dubbo-js-fastify'],
  ['@apachedubbo/dubbo-next', 'dubbo-js-next'],
  ['@apachedubbo/dubbo-web', 'dubbo-js-web'],
  ['@apachedubbo/dubbo', 'dubbo-js-core'],
];

function classifyTarget(request) {
  if (typeof request !== 'string' || !request) {
    return null;
  }
  const normalized = request.replace(/\\/g, '/');
  for (const [prefix, capability] of TARGET_CAPABILITIES) {
    if (normalized === prefix || normalized.startsWith(`${prefix}/`)) {
      return capability;
    }
  }
  return null;
}

class SdkDetector {
  constructor() {
    this.observedModules = new Set();
    this.detectedCapabilities = new Set();
    this._originalLoad = null;
    this._installed = false;
  }

  observe(request) {
    const capability = classifyTarget(request);
    if (!capability) {
      return null;
    }
    this.observedModules.add(request);
    this.detectedCapabilities.add(capability);
    return capability;
  }

  install() {
    if (this._installed) {
      return;
    }
    const self = this;
    this._originalLoad = Module._load;
    Module._load = function dubboSdkDetectorLoad(request, parent, isMain) {
      let capability = null;
      try {
        capability = self.observe(request);
      } catch (_) {
        // Fail-open observation only.
      }
      const loaded = self._originalLoad.apply(this, arguments);
      if (capability === 'dubbo-js-node') {
        try {
          return wrapDubboNodeExports(loaded, () => globalThis.__DUBBO_SDK_AGENT__);
        } catch (_) {
          // Fail-open wrapping only.
        }
      }
      return loaded;
    };

    this._wrapExportsFn = function dubboSdkWrapExports(exportsObj, moduleName) {
      try {
        self.observe(moduleName || '@apachedubbo/dubbo-node');
      } catch (_) {
        // Fail-open observation.
      }
      try {
        return wrapDubboNodeExports(exportsObj, () => globalThis.__DUBBO_SDK_AGENT__);
      } catch (_) {
        return exportsObj;
      }
    };
    globalThis.__DUBBO_SDK_WRAP_EXPORTS__ = this._wrapExportsFn;

    if (
      !esmLoaderRegistered &&
      typeof Module.register === 'function' &&
      process.env.DUBBO_SDK_AGENT_DISABLE_ESM_HOOK !== 'true'
    ) {
      try {
        Module.register(pathToFileURL(path.join(__dirname, 'esm_loader.mjs')));
        esmLoaderRegistered = true;
      } catch (_) {
        // Fail-open on runtimes disallowing ESM customization hooks.
      }
    }

    this._installed = true;
  }

  uninstall() {
    if (!this._installed) {
      return;
    }
    if (this._originalLoad) {
      Module._load = this._originalLoad;
      this._originalLoad = null;
    }
    if (globalThis.__DUBBO_SDK_WRAP_EXPORTS__ === this._wrapExportsFn) {
      delete globalThis.__DUBBO_SDK_WRAP_EXPORTS__;
    }
    this._wrapExportsFn = null;
    this._installed = false;
  }

  getObservedModules() {
    return Array.from(this.observedModules);
  }

  getDetectedCapabilities() {
    return Array.from(this.detectedCapabilities);
  }
}

module.exports = { SdkDetector, classifyTarget };
