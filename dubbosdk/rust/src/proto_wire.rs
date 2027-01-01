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

//! Zero-dependency Protobuf wire codec and RFC 7540 HTTP/2 gRPC ADS framing
//! aligned with `/Users/mfordjody/laboratory/opensource/xds-api/triple`.

use std::collections::HashMap;
use std::io::{self, Read, Write};
use std::net::TcpStream;
use std::time::Duration;

use crate::xds_client::{Endpoint, RouteRule};

pub const ADS_PATH: &str =
    "/service.discovery.v1.AggregatedDiscoveryService/StreamAggregatedResources";
pub const TYPE_LISTENER: &str = "type.googleapis.com/listener.v1.Listener";
pub const TYPE_ROUTE: &str = "type.googleapis.com/route.v1.RouteConfiguration";
pub const TYPE_CLUSTER: &str = "type.googleapis.com/cluster.v1.Cluster";
pub const TYPE_ENDPOINT: &str = "type.googleapis.com/endpoint.v1.ClusterLoadAssignment";
pub const TYPE_HCM: &str =
    "type.googleapis.com/extensions.filters.network.http_connection_manager.v1.HttpConnectionManager";

pub const H2_PREFACE: &[u8] = b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n";
pub const FRAME_DATA: u8 = 0x0;
pub const FRAME_HEADERS: u8 = 0x1;
pub const FRAME_RST_STREAM: u8 = 0x3;
pub const FRAME_SETTINGS: u8 = 0x4;
pub const FRAME_PING: u8 = 0x6;
pub const FRAME_GOAWAY: u8 = 0x7;
pub const FRAME_WINDOW_UPDATE: u8 = 0x8;
pub const FLAG_ACK: u8 = 0x1;
pub const FLAG_END_STREAM: u8 = 0x1;
pub const FLAG_END_HEADERS: u8 = 0x4;

#[derive(Debug, Clone)]
pub struct Field {
    pub field_num: u32,
    pub wire_type: u8,
    pub varint: u64,
    pub bytes: Vec<u8>,
}

impl Field {
    pub fn as_str(&self) -> String {
        String::from_utf8_lossy(&self.bytes).into_owned()
    }
}

#[derive(Debug, Clone)]
pub struct AnyMessage {
    pub type_url: String,
    pub value: Vec<u8>,
}

#[derive(Debug, Clone)]
pub struct DiscoveryResponse {
    pub version_info: String,
    pub type_url: String,
    pub nonce: String,
    pub resources: Vec<AnyMessage>,
}

pub fn encode_varint(out: &mut Vec<u8>, mut v: u64) {
    loop {
        if v < 0x80 {
            out.push(v as u8);
            return;
        }
        out.push(((v as u8) & 0x7F) | 0x80);
        v >>= 7;
    }
}

pub fn write_string(out: &mut Vec<u8>, field_num: u32, s: &str) {
    if !s.is_empty() {
        write_bytes(out, field_num, s.as_bytes());
    }
}

pub fn write_bytes(out: &mut Vec<u8>, field_num: u32, data: &[u8]) {
    if data.is_empty() {
        return;
    }
    encode_varint(out, ((field_num as u64) << 3) | 2);
    encode_varint(out, data.len() as u64);
    out.extend_from_slice(data);
}

pub fn write_uint32(out: &mut Vec<u8>, field_num: u32, v: u32) {
    if v == 0 {
        return;
    }
    encode_varint(out, (field_num as u64) << 3);
    encode_varint(out, v as u64);
}

fn read_varint(buf: &[u8], offset: usize) -> Result<(u64, usize), String> {
    let mut result = 0u64;
    let mut shift = 0u32;
    let mut pos = offset;
    while pos < buf.len() {
        let b = buf[pos];
        pos += 1;
        result |= ((b & 0x7F) as u64) << shift;
        if (b & 0x80) == 0 {
            return Ok((result, pos));
        }
        shift += 7;
        if shift > 64 {
            return Err("protobuf varint overflow".to_string());
        }
    }
    Err("truncated protobuf varint".to_string())
}

pub fn decode_fields(buf: &[u8]) -> Result<Vec<Field>, String> {
    let mut fields = Vec::new();
    let mut pos = 0usize;
    while pos < buf.len() {
        let (tag, next) = read_varint(buf, pos)?;
        pos = next;
        let field_num = (tag >> 3) as u32;
        let wire_type = (tag & 0x7) as u8;
        match wire_type {
            0 => {
                let (v, n) = read_varint(buf, pos)?;
                pos = n;
                fields.push(Field {
                    field_num,
                    wire_type,
                    varint: v,
                    bytes: Vec::new(),
                });
            }
            1 => {
                if pos + 8 > buf.len() {
                    return Err("truncated 64-bit field".to_string());
                }
                fields.push(Field {
                    field_num,
                    wire_type,
                    varint: 0,
                    bytes: buf[pos..pos + 8].to_vec(),
                });
                pos += 8;
            }
            2 => {
                let (len, n) = read_varint(buf, pos)?;
                pos = n;
                let len = len as usize;
                if pos + len > buf.len() {
                    return Err("truncated length-delimited field".to_string());
                }
                fields.push(Field {
                    field_num,
                    wire_type,
                    varint: 0,
                    bytes: buf[pos..pos + len].to_vec(),
                });
                pos += len;
            }
            5 => {
                if pos + 4 > buf.len() {
                    return Err("truncated 32-bit field".to_string());
                }
                fields.push(Field {
                    field_num,
                    wire_type,
                    varint: 0,
                    bytes: buf[pos..pos + 4].to_vec(),
                });
                pos += 4;
            }
            _ => return Err(format!("unsupported protobuf wire type {wire_type}")),
        }
    }
    Ok(fields)
}

pub fn encode_any(type_url: &str, value: &[u8]) -> Vec<u8> {
    let mut out = Vec::new();
    write_string(&mut out, 1, type_url);
    write_bytes(&mut out, 2, value);
    out
}

pub fn decode_any(buf: &[u8]) -> Result<AnyMessage, String> {
    let mut type_url = String::new();
    let mut value = Vec::new();
    for f in decode_fields(buf)? {
        if f.field_num == 1 && f.wire_type == 2 {
            type_url = f.as_str();
        } else if f.field_num == 2 && f.wire_type == 2 {
            value = f.bytes;
        }
    }
    Ok(AnyMessage { type_url, value })
}

pub fn encode_discovery_request(
    version_info: &str,
    node_id: &str,
    namespace: &str,
    resource_names: &[String],
    type_url: &str,
    response_nonce: &str,
) -> Vec<u8> {
    let mut out = Vec::new();
    write_string(&mut out, 1, version_info);
    if !node_id.is_empty() {
        let mut meta = Vec::new();
        for (k, v) in [("GENERATOR", "triple"), ("NAMESPACE", namespace)] {
            let mut val = Vec::new();
            write_string(&mut val, 3, v);
            let mut entry = Vec::new();
            write_string(&mut entry, 1, k);
            write_bytes(&mut entry, 2, &val);
            write_bytes(&mut meta, 1, &entry);
        }
        let mut node = Vec::new();
        write_string(&mut node, 1, node_id);
        write_bytes(&mut node, 3, &meta);
        write_bytes(&mut out, 2, &node);
    }
    for name in resource_names {
        write_string(&mut out, 3, name);
    }
    write_string(&mut out, 4, type_url);
    write_string(&mut out, 5, response_nonce);
    out
}

pub fn encode_discovery_response(
    version_info: &str,
    type_url: &str,
    nonce: &str,
    resources: &[(&str, &[u8])],
) -> Vec<u8> {
    let mut out = Vec::new();
    write_string(&mut out, 1, version_info);
    for (r_type, r_val) in resources {
        write_bytes(&mut out, 2, &encode_any(r_type, r_val));
    }
    write_string(&mut out, 4, type_url);
    write_string(&mut out, 5, nonce);
    out
}

pub fn decode_discovery_response(buf: &[u8]) -> Result<DiscoveryResponse, String> {
    let mut version_info = String::new();
    let mut type_url = String::new();
    let mut nonce = String::new();
    let mut resources = Vec::new();
    for f in decode_fields(buf)? {
        if f.field_num == 1 && f.wire_type == 2 {
            version_info = f.as_str();
        } else if f.field_num == 2 && f.wire_type == 2 {
            resources.push(decode_any(&f.bytes)?);
        } else if f.field_num == 4 && f.wire_type == 2 {
            type_url = f.as_str();
        } else if f.field_num == 5 && f.wire_type == 2 {
            nonce = f.as_str();
        }
    }
    Ok(DiscoveryResponse {
        version_info,
        type_url,
        nonce,
        resources,
    })
}

fn decode_uint32_value(buf: &[u8]) -> u32 {
    if let Ok(fields) = decode_fields(buf) {
        for f in fields {
            if f.field_num == 1 && f.wire_type == 0 {
                return f.varint as u32;
            }
        }
    }
    0
}

pub fn decode_listener(
    buf: &[u8],
) -> Result<(String, Vec<String>, Vec<HashMap<String, Vec<RouteRule>>>), String> {
    let mut name = String::new();
    let mut rds_names = Vec::new();
    let mut inline = Vec::new();
    for f in decode_fields(buf)? {
        if f.field_num == 1 && f.wire_type == 2 {
            name = f.as_str();
        } else if f.field_num == 19 && f.wire_type == 2 {
            for af in decode_fields(&f.bytes)? {
                if af.field_num == 1 && af.wire_type == 2 {
                    let hcm_any = decode_any(&af.bytes)?;
                    for hf in decode_fields(&hcm_any.value)? {
                        if hf.field_num == 3 && hf.wire_type == 2 {
                            for rf in decode_fields(&hf.bytes)? {
                                if rf.field_num == 2 && rf.wire_type == 2 {
                                    rds_names.push(rf.as_str());
                                }
                            }
                        } else if hf.field_num == 4 && hf.wire_type == 2 {
                            inline.push(decode_route_configuration(&hf.bytes)?);
                        }
                    }
                }
            }
        }
    }
    Ok((name, rds_names, inline))
}

pub fn decode_route_configuration(buf: &[u8]) -> Result<HashMap<String, Vec<RouteRule>>, String> {
    let mut by_domain: HashMap<String, Vec<RouteRule>> = HashMap::new();
    for f in decode_fields(buf)? {
        if f.field_num == 2 && f.wire_type == 2 {
            let mut domains = Vec::new();
            let mut rules = Vec::new();
            for vf in decode_fields(&f.bytes)? {
                if vf.field_num == 2 && vf.wire_type == 2 {
                    domains.push(vf.as_str());
                } else if vf.field_num == 3 && vf.wire_type == 2 {
                    let mut prefix = "/".to_string();
                    let mut targets: Vec<(String, u32)> = Vec::new();
                    for rf in decode_fields(&vf.bytes)? {
                        if rf.field_num == 2 && rf.wire_type == 2 {
                            for mf in decode_fields(&rf.bytes)? {
                                if (mf.field_num == 1 || mf.field_num == 2) && mf.wire_type == 2 {
                                    let p = mf.as_str();
                                    if !p.is_empty() {
                                        prefix = p;
                                    }
                                }
                            }
                        } else if rf.field_num == 3 && rf.wire_type == 2 {
                            for af in decode_fields(&rf.bytes)? {
                                if af.field_num == 1 && af.wire_type == 2 {
                                    targets.push((af.as_str(), 100));
                                } else if af.field_num == 3 && af.wire_type == 2 {
                                    for wf in decode_fields(&af.bytes)? {
                                        if wf.field_num == 1 && wf.wire_type == 2 {
                                            let mut cname = String::new();
                                            let mut weight = 1u32;
                                            for cwf in decode_fields(&wf.bytes)? {
                                                if cwf.field_num == 1 && cwf.wire_type == 2 {
                                                    cname = cwf.as_str();
                                                } else if cwf.field_num == 2 && cwf.wire_type == 2 {
                                                    weight = decode_uint32_value(&cwf.bytes).max(1);
                                                }
                                            }
                                            if !cname.is_empty() {
                                                targets.push((cname, weight));
                                            }
                                        }
                                    }
                                }
                            }
                        }
                    }
                    for (cname, weight) in targets {
                        if !cname.is_empty() {
                            rules.push(RouteRule {
                                path_prefix: prefix.clone(),
                                cluster_name: cname,
                                weight,
                            });
                        }
                    }
                }
            }
            for d in domains {
                if !d.is_empty() {
                    by_domain.entry(d).or_default().extend(rules.clone());
                }
            }
        }
    }
    Ok(by_domain)
}

pub fn decode_cluster(buf: &[u8]) -> Result<(String, String), String> {
    let mut name = String::new();
    let mut eds = String::new();
    for f in decode_fields(buf)? {
        if f.field_num == 1 && f.wire_type == 2 {
            name = f.as_str();
        } else if f.field_num == 3 && f.wire_type == 2 {
            for ef in decode_fields(&f.bytes)? {
                if ef.field_num == 2 && ef.wire_type == 2 {
                    eds = ef.as_str();
                }
            }
        }
    }
    let eds_name = if eds.is_empty() { name.clone() } else { eds };
    Ok((name, eds_name))
}

pub fn decode_cluster_load_assignment(buf: &[u8]) -> Result<(String, Vec<Endpoint>), String> {
    let mut cluster_name = String::new();
    let mut endpoints = Vec::new();
    for f in decode_fields(buf)? {
        if f.field_num == 1 && f.wire_type == 2 {
            cluster_name = f.as_str();
        } else if f.field_num == 2 && f.wire_type == 2 {
            for lf in decode_fields(&f.bytes)? {
                if lf.field_num == 2 && lf.wire_type == 2 {
                    let mut host = String::new();
                    let mut port = 0u16;
                    let mut health = 0u64;
                    let mut weight = 1u32;
                    for lbf in decode_fields(&lf.bytes)? {
                        if lbf.field_num == 1 && lbf.wire_type == 2 {
                            for epf in decode_fields(&lbf.bytes)? {
                                if epf.field_num == 1 && epf.wire_type == 2 {
                                    for af in decode_fields(&epf.bytes)? {
                                        if af.field_num == 1 && af.wire_type == 2 {
                                            for saf in decode_fields(&af.bytes)? {
                                                if saf.field_num == 2 && saf.wire_type == 2 {
                                                    host = saf.as_str();
                                                } else if saf.field_num == 3 && saf.wire_type == 0 {
                                                    port = saf.varint as u16;
                                                }
                                            }
                                        }
                                    }
                                }
                            }
                        } else if lbf.field_num == 2 && lbf.wire_type == 0 {
                            health = lbf.varint;
                        } else if lbf.field_num == 4 && lbf.wire_type == 2 {
                            weight = decode_uint32_value(&lbf.bytes).max(1);
                        }
                    }
                    if !host.is_empty() && port > 0 {
                        endpoints.push(Endpoint {
                            host,
                            port,
                            weight,
                            healthy: health == 0 || health == 1,
                        });
                    }
                }
            }
        }
    }
    Ok((cluster_name, endpoints))
}

pub fn encode_hpack_literal_headers(headers: &[(&str, &str)]) -> Vec<u8> {
    let mut out = Vec::new();
    for (k, v) in headers {
        out.push(0x00);
        write_hpack_str(&mut out, k);
        write_hpack_str(&mut out, v);
    }
    out
}

fn write_hpack_str(out: &mut Vec<u8>, s: &str) {
    let raw = s.as_bytes();
    let len = raw.len();
    if len < 127 {
        out.push(len as u8);
    } else {
        out.push(127);
        let mut rem = len - 127;
        while rem >= 128 {
            out.push(((rem & 0x7F) as u8) | 0x80);
            rem >>= 7;
        }
        out.push(rem as u8);
    }
    out.extend_from_slice(raw);
}

pub fn h2_frame(frame_type: u8, flags: u8, stream_id: u32, payload: &[u8]) -> Vec<u8> {
    let len = payload.len();
    let mut out = Vec::with_capacity(9 + len);
    out.push(((len >> 16) & 0xFF) as u8);
    out.push(((len >> 8) & 0xFF) as u8);
    out.push((len & 0xFF) as u8);
    out.push(frame_type);
    out.push(flags);
    out.extend_from_slice(&(stream_id & 0x7FFF_FFFF).to_be_bytes());
    out.extend_from_slice(payload);
    out
}

pub fn frame_grpc_message(payload: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(5 + payload.len());
    out.push(0u8);
    out.extend_from_slice(&(payload.len() as u32).to_be_bytes());
    out.extend_from_slice(payload);
    out
}

enum TransportStream {
    Plain(TcpStream),
    Tls(Box<rustls::StreamOwned<rustls::ClientConnection, TcpStream>>),
}

impl Read for TransportStream {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        match self {
            TransportStream::Plain(s) => s.read(buf),
            TransportStream::Tls(s) => s.read(buf),
        }
    }
}

impl Write for TransportStream {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        match self {
            TransportStream::Plain(s) => s.write(buf),
            TransportStream::Tls(s) => s.write(buf),
        }
    }

    fn flush(&mut self) -> io::Result<()> {
        match self {
            TransportStream::Plain(s) => s.flush(),
            TransportStream::Tls(s) => s.flush(),
        }
    }
}

pub struct H2GrpcAdsStream {
    stream: TransportStream,
    stream_id: u32,
    rx_buf: Vec<u8>,
}

impl H2GrpcAdsStream {
    pub fn connect(addr: &str, timeout: Duration) -> io::Result<Self> {
        Self::connect_with_headers(addr, addr, ADS_PATH, "application/grpc", timeout)
    }

    pub fn connect_with_headers(
        addr: &str,
        authority: &str,
        path: &str,
        content_type: &str,
        timeout: Duration,
    ) -> io::Result<Self> {
        let tcp = TcpStream::connect(addr)?;
        let _ = tcp.set_read_timeout(Some(timeout));
        let _ = tcp.set_write_timeout(Some(timeout));
        Self::init_h2(TransportStream::Plain(tcp), "http", authority, path, content_type)
    }

    pub fn connect_tls(
        addr: &str,
        server_name: &str,
        root_cert_pem: &[u8],
        cert_chain_pem: &[u8],
        private_key_pem: &[u8],
        timeout: Duration,
    ) -> io::Result<Self> {
        Self::connect_tls_with_headers(
            addr,
            server_name,
            addr,
            ADS_PATH,
            "application/grpc",
            root_cert_pem,
            cert_chain_pem,
            private_key_pem,
            timeout,
        )
    }

    #[allow(clippy::too_many_arguments)]
    pub fn connect_tls_with_headers(
        addr: &str,
        server_name: &str,
        authority: &str,
        path: &str,
        content_type: &str,
        root_cert_pem: &[u8],
        cert_chain_pem: &[u8],
        private_key_pem: &[u8],
        timeout: Duration,
    ) -> io::Result<Self> {
        use std::io::Cursor;
        use std::sync::Arc;
        use rustls::pki_types::ServerName;

        let mut root_store = rustls::RootCertStore::empty();
        let mut root_reader = Cursor::new(root_cert_pem);
        for cert in rustls_pemfile::certs(&mut root_reader) {
            let der = cert.map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))?;
            root_store
                .add(der)
                .map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))?;
        }

        let mut cert_reader = Cursor::new(cert_chain_pem);
        let certs: Vec<_> = rustls_pemfile::certs(&mut cert_reader)
            .collect::<Result<Vec<_>, _>>()
            .map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))?;

        let mut key_reader = Cursor::new(private_key_pem);
        let key = rustls_pemfile::private_key(&mut key_reader)
            .map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))?
            .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "no private key found in PEM"))?;

        #[allow(deprecated)]
        let provider = Arc::new(rustls::crypto::ring::default_provider());
        let builder = rustls::ClientConfig::builder_with_provider(provider)
            .with_safe_default_protocol_versions()
            .map_err(|e| io::Error::new(io::ErrorKind::Other, e))?
            .with_root_certificates(root_store);

        let mut tls_cfg = if certs.is_empty() {
            builder.with_no_client_auth()
        } else {
            builder
                .with_client_auth_cert(certs, key)
                .map_err(|e| io::Error::new(io::ErrorKind::InvalidData, e))?
        };
        tls_cfg.alpn_protocols = vec![b"h2".to_vec()];

        let sni = ServerName::try_from(server_name.to_string())
            .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e))?;
        let conn = rustls::ClientConnection::new(Arc::new(tls_cfg), sni)
            .map_err(|e| io::Error::new(io::ErrorKind::Other, e))?;

        let tcp = TcpStream::connect(addr)?;
        let _ = tcp.set_read_timeout(Some(timeout));
        let _ = tcp.set_write_timeout(Some(timeout));

        let tls_stream = rustls::StreamOwned::new(conn, tcp);
        Self::init_h2(
            TransportStream::Tls(Box::new(tls_stream)),
            "https",
            authority,
            path,
            content_type,
        )
    }

    fn init_h2(
        mut stream: TransportStream,
        scheme: &str,
        authority: &str,
        path: &str,
        content_type: &str,
    ) -> io::Result<Self> {
        stream.write_all(H2_PREFACE)?;
        stream.write_all(&h2_frame(FRAME_SETTINGS, 0, 0, &[]))?;
        stream.write_all(&h2_frame(
            FRAME_WINDOW_UPDATE,
            0,
            0,
            &(16u32 * 1024 * 1024).to_be_bytes(),
        ))?;

        let hdrs = encode_hpack_literal_headers(&[
            (":method", "POST"),
            (":scheme", scheme),
            (":path", path),
            (":authority", authority),
            ("content-type", content_type),
            ("te", "trailers"),
        ]);
        stream.write_all(&h2_frame(FRAME_HEADERS, FLAG_END_HEADERS, 1, &hdrs))?;
        stream.flush()?;

        Ok(Self {
            stream,
            stream_id: 1,
            rx_buf: Vec::new(),
        })
    }

    pub fn send_message(&mut self, payload: &[u8]) -> io::Result<()> {
        self.send_message_with_end(payload, false)
    }

    pub fn send_message_with_end(&mut self, payload: &[u8], end_stream: bool) -> io::Result<()> {
        let framed = frame_grpc_message(payload);
        let chunks: Vec<&[u8]> = framed.chunks(16384).collect();
        for (i, chunk) in chunks.iter().enumerate() {
            let flags = if end_stream && i + 1 == chunks.len() {
                FLAG_END_STREAM
            } else {
                0
            };
            self.stream
                .write_all(&h2_frame(FRAME_DATA, flags, self.stream_id, chunk))?;
        }
        self.stream.flush()
    }

    pub fn recv_message(&mut self) -> io::Result<Vec<u8>> {
        loop {
            if self.rx_buf.len() >= 5 {
                let msg_len = u32::from_be_bytes([
                    self.rx_buf[1],
                    self.rx_buf[2],
                    self.rx_buf[3],
                    self.rx_buf[4],
                ]) as usize;
                if self.rx_buf.len() >= 5 + msg_len {
                    let msg = self.rx_buf[5..5 + msg_len].to_vec();
                    self.rx_buf.drain(..5 + msg_len);
                    return Ok(msg);
                }
            }

            let mut hdr = [0u8; 9];
            self.stream.read_exact(&mut hdr)?;
            let len = ((hdr[0] as usize) << 16) | ((hdr[1] as usize) << 8) | (hdr[2] as usize);
            let ftype = hdr[3];
            let flags = hdr[4];
            let sid = u32::from_be_bytes([hdr[5], hdr[6], hdr[7], hdr[8]]) & 0x7FFF_FFFF;
            let mut payload = vec![0u8; len];
            if len > 0 {
                self.stream.read_exact(&mut payload)?;
            }

            if ftype == FRAME_SETTINGS {
                if (flags & FLAG_ACK) == 0 {
                    self.stream
                        .write_all(&h2_frame(FRAME_SETTINGS, FLAG_ACK, 0, &[]))?;
                    self.stream.flush()?;
                }
            } else if ftype == FRAME_PING {
                if (flags & FLAG_ACK) == 0 {
                    self.stream
                        .write_all(&h2_frame(FRAME_PING, FLAG_ACK, 0, &payload))?;
                    self.stream.flush()?;
                }
            } else if ftype == FRAME_DATA && sid == self.stream_id {
                let slice = if (flags & 0x08) != 0 && !payload.is_empty() {
                    let pad = payload[0] as usize;
                    let end = payload.len().saturating_sub(pad);
                    &payload[1..end.max(1)]
                } else {
                    &payload[..]
                };
                self.rx_buf.extend_from_slice(slice);
                if len > 0 {
                    let inc = (len as u32).to_be_bytes();
                    self.stream
                        .write_all(&h2_frame(FRAME_WINDOW_UPDATE, 0, 0, &inc))?;
                    self.stream
                        .write_all(&h2_frame(FRAME_WINDOW_UPDATE, 0, self.stream_id, &inc))?;
                    self.stream.flush()?;
                }
                if (flags & FLAG_END_STREAM) != 0 && self.rx_buf.len() < 5 {
                    return Err(io::Error::new(io::ErrorKind::UnexpectedEof, "stream closed"));
                }
            } else if ftype == FRAME_HEADERS && sid == self.stream_id {
                if (flags & FLAG_END_STREAM) != 0 && self.rx_buf.len() < 5 {
                    return Err(io::Error::new(io::ErrorKind::UnexpectedEof, "stream ended"));
                }
            } else if ftype == FRAME_RST_STREAM || ftype == FRAME_GOAWAY {
                return Err(io::Error::new(
                    io::ErrorKind::ConnectionReset,
                    format!("HTTP/2 terminated (frame={ftype})"),
                ));
            }
        }
    }

    pub fn close(mut self) {
        let _ = self
            .stream
            .write_all(&h2_frame(FRAME_DATA, FLAG_END_STREAM, self.stream_id, &[]));
        let _ = self.stream.flush();
    }
}
