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

const TARGET_TRANSPORT_FNS = [
  'createTripleTransport',
  'createGrpcTransport',
  'createHttpTransport',
  'createGrpcWebTransport',
  'createDubboTransport',
];

/**
 * Resolves a Dubbo-js transport option's baseUrl through the active xDS snapshot,
 * preserves TLS SNI (servername) when rewriting a hostname to an endpoint IP,
 * and injects workload mTLS credentials (ca/cert/key) into nodeOptions when present.
 */
function enhanceTransportOptions(options, agentProvider, methodPath = '/') {
  if (!options || typeof options !== 'object') {
    return options;
  }
  const agent = typeof agentProvider === 'function' ? agentProvider() : agentProvider;
  if (!agent) {
    return options;
  }

  const next = { ...options };
  let originalHostname = null;
  let rewrittenHost = false;

  if (typeof next.baseUrl === 'string' && next.baseUrl) {
    try {
      const parsed = new URL(next.baseUrl);
      originalHostname = parsed.hostname;
      const domain = parsed.port ? `${parsed.hostname}:${parsed.port}` : parsed.hostname;
      const lookupPath = methodPath && methodPath !== '/' ? methodPath : (parsed.pathname || '/');
      const ep =
        agent.resolveEndpoint(domain, lookupPath) ||
        agent.resolveEndpoint(parsed.hostname, lookupPath);
      if (ep && ep.host && ep.port) {
        const rewritten = new URL(parsed.toString());
        rewritten.hostname = ep.host;
        rewritten.port = String(ep.port);
        next.baseUrl = rewritten.toString().replace(/\/+$/, '');
        rewrittenHost = ep.host !== originalHostname;
      }
    } catch (_) {
      // Fail-open on non-standard baseUrl strings.
    }
  }

  const isHttps = typeof next.baseUrl === 'string' && next.baseUrl.startsWith('https://');
  const tlsOpts = typeof agent.getTlsOptions === 'function' ? agent.getTlsOptions() : null;
  if (isHttps && (tlsOpts || rewrittenHost)) {
    const existingNodeOpts =
      next.nodeOptions && typeof next.nodeOptions === 'object' ? { ...next.nodeOptions } : {};
    if (rewrittenHost && originalHostname && !existingNodeOpts.servername) {
      existingNodeOpts.servername = originalHostname;
    }
    if (tlsOpts) {
      if (!existingNodeOpts.ca && tlsOpts.ca) existingNodeOpts.ca = tlsOpts.ca;
      if (!existingNodeOpts.cert && tlsOpts.cert) existingNodeOpts.cert = tlsOpts.cert;
      if (!existingNodeOpts.key && tlsOpts.key) existingNodeOpts.key = tlsOpts.key;
    }
    next.nodeOptions = existingNodeOpts;
  }

  return next;
}

function deriveMethodPath(service, method) {
  if (service && typeof service.typeName === 'string' && method && typeof method.name === 'string') {
    return `/${service.typeName}/${method.name}`;
  }
  return '/';
}

function getCertGeneration(agent) {
  if (agent && agent.certManager && typeof agent.certManager.reloadCount === 'number') {
    return agent.certManager.reloadCount;
  }
  return 0;
}

function wrapTransportFactory(orig, agentProvider) {
  const wrapped = function dubboSdkWrappedTransport(options, ...rest) {
    const enhanced = enhanceTransportOptions(options, agentProvider, '/');
    const initial = orig.call(this, enhanced, ...rest);

    if (
      !initial ||
      typeof initial !== 'object' ||
      (typeof initial.unary !== 'function' && typeof initial.stream !== 'function')
    ) {
      return initial;
    }

    const agentAtCreate = typeof agentProvider === 'function' ? agentProvider() : agentProvider;
    const pool = new Map();
    const initialKey = `${enhanced && enhanced.baseUrl ? enhanced.baseUrl : ''}|${getCertGeneration(agentAtCreate)}`;
    pool.set(initialKey, initial);

    const resolveTransport = (service, method) => {
      const agent = typeof agentProvider === 'function' ? agentProvider() : agentProvider;
      if (!agent) {
        return initial;
      }
      const methodPath = deriveMethodPath(service, method);
      const nextOpts = enhanceTransportOptions(options, agent, methodPath);
      const key = `${nextOpts && nextOpts.baseUrl ? nextOpts.baseUrl : ''}|${getCertGeneration(agent)}`;
      let target = pool.get(key);
      if (!target) {
        target = orig.call(this, nextOpts, ...rest);
        if (pool.size >= 64) {
          const oldestKey = pool.keys().next().value;
          const oldest = pool.get(oldestKey);
          pool.delete(oldestKey);
          if (oldest && typeof oldest.close === 'function') {
            try {
              oldest.close();
            } catch (_) {
              // Fail-open close.
            }
          }
        }
        pool.set(key, target);
      }
      return target;
    };

    const proxyTransport = {
      ...initial,
      unary(service, method, ...callArgs) {
        const target = resolveTransport(service, method);
        return target.unary(service, method, ...callArgs);
      },
      stream(service, method, ...callArgs) {
        const target = resolveTransport(service, method);
        return target.stream(service, method, ...callArgs);
      },
      close() {
        const closers = [];
        for (const t of pool.values()) {
          if (t && typeof t.close === 'function') {
            try {
              closers.push(t.close());
            } catch (_) {
              // Fail-open close.
            }
          }
        }
        pool.clear();
        return closers.length > 0 ? closers[0] : undefined;
      },
    };
    return proxyTransport;
  };
  wrapped[WRAPPED_SYMBOL] = true;
  return wrapped;
}

/**
 * Enhances high-level @apachedubbo/dubbo-node createDubbo().createReference(service, options)
 * options by resolving target.url entries through xDS and injecting workload mTLS into
 * connection.tls while preserving TLS SNI (servername).
 */
function enhanceReferenceOptions(options, agentProvider) {
  if (!options || typeof options !== 'object') {
    return options;
  }
  const agent = typeof agentProvider === 'function' ? agentProvider() : agentProvider;
  if (!agent) {
    return options;
  }

  const next = { ...options };
  let primaryOriginalHost = null;
  let hasHttps = false;

  const rewriteSingleUrl = (rawUrl) => {
    if (typeof rawUrl !== 'string' || !rawUrl) {
      return rawUrl;
    }
    try {
      const parsed = new URL(rawUrl);
      if (parsed.protocol === 'https:') {
        hasHttps = true;
      }
      const domain = parsed.port ? `${parsed.hostname}:${parsed.port}` : parsed.hostname;
      const ep =
        agent.resolveEndpoint(domain, parsed.pathname || '/') ||
        agent.resolveEndpoint(parsed.hostname, parsed.pathname || '/');
      if (ep && ep.host && ep.port) {
        if (!primaryOriginalHost && ep.host !== parsed.hostname) {
          primaryOriginalHost = parsed.hostname;
        }
        const rewritten = new URL(parsed.toString());
        rewritten.hostname = ep.host;
        rewritten.port = String(ep.port);
        return rewritten.toString().replace(/\/+$/, '');
      }
    } catch (_) {
      // Fail-open on non-standard URLs.
    }
    return rawUrl;
  };

  if (next.target && typeof next.target === 'object' && next.target.url !== undefined) {
    const nextTarget = { ...next.target };
    if (typeof nextTarget.url === 'string') {
      nextTarget.url = rewriteSingleUrl(nextTarget.url);
    } else if (Array.isArray(nextTarget.url)) {
      nextTarget.url = nextTarget.url.map(rewriteSingleUrl);
    }
    next.target = nextTarget;
  }

  const tlsOpts = typeof agent.getTlsOptions === 'function' ? agent.getTlsOptions() : null;
  if (hasHttps && (tlsOpts || primaryOriginalHost)) {
    const conn = next.connection && typeof next.connection === 'object' ? { ...next.connection } : {};
    const tls = conn.tls && typeof conn.tls === 'object' ? { ...conn.tls } : {};
    if (primaryOriginalHost && !tls.servername) {
      tls.servername = primaryOriginalHost;
    }
    if (tlsOpts) {
      if (!tls.ca && tlsOpts.ca) tls.ca = tlsOpts.ca;
      if (!tls.cert && tlsOpts.cert) tls.cert = tlsOpts.cert;
      if (!tls.key && tlsOpts.key) tls.key = tlsOpts.key;
    }
    conn.tls = tls;
    next.connection = conn;
  }

  return next;
}

function wrapCreateDubbo(orig, agentProvider) {
  const wrapped = function dubboSdkWrappedCreateDubbo(options, ...rest) {
    const app = orig.call(this, options, ...rest);
    if (!app || typeof app !== 'object') {
      return app;
    }
    if (typeof app.createReference === 'function' && !app.createReference[WRAPPED_SYMBOL]) {
      const origCreateRef = app.createReference.bind(app);
      const wrappedCreateRef = function dubboSdkWrappedCreateReference(service, refOpts, ...more) {
        const enhanced = enhanceReferenceOptions(refOpts, agentProvider);
        return origCreateRef(service, enhanced, ...more);
      };
      wrappedCreateRef[WRAPPED_SYMBOL] = true;
      app.createReference = wrappedCreateRef;
    }
    return app;
  };
  wrapped[WRAPPED_SYMBOL] = true;
  return wrapped;
}

/**
 * Wraps @apachedubbo/dubbo-node exports (`createTripleTransport`, `createGrpcTransport`,
 * `createHttpTransport`, `createGrpcWebTransport`, `createDubboTransport`, `createDubbo`)
 * in a fail-open, idempotent manner so outbound Triple calls transparently use
 * dynamic per-request xDS routing, TLS SNI preservation, and hot-reloading mTLS credentials.
 */
function wrapDubboNodeExports(exportsObj, agentProvider) {
  if (!exportsObj || (typeof exportsObj !== 'object' && typeof exportsObj !== 'function')) {
    return exportsObj;
  }

  let canMutate = true;
  const wrappedFns = Object.create(null);

  for (const fnName of TARGET_TRANSPORT_FNS) {
    const orig = exportsObj[fnName];
    if (typeof orig !== 'function') {
      continue;
    }
    if (orig[WRAPPED_SYMBOL]) {
      wrappedFns[fnName] = orig;
      continue;
    }
    const wrapped = wrapTransportFactory(orig, agentProvider);
    wrappedFns[fnName] = wrapped;
    if (canMutate) {
      try {
        exportsObj[fnName] = wrapped;
      } catch (_) {
        canMutate = false;
      }
    }
  }

  if (typeof exportsObj.createDubbo === 'function') {
    const origCreateDubbo = exportsObj.createDubbo;
    const wrappedDubbo = origCreateDubbo[WRAPPED_SYMBOL]
      ? origCreateDubbo
      : wrapCreateDubbo(origCreateDubbo, agentProvider);
    wrappedFns.createDubbo = wrappedDubbo;
    if (canMutate) {
      try {
        exportsObj.createDubbo = wrappedDubbo;
      } catch (_) {
        canMutate = false;
      }
    }
  }

  if (!canMutate) {
    return new Proxy(exportsObj, {
      get(target, prop, receiver) {
        if (Object.prototype.hasOwnProperty.call(wrappedFns, prop)) {
          return wrappedFns[prop];
        }
        return Reflect.get(target, prop, receiver);
      },
    });
  }
  return exportsObj;
}

module.exports = {
  TARGET_TRANSPORT_FNS,
  enhanceTransportOptions,
  enhanceReferenceOptions,
  wrapDubboNodeExports,
};
