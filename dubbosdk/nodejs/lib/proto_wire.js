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

const ADS_PATH = '/service.discovery.v1.AggregatedDiscoveryService/StreamAggregatedResources';
const TYPE_LISTENER = 'type.googleapis.com/listener.v1.Listener';
const TYPE_ROUTE = 'type.googleapis.com/route.v1.RouteConfiguration';
const TYPE_CLUSTER = 'type.googleapis.com/cluster.v1.Cluster';
const TYPE_ENDPOINT = 'type.googleapis.com/endpoint.v1.ClusterLoadAssignment';
const TYPE_HCM = 'type.googleapis.com/extensions.filters.network.http_connection_manager.v1.HttpConnectionManager';

function encodeVarint(val) {
  let n = BigInt(val);
  if (n < 0n) {
    n = BigInt.asUintN(64, n);
  }
  const bytes = [];
  do {
    let b = Number(n & 0x7fn);
    n >>= 7n;
    if (n > 0n) b |= 0x80;
    bytes.push(b);
  } while (n > 0n);
  return Buffer.from(bytes);
}

function decodeVarint(buf, offset) {
  let result = 0n;
  let shift = 0n;
  let pos = offset;
  while (pos < buf.length) {
    const b = buf[pos++];
    result |= BigInt(b & 0x7f) << shift;
    if ((b & 0x80) === 0) {
      return { value: Number(result), offset: pos };
    }
    shift += 7n;
    if (shift > 64n) throw new Error('protobuf varint overflow');
  }
  throw new Error('truncated protobuf varint');
}

function fieldTag(fieldNum, wireType) {
  return encodeVarint((fieldNum << 3) | wireType);
}

function encodeString(fieldNum, str) {
  if (!str) return Buffer.alloc(0);
  const data = Buffer.from(String(str), 'utf8');
  return Buffer.concat([fieldTag(fieldNum, 2), encodeVarint(data.length), data]);
}

function encodeBytes(fieldNum, data) {
  if (!data || data.length === 0) return Buffer.alloc(0);
  return Buffer.concat([fieldTag(fieldNum, 2), encodeVarint(data.length), data]);
}

function encodeUint32(fieldNum, val) {
  if (!val) return Buffer.alloc(0);
  return Buffer.concat([fieldTag(fieldNum, 0), encodeVarint(val)]);
}

function decodeFields(buf) {
  const fields = [];
  let pos = 0;
  while (pos < buf.length) {
    const tag = decodeVarint(buf, pos);
    pos = tag.offset;
    const fieldNum = tag.value >>> 3;
    const wireType = tag.value & 0x7;
    if (wireType === 0) {
      const v = decodeVarint(buf, pos);
      pos = v.offset;
      fields.push({ fieldNum, wireType, value: v.value });
    } else if (wireType === 1) {
      fields.push({ fieldNum, wireType, value: buf.subarray(pos, pos + 8) });
      pos += 8;
    } else if (wireType === 2) {
      const len = decodeVarint(buf, pos);
      pos = len.offset;
      const slice = buf.subarray(pos, pos + len.value);
      pos += len.value;
      fields.push({ fieldNum, wireType, value: slice });
    } else if (wireType === 5) {
      fields.push({ fieldNum, wireType, value: buf.subarray(pos, pos + 4) });
      pos += 4;
    } else {
      throw new Error(`unsupported protobuf wire type ${wireType}`);
    }
  }
  return fields;
}

function encodeStruct(map) {
  const parts = [];
  for (const [k, v] of Object.entries(map || {})) {
    const valMsg = encodeString(3, String(v)); // google.protobuf.Value.string_value = 3
    const entry = Buffer.concat([encodeString(1, k), encodeBytes(2, valMsg)]);
    parts.push(encodeBytes(1, entry));
  }
  return Buffer.concat(parts);
}

function encodeNode(nodeId, metadata) {
  return Buffer.concat([
    encodeString(1, nodeId),
    encodeBytes(3, encodeStruct(metadata)),
  ]);
}

function encodeDiscoveryRequest({ versionInfo, nodeId, namespace, resourceNames, typeUrl, responseNonce, errorMessage }) {
  const parts = [];
  if (versionInfo) parts.push(encodeString(1, versionInfo));
  if (nodeId) {
    parts.push(encodeBytes(2, encodeNode(nodeId, { GENERATOR: 'triple', NAMESPACE: namespace || 'default' })));
  }
  for (const name of resourceNames || []) {
    parts.push(encodeString(3, name));
  }
  if (typeUrl) parts.push(encodeString(4, typeUrl));
  if (responseNonce) parts.push(encodeString(5, responseNonce));
  if (errorMessage) {
    const status = Buffer.concat([encodeUint32(1, 3), encodeString(2, errorMessage)]);
    parts.push(encodeBytes(6, status));
  }
  return Buffer.concat(parts);
}

function encodeAny(typeUrl, valueBuf) {
  return Buffer.concat([encodeString(1, typeUrl), encodeBytes(2, valueBuf)]);
}

function encodeDiscoveryResponse({ versionInfo, resources, typeUrl, nonce }) {
  const parts = [];
  if (versionInfo) parts.push(encodeString(1, versionInfo));
  for (const res of resources || []) {
    parts.push(encodeBytes(2, encodeAny(res.typeUrl, res.value)));
  }
  if (typeUrl) parts.push(encodeString(4, typeUrl));
  if (nonce) parts.push(encodeString(5, nonce));
  return Buffer.concat(parts);
}

function decodeDiscoveryResponse(buf) {
  const out = { versionInfo: '', resources: [], typeUrl: '', nonce: '' };
  for (const f of decodeFields(buf)) {
    if (f.fieldNum === 1 && f.wireType === 2) out.versionInfo = f.value.toString('utf8');
    else if (f.fieldNum === 2 && f.wireType === 2) out.resources.push(decodeAny(f.value));
    else if (f.fieldNum === 4 && f.wireType === 2) out.typeUrl = f.value.toString('utf8');
    else if (f.fieldNum === 5 && f.wireType === 2) out.nonce = f.value.toString('utf8');
  }
  return out;
}

function decodeAny(buf) {
  const out = { typeUrl: '', value: Buffer.alloc(0) };
  for (const f of decodeFields(buf)) {
    if (f.fieldNum === 1 && f.wireType === 2) out.typeUrl = f.value.toString('utf8');
    else if (f.fieldNum === 2 && f.wireType === 2) out.value = f.value;
  }
  return out;
}

function decodeUInt32Value(buf) {
  for (const f of decodeFields(buf)) {
    if (f.fieldNum === 1 && f.wireType === 0) return f.value;
  }
  return 0;
}

function decodeListener(buf) {
  const out = { name: '', rdsNames: [], inlineRoutes: [] };
  for (const f of decodeFields(buf)) {
    if (f.fieldNum === 1 && f.wireType === 2) {
      out.name = f.value.toString('utf8');
    } else if (f.fieldNum === 19 && f.wireType === 2) {
      for (const af of decodeFields(f.value)) {
        if (af.fieldNum === 1 && af.wireType === 2) {
          const hcmAny = decodeAny(af.value);
          if (hcmAny.value.length > 0) {
            for (const hf of decodeFields(hcmAny.value)) {
              if (hf.fieldNum === 3 && hf.wireType === 2) {
                for (const rf of decodeFields(hf.value)) {
                  if (rf.fieldNum === 2 && rf.wireType === 2) {
                    out.rdsNames.push(rf.value.toString('utf8'));
                  }
                }
              } else if (hf.fieldNum === 4 && hf.wireType === 2) {
                out.inlineRoutes.push(decodeRouteConfiguration(hf.value));
              }
            }
          }
        }
      }
    }
  }
  return out;
}

function decodeRouteConfiguration(buf) {
  const routesByDomain = {};
  for (const f of decodeFields(buf)) {
    if (f.fieldNum === 2 && f.wireType === 2) {
      const domains = [];
      const rules = [];
      for (const vf of decodeFields(f.value)) {
        if (vf.fieldNum === 2 && vf.wireType === 2) {
          domains.push(vf.value.toString('utf8'));
        } else if (vf.fieldNum === 3 && vf.wireType === 2) {
          let prefix = '/';
          const routeRules = [];
          for (const rf of decodeFields(vf.value)) {
            if (rf.fieldNum === 2 && rf.wireType === 2) {
              for (const mf of decodeFields(rf.value)) {
                if ((mf.fieldNum === 1 || mf.fieldNum === 2) && mf.wireType === 2) {
                  prefix = mf.value.toString('utf8') || '/';
                }
              }
            } else if (rf.fieldNum === 3 && rf.wireType === 2) {
              for (const af of decodeFields(rf.value)) {
                if (af.fieldNum === 1 && af.wireType === 2) {
                  routeRules.push({ clusterName: af.value.toString('utf8'), weight: 100 });
                } else if (af.fieldNum === 3 && af.wireType === 2) {
                  for (const wf of decodeFields(af.value)) {
                    if (wf.fieldNum === 1 && wf.wireType === 2) {
                      let cname = '';
                      let weight = 1;
                      for (const cwf of decodeFields(wf.value)) {
                        if (cwf.fieldNum === 1 && cwf.wireType === 2) cname = cwf.value.toString('utf8');
                        else if (cwf.fieldNum === 2 && cwf.wireType === 2) weight = decodeUInt32Value(cwf.value) || 1;
                      }
                      if (cname) routeRules.push({ clusterName: cname, weight });
                    }
                  }
                }
              }
            }
          }
          for (const rr of routeRules) {
            if (rr.clusterName) {
              rules.push({ pathPrefix: prefix, clusterName: rr.clusterName, weight: rr.weight });
            }
          }
        }
      }
      for (const domain of domains) {
        if (!domain) continue;
        if (!routesByDomain[domain]) routesByDomain[domain] = [];
        routesByDomain[domain].push(...rules);
      }
    }
  }
  return routesByDomain;
}

function decodeCluster(buf) {
  let name = '';
  let edsServiceName = '';
  for (const f of decodeFields(buf)) {
    if (f.fieldNum === 1 && f.wireType === 2) name = f.value.toString('utf8');
    else if (f.fieldNum === 3 && f.wireType === 2) {
      for (const ef of decodeFields(f.value)) {
        if (ef.fieldNum === 2 && ef.wireType === 2) edsServiceName = ef.value.toString('utf8');
      }
    }
  }
  return { name, edsServiceName: edsServiceName || name };
}

function decodeClusterLoadAssignment(buf) {
  let clusterName = '';
  const endpoints = [];
  for (const f of decodeFields(buf)) {
    if (f.fieldNum === 1 && f.wireType === 2) {
      clusterName = f.value.toString('utf8');
    } else if (f.fieldNum === 2 && f.wireType === 2) {
      for (const lf of decodeFields(f.value)) {
        if (lf.fieldNum === 2 && lf.wireType === 2) {
          let host = '';
          let port = 0;
          let healthStatus = 0;
          let weight = 1;
          for (const lbf of decodeFields(lf.value)) {
            if (lbf.fieldNum === 1 && lbf.wireType === 2) {
              for (const epf of decodeFields(lbf.value)) {
                if (epf.fieldNum === 1 && epf.wireType === 2) {
                  for (const af of decodeFields(epf.value)) {
                    if (af.fieldNum === 1 && af.wireType === 2) {
                      for (const saf of decodeFields(af.value)) {
                        if (saf.fieldNum === 2 && saf.wireType === 2) host = saf.value.toString('utf8');
                        else if (saf.fieldNum === 3 && saf.wireType === 0) port = saf.value;
                      }
                    }
                  }
                }
              }
            } else if (lbf.fieldNum === 2 && lbf.wireType === 0) {
              healthStatus = lbf.value;
            } else if (lbf.fieldNum === 4 && lbf.wireType === 2) {
              weight = decodeUInt32Value(lbf.value) || 1;
            }
          }
          if (host && port > 0) {
            endpoints.push({
              host,
              port,
              weight,
              healthy: healthStatus === 0 || healthStatus === 1,
            });
          }
        }
      }
    }
  }
  return { clusterName, endpoints };
}

function frameGrpcMessage(payload) {
  const frame = Buffer.alloc(5 + payload.length);
  frame[0] = 0; // uncompressed
  frame.writeUInt32BE(payload.length, 1);
  payload.copy(frame, 5);
  return frame;
}

class GrpcFrameDecoder {
  constructor() {
    this._buf = Buffer.alloc(0);
  }

  push(chunk) {
    this._buf = Buffer.concat([this._buf, chunk]);
    const messages = [];
    while (this._buf.length >= 5) {
      const len = this._buf.readUInt32BE(1);
      if (this._buf.length < 5 + len) break;
      messages.push(this._buf.subarray(5, 5 + len));
      this._buf = this._buf.subarray(5 + len);
    }
    return messages;
  }
}

module.exports = {
  ADS_PATH,
  TYPE_LISTENER,
  TYPE_ROUTE,
  TYPE_CLUSTER,
  TYPE_ENDPOINT,
  TYPE_HCM,
  encodeString,
  encodeBytes,
  encodeUint32,
  encodeAny,
  encodeDiscoveryRequest,
  encodeDiscoveryResponse,
  decodeDiscoveryResponse,
  decodeListener,
  decodeRouteConfiguration,
  decodeCluster,
  decodeClusterLoadAssignment,
  frameGrpcMessage,
  GrpcFrameDecoder,
};
