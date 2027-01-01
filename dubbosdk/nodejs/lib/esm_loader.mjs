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

const WRAPPED_QUERY = '?dubbo-sdk-wrapped';

export async function resolve(specifier, context, nextResolve) {
  if (
    specifier === '@apachedubbo/dubbo-node' &&
    (!context.parentURL || !context.parentURL.endsWith(WRAPPED_QUERY))
  ) {
    const resolved = await nextResolve(specifier, context);
    return {
      ...resolved,
      url: `${resolved.url}${WRAPPED_QUERY}`,
      shortCircuit: true,
    };
  }
  return nextResolve(specifier, context);
}

export async function load(url, context, nextLoad) {
  if (url.endsWith(WRAPPED_QUERY)) {
    const realUrl = url.slice(0, -WRAPPED_QUERY.length);
    const source = `
import * as __orig from ${JSON.stringify(realUrl)};
const __wrap = globalThis.__DUBBO_SDK_WRAP_EXPORTS__;
const __wrapped = typeof __wrap === 'function' ? __wrap(__orig, '@apachedubbo/dubbo-node') : __orig;
export * from ${JSON.stringify(realUrl)};
export const createTripleTransport = __wrapped.createTripleTransport;
export const createGrpcTransport = __wrapped.createGrpcTransport;
export const createHttpTransport = __wrapped.createHttpTransport;
export const createGrpcWebTransport = __wrapped.createGrpcWebTransport;
export const createDubboTransport = __wrapped.createDubboTransport;
export const createDubbo = __wrapped.createDubbo;
`;
    return {
      format: 'module',
      shortCircuit: true,
      source,
    };
  }
  return nextLoad(url, context);
}
