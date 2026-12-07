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

const crypto = require('node:crypto');
const fs = require('node:fs');
const tls = require('node:tls');

class CertificateManager {
  constructor(certChainPath, privateKeyPath, rootCertPath) {
    this.certChainPath = certChainPath;
    this.privateKeyPath = privateKeyPath;
    this.rootCertPath = rootCertPath;
    this.lastFingerprint = '';
    this.reloadCount = 0;
    this.materials = null;
    this.secureContext = null;
    this.timer = null;
    this.reload();
  }

  reload() {
    const cert = fs.readFileSync(this.certChainPath);
    const key = fs.readFileSync(this.privateKeyPath);
    const ca = fs.readFileSync(this.rootCertPath);
    const fp = fingerprint(cert, key, ca);
    this._apply(cert, key, ca, fp);
  }

  reloadIfChanged() {
    const cert = fs.readFileSync(this.certChainPath);
    const key = fs.readFileSync(this.privateKeyPath);
    const ca = fs.readFileSync(this.rootCertPath);
    const fp = fingerprint(cert, key, ca);
    if (fp === this.lastFingerprint) {
      return false;
    }
    this._apply(cert, key, ca, fp);
    return true;
  }

  _apply(cert, key, ca, fp) {
    const ctx = tls.createSecureContext({ cert, key, ca });
    this.materials = { cert, key, ca };
    this.secureContext = ctx;
    this.lastFingerprint = fp;
    this.reloadCount += 1;
  }

  startAutoReload(intervalMs = 60000) {
    if (intervalMs <= 0 || this.timer) {
      return;
    }
    this.timer = setInterval(() => {
      try {
        this.reloadIfChanged();
      } catch {
        // Keep last valid certificate material during atomic rotation races.
      }
    }, intervalMs);
    this.timer.unref();
  }

  getTlsOptions() {
    return {
      cert: this.materials.cert,
      key: this.materials.key,
      ca: this.materials.ca,
      secureContext: this.secureContext,
    };
  }

  close() {
    if (this.timer) {
      clearInterval(this.timer);
      this.timer = null;
    }
  }
}

function fingerprint(cert, key, ca) {
  const hash = crypto.createHash('sha256');
  hash.update(cert);
  hash.update(Buffer.from([0]));
  hash.update(key);
  hash.update(Buffer.from([0]));
  hash.update(ca);
  return hash.digest('hex');
}

module.exports = { CertificateManager };
