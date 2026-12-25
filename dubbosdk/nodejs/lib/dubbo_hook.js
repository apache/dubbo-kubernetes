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

const WRAPPED_SYMBOL = Symbol.for('dubbo.sdk.agent.wrapped');

/**
 * Resolves a Dubbo-js transport option's baseUrl through the active xDS snapshot
 * and injects workload mTLS credentials (ca/cert/key) into nodeOptions when present.
 */
function enhanceTransportOptions(options, agentProvider) {
  if (!options || typeof options !== 'object') {
    return options;
  }
  const agent = typeof agentProvider === 'function' ? agentProvider() : agentProvider;
  if (!agent) {
    return options;
  }

  const next = { ...options };
  if (typeof next.baseUrl === 'string' && next.baseUrl) {
    try {
      const parsed = new URL(next.baseUrl);
      const domain = parsed.port ? `${parsed.hostname}:${parsed.port}` : parsed.hostname;
      const ep =
        agent.resolveEndpoint(domain, parsed.pathname || '/') ||
        agent.resolveEndpoint(parsed.hostname, parsed.pathname || '/');
      if (ep && ep.host && ep.port) {
        const rewritten = new URL(parsed.toString());
        rewritten.hostname = ep.host;
        rewritten.port = String(ep.port);
        next.baseUrl = rewritten.toString().replace(/\/+$/, '');
      }
    } catch (_) {
      // Fail-open on non-standard baseUrl strings.
    }
  }

  const tlsOpts = typeof agent.getTlsOptions === 'function' ? agent.getTlsOptions() : null;
  if (tlsOpts && typeof next.baseUrl === 'string' && next.baseUrl.startsWith('https://')) {
    const existingNodeOpts =
      next.nodeOptions && typeof next.nodeOptions === 'object' ? { ...next.nodeOptions } : {};
    if (!existingNodeOpts.ca && tlsOpts.ca) existingNodeOpts.ca = tlsOpts.ca;
    if (!existingNodeOpts.cert && tlsOpts.cert) existingNodeOpts.cert = tlsOpts.cert;
    if (!existingNodeOpts.key && tlsOpts.key) existingNodeOpts.key = tlsOpts.key;
    next.nodeOptions = existingNodeOpts;
  }
  return next;
}

/**
 * Wraps @apachedubbo/dubbo-node exports (`createDubboTransport`, `createHttpTransport`)
 * in a fail-open, idempotent manner so outbound Triple calls transparently use
 * xDS routing and mTLS credentials.
 */
function wrapDubboNodeExports(exportsObj, agentProvider) {
  if (!exportsObj || (typeof exportsObj !== 'object' && typeof exportsObj !== 'function')) {
    return exportsObj;
  }
  const targetFns = ['createDubboTransport', 'createHttpTransport'];
  let wrappedAny = false;
  for (const fnName of targetFns) {
    const orig = exportsObj[fnName];
    if (typeof orig !== 'function' || orig[WRAPPED_SYMBOL]) {
      continue;
    }
    const wrapped = function dubboSdkWrappedTransport(options, ...rest) {
      const enhanced = enhanceTransportOptions(options, agentProvider);
      return orig.call(this, enhanced, ...rest);
    };
    wrapped[WRAPPED_SYMBOL] = true;
    try {
      exportsObj[fnName] = wrapped;
      wrappedAny = true;
    } catch (_) {
      // Handle frozen ESM namespace objects gracefully by returning a shallow proxy.
      if (!wrappedAny) {
        return new Proxy(exportsObj, {
          get(target, prop, receiver) {
            if (targetFns.includes(prop) && typeof target[prop] === 'function') {
              return function dubboSdkProxyTransport(options, ...rest) {
                return target[prop].call(target, enhanceTransportOptions(options, agentProvider), ...rest);
              };
            }
            return Reflect.get(target, prop, receiver);
          },
        });
      }
    }
  }
  return exportsObj;
}

module.exports = { enhanceTransportOptions, wrapDubboNodeExports };
