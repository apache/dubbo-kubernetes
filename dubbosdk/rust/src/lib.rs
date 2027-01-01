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

pub mod bootstrap;
pub mod cert_manager;
pub mod dubbo_adapter;
pub mod json;
pub mod proto_wire;
pub mod xds_client;

use std::path::Path;
use std::sync::Arc;

use bootstrap::BootstrapConfig;
use cert_manager::{CertificateManager, PemMaterials};
use xds_client::{Endpoint, TripleXdsClient};

pub struct DubboSdkAgent {
    pub config: BootstrapConfig,
    pub cert_manager: Option<Arc<CertificateManager>>,
    pub xds_client: TripleXdsClient,
}

impl DubboSdkAgent {
    pub fn start_fail_open_with<F>(getenv: F) -> Option<Self>
    where
        F: Fn(&str) -> Option<String>,
    {
        let config = BootstrapConfig::load_with(getenv).ok()?;
        let cert_manager = load_cert_manager_if_present(&config).map(Arc::new);
        let xds_client = TripleXdsClient::with_cert_manager(config.clone(), cert_manager.clone());
        Some(Self {
            config,
            cert_manager,
            xds_client,
        })
    }

    pub fn resolve_endpoint(&self, service_domain: &str, path: &str) -> Option<Endpoint> {
        self.xds_client.resolve_target(service_domain, path)
    }

    pub fn cert_materials(&self) -> Option<PemMaterials> {
        self.cert_manager.as_ref()?.materials().ok()
    }

    pub fn classify_sdk_target(symbol: &str) -> Option<&'static str> {
        if symbol.starts_with("dubbo::protocol::triple") || symbol.starts_with("dubbo::triple") {
            Some("dubbo-rust-triple")
        } else if symbol.starts_with("dubbo::") {
            Some("dubbo-rust-core")
        } else if symbol.starts_with("xds_api::triple") || symbol.starts_with("triple::") {
            Some("dubml-triple-xds")
        } else {
            None
        }
    }
}

fn load_cert_manager_if_present(config: &BootstrapConfig) -> Option<CertificateManager> {
    if !Path::new(&config.cert_chain_path).is_file()
        || !Path::new(&config.private_key_path).is_file()
        || !Path::new(&config.root_cert_path).is_file()
    {
        return None;
    }
    CertificateManager::new(
        &config.cert_chain_path,
        &config.private_key_path,
        &config.root_cert_path,
    )
    .ok()
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashMap;
    use std::fs;
    use std::io::{Read, Write};
    use std::net::TcpListener;
    use std::thread;
    use std::time::{SystemTime, UNIX_EPOCH};

    fn unique_temp_dir(prefix: &str) -> std::path::PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("{prefix}-{nanos}"));
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn loads_bootstrap_json_and_env_overrides() {
        let dir = unique_temp_dir("dubbo-rust-bs");
        let bs_path = dir.join("triple-bootstrap.json");
        fs::write(
            &bs_path,
            r#"{
              "xds_servers": [{
                "server_uri": "dubbod.dubbo-system.svc:26012",
                "channel_creds": [{
                  "type": "tls",
                  "config": {
                    "certificate_file": "/etc/dubbo/proxy/cert-chain.pem",
                    "private_key_file": "/etc/dubbo/proxy/key.pem",
                    "ca_certificate_file": "/etc/dubbo/proxy/root-cert.pem"
                  }
                }]
              }],
              "node": {"id": "inherent~10.0.0.8~order.shop~shop.svc.cluster.local"}
            }"#,
        )
        .unwrap();

        let bs_str = bs_path.to_string_lossy().to_string();
        let cfg = BootstrapConfig::load_with(|k| match k {
            "DUBBO_SDK_AGENT_BOOTSTRAP" => Some(bs_str.clone()),
            "POD_NAMESPACE" => Some("shop".to_string()),
            _ => None,
        })
        .unwrap();

        assert_eq!(cfg.xds_server_uri, "dubbod.dubbo-system.svc:26012");
        assert_eq!(
            cfg.node_id,
            "inherent~10.0.0.8~order.shop~shop.svc.cluster.local"
        );
        assert!(cfg.tls_enabled);
        assert_eq!(cfg.root_cert_path, "/etc/dubbo/proxy/root-cert.pem");
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn loads_pem_credentials_and_hot_reloads() {
        let dir = unique_temp_dir("dubbo-rust-cert");
        let cert_path = dir.join("cert-chain.pem");
        let key_path = dir.join("key.pem");
        let root_path = dir.join("root-cert.pem");

        fs::write(
            &cert_path,
            "-----BEGIN CERTIFICATE-----\nV1\n-----END CERTIFICATE-----\n",
        )
        .unwrap();
        fs::write(
            &key_path,
            "-----BEGIN PRIVATE KEY-----\nK1\n-----END PRIVATE KEY-----\n",
        )
        .unwrap();
        fs::write(
            &root_path,
            "-----BEGIN CERTIFICATE-----\nR1\n-----END CERTIFICATE-----\n",
        )
        .unwrap();

        let cm = CertificateManager::new(&cert_path, &key_path, &root_path).unwrap();
        assert_eq!(cm.reload_count(), 1);
        assert!(!cm.reload_if_changed().unwrap());

        fs::write(
            &cert_path,
            "-----BEGIN CERTIFICATE-----\nV2\n-----END CERTIFICATE-----\n",
        )
        .unwrap();
        assert!(cm.reload_if_changed().unwrap());
        assert_eq!(cm.reload_count(), 2);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn syncs_xds_and_routes_weighted_healthy_endpoints() {
        let cluster_name = "outbound|50051||order.shop.svc.cluster.local";
        let route_name = "50051";

        let mut rds_ref = Vec::new();
        proto_wire::write_string(&mut rds_ref, 2, route_name);
        let mut hcm = Vec::new();
        proto_wire::write_bytes(&mut hcm, 3, &rds_ref);
        let mut api_l = Vec::new();
        proto_wire::write_bytes(&mut api_l, 1, &proto_wire::encode_any(proto_wire::TYPE_HCM, &hcm));
        let mut listener_msg = Vec::new();
        proto_wire::write_string(&mut listener_msg, 1, "order.shop.svc.cluster.local:50051");
        proto_wire::write_bytes(&mut listener_msg, 19, &api_l);

        let mut rmatch = Vec::new();
        proto_wire::write_string(&mut rmatch, 1, "/org.apache.dubbo.OrderService/");
        let mut raction = Vec::new();
        proto_wire::write_string(&mut raction, 1, cluster_name);
        let mut rentry = Vec::new();
        proto_wire::write_bytes(&mut rentry, 2, &rmatch);
        proto_wire::write_bytes(&mut rentry, 3, &raction);
        let mut vh = Vec::new();
        proto_wire::write_string(&mut vh, 1, "order-vh");
        proto_wire::write_string(&mut vh, 2, "order.shop.svc.cluster.local");
        proto_wire::write_bytes(&mut vh, 3, &rentry);
        let mut route_cfg_msg = Vec::new();
        proto_wire::write_string(&mut route_cfg_msg, 1, route_name);
        proto_wire::write_bytes(&mut route_cfg_msg, 2, &vh);

        let mut eds_cfg = Vec::new();
        proto_wire::write_string(&mut eds_cfg, 2, cluster_name);
        let mut cluster_msg = Vec::new();
        proto_wire::write_string(&mut cluster_msg, 1, cluster_name);
        proto_wire::write_bytes(&mut cluster_msg, 3, &eds_cfg);

        let make_lb_ep = |host: &str, port: u32, weight: u32, health: u32| -> Vec<u8> {
            let mut sa = Vec::new();
            proto_wire::write_string(&mut sa, 2, host);
            proto_wire::write_uint32(&mut sa, 3, port);
            let mut addr = Vec::new();
            proto_wire::write_bytes(&mut addr, 1, &sa);
            let mut ep = Vec::new();
            proto_wire::write_bytes(&mut ep, 1, &addr);
            let mut w = Vec::new();
            proto_wire::write_uint32(&mut w, 1, weight);
            let mut lb = Vec::new();
            proto_wire::write_bytes(&mut lb, 1, &ep);
            proto_wire::write_uint32(&mut lb, 2, health);
            proto_wire::write_bytes(&mut lb, 4, &w);
            lb
        };
        let mut locality = Vec::new();
        proto_wire::write_bytes(&mut locality, 2, &make_lb_ep("10.0.0.1", 50051, 2, 1));
        proto_wire::write_bytes(&mut locality, 2, &make_lb_ep("10.0.0.2", 50051, 1, 1));
        proto_wire::write_bytes(&mut locality, 2, &make_lb_ep("10.0.0.3", 50051, 5, 2));
        let mut cla_msg = Vec::new();
        proto_wire::write_string(&mut cla_msg, 1, cluster_name);
        proto_wire::write_bytes(&mut cla_msg, 2, &locality);

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();

        let handle = thread::spawn(move || {
            if let Ok((mut stream, _)) = listener.accept() {
                let mut preface = [0u8; 24];
                if stream.read_exact(&mut preface).is_err() {
                    return;
                }
                let _ = stream.write_all(&proto_wire::h2_frame(proto_wire::FRAME_SETTINGS, 0, 0, &[]));
                let _ = stream.flush();

                let mut rx = Vec::new();
                let mut sent = std::collections::HashSet::new();
                let mut hdr_sent = false;
                loop {
                    let mut hdr = [0u8; 9];
                    if stream.read_exact(&mut hdr).is_err() {
                        break;
                    }
                    let len = ((hdr[0] as usize) << 16) | ((hdr[1] as usize) << 8) | (hdr[2] as usize);
                    let ftype = hdr[3];
                    let flags = hdr[4];
                    let sid = u32::from_be_bytes([hdr[5], hdr[6], hdr[7], hdr[8]]) & 0x7FFF_FFFF;
                    let mut payload = vec![0u8; len];
                    if len > 0 && stream.read_exact(&mut payload).is_err() {
                        break;
                    }
                    if ftype == proto_wire::FRAME_DATA && (flags & proto_wire::FLAG_END_STREAM) != 0 && len == 0 {
                        break;
                    }
                    if ftype == proto_wire::FRAME_SETTINGS && (flags & proto_wire::FLAG_ACK) == 0 {
                        let _ = stream.write_all(&proto_wire::h2_frame(
                            proto_wire::FRAME_SETTINGS,
                            proto_wire::FLAG_ACK,
                            0,
                            &[],
                        ));
                        let _ = stream.flush();
                    } else if ftype == proto_wire::FRAME_HEADERS && !hdr_sent {
                        hdr_sent = true;
                        let resp_hdrs = proto_wire::encode_hpack_literal_headers(&[
                            (":status", "200"),
                            ("content-type", "application/grpc"),
                        ]);
                        let _ = stream.write_all(&proto_wire::h2_frame(
                            proto_wire::FRAME_HEADERS,
                            proto_wire::FLAG_END_HEADERS,
                            sid,
                            &resp_hdrs,
                        ));
                        let _ = stream.flush();
                    } else if ftype == proto_wire::FRAME_DATA {
                        rx.extend_from_slice(&payload);
                        while rx.len() >= 5 {
                            let mlen = u32::from_be_bytes([rx[1], rx[2], rx[3], rx[4]]) as usize;
                            if rx.len() < 5 + mlen {
                                break;
                            }
                            let text = String::from_utf8_lossy(&rx[5..5 + mlen]).into_owned();
                            rx.drain(..5 + mlen);
                            let pair: Option<(&str, &[u8])> =
                                if text.contains(proto_wire::TYPE_LISTENER) && sent.insert("lds") {
                                    Some((proto_wire::TYPE_LISTENER, &listener_msg))
                                } else if text.contains(proto_wire::TYPE_ROUTE) && sent.insert("rds") {
                                    Some((proto_wire::TYPE_ROUTE, &route_cfg_msg))
                                } else if text.contains(proto_wire::TYPE_CLUSTER) && sent.insert("cds") {
                                    Some((proto_wire::TYPE_CLUSTER, &cluster_msg))
                                } else if text.contains(proto_wire::TYPE_ENDPOINT) && sent.insert("eds") {
                                    Some((proto_wire::TYPE_ENDPOINT, &cla_msg))
                                } else {
                                    None
                                };
                            if let Some((out_type, out_res)) = pair {
                                let resp = proto_wire::encode_discovery_response(
                                    "v15",
                                    out_type,
                                    &format!("n-{out_type}"),
                                    &[(out_type, out_res)],
                                );
                                let _ = stream.write_all(&proto_wire::h2_frame(
                                    proto_wire::FRAME_DATA,
                                    0,
                                    sid,
                                    &proto_wire::frame_grpc_message(&resp),
                                ));
                                let _ = stream.flush();
                            }
                        }
                    }
                }
            }
        });

        let xds_addr = format!("http://{addr}");
        let agent = DubboSdkAgent::start_fail_open_with(|k| match k {
            "XDS_ADDRESS" => Some(xds_addr.clone()),
            "POD_NAMESPACE" => Some("shop".to_string()),
            _ => None,
        })
        .unwrap();

        assert!(agent.xds_client.sync_once());
        assert!(agent.xds_client.is_connected());
        assert_eq!(agent.xds_client.version(), "v15");
        let _ = handle.join();

        let mut hits: HashMap<String, usize> = HashMap::new();
        for _ in 0..6 {
            let ep = agent
                .resolve_endpoint(
                    "order.shop.svc.cluster.local",
                    "/org.apache.dubbo.OrderService/Create",
                )
                .unwrap();
            assert_ne!(ep.host, "10.0.0.3");
            *hits.entry(ep.address()).or_insert(0) += 1;
        }
        assert_eq!(hits.get("10.0.0.1:50051"), Some(&4));
        assert_eq!(hits.get("10.0.0.2:50051"), Some(&2));
    }

    #[test]
    fn loads_standard_tls_bootstrap_without_channel_creds_config_and_classifies_targets() {
        let dir = unique_temp_dir("dubbo-rust-std-bs");
        let bs_path = dir.join("triple-bootstrap.json");
        fs::write(
            &bs_path,
            r#"{
              "xds_servers": [{
                "server_uri": "dubbod.dubbo-system.svc:26012",
                "channel_creds": [{"type": "tls"}],
                "server_features": ["xds_v3"]
              }],
              "node": {"id": "inherent~10.0.0.1~app.default~default.svc.cluster.local"},
              "certificate_providers": {
                "default": {
                  "plugin_name": "file_watcher",
                  "config": {
                    "certificate_file": "/etc/dubbo/proxy/cert-chain.pem",
                    "private_key_file": "/etc/dubbo/proxy/key.pem",
                    "ca_certificate_file": "/etc/dubbo/proxy/root-cert.pem"
                  }
                }
              }
            }"#,
        )
        .unwrap();

        let cfg = BootstrapConfig::load_with(|k| match k {
            "DUBBO_SDK_AGENT_BOOTSTRAP" => Some(bs_path.to_string_lossy().to_string()),
            _ => None,
        })
        .unwrap();
        assert!(cfg.tls_enabled);
        assert_eq!(cfg.cert_chain_path, "/etc/dubbo/proxy/cert-chain.pem");
        assert_eq!(cfg.root_cert_path, "/etc/dubbo/proxy/root-cert.pem");
        assert_eq!(
            DubboSdkAgent::classify_sdk_target("dubbo::protocol::triple::triple_invoker::TripleInvoker"),
            Some("dubbo-rust-triple")
        );
        assert_eq!(
            DubboSdkAgent::classify_sdk_target("xds_api::triple::Controller"),
            Some("dubml-triple-xds")
        );
        assert_eq!(DubboSdkAgent::classify_sdk_target("std::io::Read"), None);

        // Verify DubboRustInvokerBridge URI rewriting and authority preservation.
        let mut routes = HashMap::new();
        routes.insert(
            "order.shop.svc.cluster.local:50051".to_string(),
            vec![xds_client::RouteRule {
                path_prefix: "/org.apache.dubbo.OrderService/".to_string(),
                cluster_name: "c1".to_string(),
                weight: 100,
            }],
        );
        let mut eps = HashMap::new();
        eps.insert(
            "c1".to_string(),
            vec![xds_client::Endpoint {
                host: "10.40.0.12".to_string(),
                port: 50051,
                weight: 1,
                healthy: true,
            }],
        );
        let agent = DubboSdkAgent::start_fail_open_with(|k| match k {
            "DUBBO_SDK_AGENT_BOOTSTRAP" => Some(bs_path.to_string_lossy().to_string()),
            _ => None,
        })
        .unwrap();
        agent
            .xds_client
            .update_snapshot(xds_client::XdsSnapshot::new("v1".to_string(), routes, eps));
        let bridge = dubbo_adapter::DubboRustInvokerBridge::new(&agent);
        let resolved = bridge
            .resolve_uri("https://order.shop.svc.cluster.local:50051/org.apache.dubbo.OrderService/Create")
            .unwrap();
        assert_eq!(resolved.uri, "https://10.40.0.12:50051/org.apache.dubbo.OrderService/Create");
        assert_eq!(resolved.authority, "order.shop.svc.cluster.local:50051");
        assert_eq!(resolved.endpoint.address(), "10.40.0.12:50051");

        let _ = fs::remove_dir_all(&dir);
    }
}
