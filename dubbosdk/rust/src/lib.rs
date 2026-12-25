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
pub mod json;
pub mod xds_client;

use std::path::Path;

use bootstrap::BootstrapConfig;
use cert_manager::{CertificateManager, PemMaterials};
use xds_client::{Endpoint, TripleXdsClient};

pub struct DubboSdkAgent {
    pub config: BootstrapConfig,
    pub cert_manager: Option<CertificateManager>,
    pub xds_client: TripleXdsClient,
}

impl DubboSdkAgent {
    pub fn start_fail_open_with<F>(getenv: F) -> Option<Self>
    where
        F: Fn(&str) -> Option<String>,
    {
        let config = BootstrapConfig::load_with(getenv).ok()?;
        let cert_manager = load_cert_manager_if_present(&config);
        let xds_client = TripleXdsClient::new(config.clone());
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
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let body = r#"{
          "version_info": "v15",
          "routes": {
            "order.shop.svc.cluster.local": [
              {"path_prefix": "/org.apache.dubbo.OrderService/", "cluster": "outbound|50051||order.shop.svc.cluster.local", "weight": 100}
            ]
          },
          "endpoints": {
            "outbound|50051||order.shop.svc.cluster.local": [
              {"host": "10.0.0.1", "port": 50051, "weight": 2, "healthy": true},
              {"host": "10.0.0.2", "port": 50051, "weight": 1, "healthy": true},
              {"host": "10.0.0.3", "port": 50051, "weight": 5, "healthy": false}
            ]
          }
        }"#;

        let handle = thread::spawn(move || {
            if let Ok((mut stream, _)) = listener.accept() {
                let mut buf = [0u8; 1024];
                let _ = stream.read(&mut buf);
                let resp = format!(
                    "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                    body.len()
                );
                let _ = stream.write_all(resp.as_bytes());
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
        let _ = fs::remove_dir_all(&dir);
    }
}
