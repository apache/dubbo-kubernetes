# Licensed to the Apache Software Foundation (ASF) under one or more
# contributor license agreements.  See the NOTICE file distributed with
# this work for additional information regarding copyright ownership.
# The ASF licenses this file to You under the Apache License, Version 2.0
# (the "License"); you may not use this file except in compliance with
# the License.  You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Zero-dependency Protobuf wire codec and RFC 7540 HTTP/2 gRPC ADS client."""

from __future__ import annotations

import socket
import ssl
import struct
from typing import Any, Dict, List, Optional, Sequence, Tuple

ADS_PATH = "/service.discovery.v1.AggregatedDiscoveryService/StreamAggregatedResources"
TYPE_LISTENER = "type.googleapis.com/listener.v1.Listener"
TYPE_ROUTE = "type.googleapis.com/route.v1.RouteConfiguration"
TYPE_CLUSTER = "type.googleapis.com/cluster.v1.Cluster"
TYPE_ENDPOINT = "type.googleapis.com/endpoint.v1.ClusterLoadAssignment"
TYPE_HCM = "type.googleapis.com/extensions.filters.network.http_connection_manager.v1.HttpConnectionManager"

H2_PREFACE = b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
FRAME_DATA = 0x0
FRAME_HEADERS = 0x1
FRAME_RST_STREAM = 0x3
FRAME_SETTINGS = 0x4
FRAME_PING = 0x6
FRAME_GOAWAY = 0x7
FRAME_WINDOW_UPDATE = 0x8

FLAG_ACK = 0x1
FLAG_END_STREAM = 0x1
FLAG_END_HEADERS = 0x4


def encode_varint(val: int) -> bytes:
    if val < 0:
        val &= (1 << 64) - 1
    out = bytearray()
    while True:
        b = val & 0x7F
        val >>= 7
        if val:
            out.append(b | 0x80)
        else:
            out.append(b)
            break
    return bytes(out)


def decode_varint(buf: bytes, offset: int) -> Tuple[int, int]:
    result = 0
    shift = 0
    pos = offset
    while pos < len(buf):
        b = buf[pos]
        pos += 1
        result |= (b & 0x7F) << shift
        if not (b & 0x80):
            return result, pos
        shift += 7
        if shift > 64:
            raise ValueError("protobuf varint overflow")
    raise ValueError("truncated protobuf varint")


def _tag(field_num: int, wire_type: int) -> bytes:
    return encode_varint((field_num << 3) | wire_type)


def encode_string(field_num: int, val: str) -> bytes:
    if not val:
        return b""
    raw = val.encode("utf-8")
    return _tag(field_num, 2) + encode_varint(len(raw)) + raw


def encode_bytes(field_num: int, val: bytes) -> bytes:
    if not val:
        return b""
    return _tag(field_num, 2) + encode_varint(len(val)) + val


def encode_uint32(field_num: int, val: int) -> bytes:
    if not val:
        return b""
    return _tag(field_num, 0) + encode_varint(val)


def decode_fields(buf: bytes) -> List[Tuple[int, int, Any]]:
    fields: List[Tuple[int, int, Any]] = []
    pos = 0
    while pos < len(buf):
        tag, pos = decode_varint(buf, pos)
        field_num = tag >> 3
        wire_type = tag & 0x7
        if wire_type == 0:
            v, pos = decode_varint(buf, pos)
            fields.append((field_num, wire_type, v))
        elif wire_type == 1:
            fields.append((field_num, wire_type, buf[pos : pos + 8]))
            pos += 8
        elif wire_type == 2:
            ln, pos = decode_varint(buf, pos)
            fields.append((field_num, wire_type, buf[pos : pos + ln]))
            pos += ln
        elif wire_type == 5:
            fields.append((field_num, wire_type, buf[pos : pos + 4]))
            pos += 4
        else:
            raise ValueError(f"unsupported protobuf wire type {wire_type}")
    return fields


def encode_struct(items: Dict[str, str]) -> bytes:
    out = bytearray()
    for k, v in items.items():
        val_msg = encode_string(3, str(v))
        entry = encode_string(1, k) + encode_bytes(2, val_msg)
        out.extend(encode_bytes(1, entry))
    return bytes(out)


def encode_any(type_url: str, value: bytes) -> bytes:
    return encode_string(1, type_url) + encode_bytes(2, value)


def decode_any(buf: bytes) -> Tuple[str, bytes]:
    type_url = ""
    value = b""
    for fnum, wtype, val in decode_fields(buf):
        if fnum == 1 and wtype == 2:
            type_url = val.decode("utf-8")
        elif fnum == 2 and wtype == 2:
            value = val
    return type_url, value


def encode_discovery_request(
    *,
    version_info: str = "",
    node_id: str = "",
    namespace: str = "default",
    resource_names: Sequence[str] = (),
    type_url: str = "",
    response_nonce: str = "",
    error_message: str = "",
) -> bytes:
    out = bytearray()
    if version_info:
        out.extend(encode_string(1, version_info))
    if node_id:
        node = encode_string(1, node_id) + encode_bytes(
            3, encode_struct({"GENERATOR": "triple", "NAMESPACE": namespace or "default"})
        )
        out.extend(encode_bytes(2, node))
    for name in resource_names:
        out.extend(encode_string(3, name))
    if type_url:
        out.extend(encode_string(4, type_url))
    if response_nonce:
        out.extend(encode_string(5, response_nonce))
    if error_message:
        status = encode_uint32(1, 3) + encode_string(2, error_message)
        out.extend(encode_bytes(6, status))
    return bytes(out)


def encode_discovery_response(
    *,
    version_info: str = "",
    resources: Sequence[Tuple[str, bytes]] = (),
    type_url: str = "",
    nonce: str = "",
) -> bytes:
    out = bytearray()
    if version_info:
        out.extend(encode_string(1, version_info))
    for res_type, res_val in resources:
        out.extend(encode_bytes(2, encode_any(res_type, res_val)))
    if type_url:
        out.extend(encode_string(4, type_url))
    if nonce:
        out.extend(encode_string(5, nonce))
    return bytes(out)


def decode_discovery_response(buf: bytes) -> Dict[str, Any]:
    out: Dict[str, Any] = {"version_info": "", "resources": [], "type_url": "", "nonce": ""}
    for fnum, wtype, val in decode_fields(buf):
        if fnum == 1 and wtype == 2:
            out["version_info"] = val.decode("utf-8")
        elif fnum == 2 and wtype == 2:
            out["resources"].append(decode_any(val))
        elif fnum == 4 and wtype == 2:
            out["type_url"] = val.decode("utf-8")
        elif fnum == 5 and wtype == 2:
            out["nonce"] = val.decode("utf-8")
    return out


def _decode_uint32_value(buf: bytes) -> int:
    for fnum, wtype, val in decode_fields(buf):
        if fnum == 1 and wtype == 0:
            return int(val)
    return 0


def decode_listener(buf: bytes) -> Tuple[str, List[str], List[Dict[str, List[Tuple[str, str, int]]]]]:
    name = ""
    rds_names: List[str] = []
    inline_routes: List[Dict[str, List[Tuple[str, str, int]]]] = []
    for fnum, wtype, val in decode_fields(buf):
        if fnum == 1 and wtype == 2:
            name = val.decode("utf-8")
        elif fnum == 19 and wtype == 2:
            for af, aw, aval in decode_fields(val):
                if af == 1 and aw == 2:
                    _, hcm_bytes = decode_any(aval)
                    for hf, hw, hval in decode_fields(hcm_bytes):
                        if hf == 3 and hw == 2:
                            for rf, rw, rval in decode_fields(hval):
                                if rf == 2 and rw == 2:
                                    rds_names.append(rval.decode("utf-8"))
                        elif hf == 4 and hw == 2:
                            inline_routes.append(decode_route_configuration(hval))
    return name, rds_names, inline_routes


def decode_route_configuration(buf: bytes) -> Dict[str, List[Tuple[str, str, int]]]:
    routes_by_domain: Dict[str, List[Tuple[str, str, int]]] = {}
    for fnum, wtype, val in decode_fields(buf):
        if fnum == 2 and wtype == 2:
            domains: List[str] = []
            rules: List[Tuple[str, str, int]] = []
            for vf, vw, vval in decode_fields(val):
                if vf == 2 and vw == 2:
                    domains.append(vval.decode("utf-8"))
                elif vf == 3 and vw == 2:
                    prefix = "/"
                    route_targets: List[Tuple[str, int]] = []
                    for rf, rw, rval in decode_fields(vval):
                        if rf == 2 and rw == 2:
                            for mf, mw, mval in decode_fields(rval):
                                if mf in (1, 2) and mw == 2:
                                    prefix = mval.decode("utf-8") or "/"
                        elif rf == 3 and rw == 2:
                            for af, aw, aval in decode_fields(rval):
                                if af == 1 and aw == 2:
                                    route_targets.append((aval.decode("utf-8"), 100))
                                elif af == 3 and aw == 2:
                                    for wf, ww, wval in decode_fields(aval):
                                        if wf == 1 and ww == 2:
                                            cname = ""
                                            weight = 1
                                            for cwf, cww, cwval in decode_fields(wval):
                                                if cwf == 1 and cww == 2:
                                                    cname = cwval.decode("utf-8")
                                                elif cwf == 2 and cww == 2:
                                                    weight = _decode_uint32_value(cwval) or 1
                                            if cname:
                                                route_targets.append((cname, weight))
                    for cname, weight in route_targets:
                        if cname:
                            rules.append((prefix, cname, weight))
            for d in domains:
                if d:
                    routes_by_domain.setdefault(d, []).extend(rules)
    return routes_by_domain


def decode_cluster(buf: bytes) -> Tuple[str, str]:
    name = ""
    eds_name = ""
    for fnum, wtype, val in decode_fields(buf):
        if fnum == 1 and wtype == 2:
            name = val.decode("utf-8")
        elif fnum == 3 and wtype == 2:
            for ef, ew, eval_ in decode_fields(val):
                if ef == 2 and ew == 2:
                    eds_name = eval_.decode("utf-8")
    return name, eds_name or name


def decode_cluster_load_assignment(buf: bytes) -> Tuple[str, List[Tuple[str, int, int, bool]]]:
    cluster_name = ""
    endpoints: List[Tuple[str, int, int, bool]] = []
    for fnum, wtype, val in decode_fields(buf):
        if fnum == 1 and wtype == 2:
            cluster_name = val.decode("utf-8")
        elif fnum == 2 and wtype == 2:
            for lf, lw, lval in decode_fields(val):
                if lf == 2 and lw == 2:
                    host = ""
                    port = 0
                    health_status = 0
                    weight = 1
                    for lbf, lbw, lbval in decode_fields(lval):
                        if lbf == 1 and lbw == 2:
                            for epf, epw, epval in decode_fields(lbval):
                                if epf == 1 and epw == 2:
                                    for af, aw, aval in decode_fields(epval):
                                        if af == 1 and aw == 2:
                                            for saf, saw, saval in decode_fields(aval):
                                                if saf == 2 and saw == 2:
                                                    host = saval.decode("utf-8")
                                                elif saf == 3 and saw == 0:
                                                    port = int(saval)
                        elif lbf == 2 and lbw == 0:
                            health_status = int(lbval)
                        elif lbf == 4 and lbw == 2:
                            weight = _decode_uint32_value(lbval) or 1
                    if host and port > 0:
                        endpoints.append((host, port, weight, health_status in (0, 1)))
    return cluster_name, endpoints


def _hpack_int(val: int, prefix_bits: int, prefix_mask: int = 0) -> bytes:
    max_prefix = (1 << prefix_bits) - 1
    if val < max_prefix:
        return bytes([prefix_mask | val])
    out = bytearray([prefix_mask | max_prefix])
    val -= max_prefix
    while val >= 128:
        out.append((val & 0x7F) | 0x80)
        val >>= 7
    out.append(val)
    return bytes(out)


def _hpack_str(s: str) -> bytes:
    raw = s.encode("utf-8")
    return _hpack_int(len(raw), 7, 0x00) + raw


def encode_hpack_literal_headers(headers: Sequence[Tuple[str, str]]) -> bytes:
    out = bytearray()
    for name, value in headers:
        out.append(0x00)  # literal header field without indexing, new name
        out.extend(_hpack_str(name))
        out.extend(_hpack_str(value))
    return bytes(out)


def h2_frame(frame_type: int, flags: int, stream_id: int, payload: bytes) -> bytes:
    ln = len(payload)
    header = bytes([(ln >> 16) & 0xFF, (ln >> 8) & 0xFF, ln & 0xFF, frame_type, flags]) + struct.pack(
        "!I", stream_id & 0x7FFFFFFF
    )
    return header + payload


def frame_grpc_message(payload: bytes) -> bytes:
    return struct.pack("!BI", 0, len(payload)) + payload


def _recv_exact(sock: socket.socket, n: int) -> bytes:
    buf = bytearray()
    while len(buf) < n:
        chunk = sock.recv(n - len(buf))
        if not chunk:
            raise EOFError("HTTP/2 connection closed")
        buf.extend(chunk)
    return bytes(buf)


class H2GrpcAdsStream:
    """Minimal RFC 7540 HTTP/2 client stream for gRPC/Triple ADS."""

    def __init__(
        self,
        host: str,
        port: int,
        use_tls: bool,
        ssl_context: Optional[ssl.SSLContext],
        timeout: float = 5.0,
    ) -> None:
        raw = socket.create_connection((host, port), timeout=timeout)
        raw.settimeout(timeout)
        if use_tls:
            ctx = ssl_context or ssl.create_default_context()
            try:
                ctx.set_alpn_protocols(["h2"])
            except Exception:
                pass
            self._sock: socket.socket = ctx.wrap_socket(raw, server_hostname=host)
            scheme = "https"
        else:
            self._sock = raw
            scheme = "http"

        self._stream_id = 1
        self._rx_buf = bytearray()

        # Connection preface + SETTINGS + initial connection WINDOW_UPDATE (16 MiB)
        self._sock.sendall(
            H2_PREFACE
            + h2_frame(FRAME_SETTINGS, 0, 0, b"")
            + h2_frame(FRAME_WINDOW_UPDATE, 0, 0, struct.pack("!I", 16 * 1024 * 1024))
        )

        # Open ADS bidirectional stream on stream 1
        hdr_block = encode_hpack_literal_headers(
            [
                (":method", "POST"),
                (":scheme", scheme),
                (":path", ADS_PATH),
                (":authority", f"{host}:{port}"),
                ("content-type", "application/grpc"),
                ("te", "trailers"),
            ]
        )
        self._sock.sendall(h2_frame(FRAME_HEADERS, FLAG_END_HEADERS, self._stream_id, hdr_block))

    def send_message(self, payload: bytes) -> None:
        framed = frame_grpc_message(payload)
        offset = 0
        max_frame = 16384
        while offset < len(framed):
            chunk = framed[offset : offset + max_frame]
            self._sock.sendall(h2_frame(FRAME_DATA, 0, self._stream_id, chunk))
            offset += max_frame

    def recv_message(self) -> bytes:
        while True:
            if len(self._rx_buf) >= 5:
                msg_len = struct.unpack("!I", self._rx_buf[1:5])[0]
                if len(self._rx_buf) >= 5 + msg_len:
                    msg = bytes(self._rx_buf[5 : 5 + msg_len])
                    del self._rx_buf[: 5 + msg_len]
                    return msg

            hdr = _recv_exact(self._sock, 9)
            ln = (hdr[0] << 16) | (hdr[1] << 8) | hdr[2]
            ftype = hdr[3]
            flags = hdr[4]
            sid = struct.unpack("!I", hdr[5:9])[0] & 0x7FFFFFFF
            payload = _recv_exact(self._sock, ln) if ln > 0 else b""

            if ftype == FRAME_SETTINGS:
                if not (flags & FLAG_ACK):
                    self._sock.sendall(h2_frame(FRAME_SETTINGS, FLAG_ACK, 0, b""))
            elif ftype == FRAME_PING:
                if not (flags & FLAG_ACK):
                    self._sock.sendall(h2_frame(FRAME_PING, FLAG_ACK, 0, payload))
            elif ftype == FRAME_DATA and sid == self._stream_id:
                data = payload
                if flags & 0x08:  # PADDED
                    pad_len = data[0]
                    data = data[1 : len(data) - pad_len]
                self._rx_buf.extend(data)
                if ln > 0:
                    inc = struct.pack("!I", ln)
                    self._sock.sendall(
                        h2_frame(FRAME_WINDOW_UPDATE, 0, 0, inc)
                        + h2_frame(FRAME_WINDOW_UPDATE, 0, self._stream_id, inc)
                    )
                if (flags & FLAG_END_STREAM) and len(self._rx_buf) < 5:
                    raise EOFError("ADS stream closed by server")
            elif ftype == FRAME_HEADERS and sid == self._stream_id:
                if (flags & FLAG_END_STREAM) and len(self._rx_buf) < 5:
                    raise EOFError("ADS stream ended with trailers")
            elif ftype in (FRAME_RST_STREAM, FRAME_GOAWAY):
                raise EOFError(f"HTTP/2 stream terminated (frame={ftype})")

    def close(self) -> None:
        try:
            self._sock.sendall(h2_frame(FRAME_DATA, FLAG_END_STREAM, self._stream_id, b""))
        except Exception:
            pass
        try:
            self._sock.close()
        except Exception:
            pass
