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

use std::env;
use std::fs;
use std::path::Path;

use crate::json::{parse_json, JsonValue};

pub const DEFAULT_XDS_ADDRESS: &str = "dubbod.dubbo-system.svc:26012";
pub const DEFAULT_BOOTSTRAP_PATH: &str = "/etc/dubbo/proxy/triple-bootstrap.json";
pub const DEFAULT_CERT_DIR: &str = "/etc/dubbo/proxy";

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct BootstrapConfig {
    pub xds_server_uri: String,
    pub node_id: String,
    pub trust_domain: String,
    pub namespace: String,
    pub cert_chain_path: String,
    pub private_key_path: String,
    pub root_cert_path: String,
    pub tls_enabled: bool,
}

impl BootstrapConfig {
    pub fn load() -> Result<Self, String> {
        Self::load_with(|k| env::var(k).ok())
    }

    pub fn load_with<F>(getenv: F) -> Result<Self, String>
    where
        F: Fn(&str) -> Option<String>,
    {
        let mut xds_uri = String::new();
        let mut node_id = String::new();
        let mut trust_domain = "cluster.local".to_string();
        let mut namespace = "default".to_string();
        let mut cert_chain = format!("{DEFAULT_CERT_DIR}/cert-chain.pem");
        let mut private_key = format!("{DEFAULT_CERT_DIR}/key.pem");
        let mut root_cert = format!("{DEFAULT_CERT_DIR}/root-cert.pem");
        let mut tls_enabled = true;

        let bootstrap_path = first_non_blank(&[
            getenv("DUBBO_SDK_AGENT_BOOTSTRAP"),
            getenv("TRIPLE_XDS_BOOTSTRAP"),
            Some(DEFAULT_BOOTSTRAP_PATH.to_string()),
        ]);

        if !bootstrap_path.is_empty() && Path::new(&bootstrap_path).is_file() {
            let content = fs::read_to_string(&bootstrap_path)
                .map_err(|e| format!("read bootstrap {bootstrap_path}: {e}"))?;
            let root = parse_json(&content)?;
            if let Some(servers) = root.get("xds_servers").and_then(JsonValue::as_array) {
                if let Some(srv) = servers.first() {
                    if let Some(uri) = srv.get("server_uri").and_then(JsonValue::as_str) {
                        if !uri.trim().is_empty() {
                            xds_uri = uri.trim().to_string();
                        }
                    }
                    if let Some(creds) = srv.get("channel_creds").and_then(JsonValue::as_array) {
                        if let Some(cred) = creds.first() {
                            if let Some(t) = cred.get("type").and_then(JsonValue::as_str) {
                                tls_enabled = !t.eq_ignore_ascii_case("insecure");
                            }
                            if let Some(cfg) = cred.get("config") {
                                apply_cert_cfg(cfg, &mut cert_chain, &mut private_key, &mut root_cert);
                            }
                        }
                    }
                }
            }
            if let Some(id) = root
                .get("node")
                .and_then(|n| n.get("id"))
                .and_then(JsonValue::as_str)
            {
                if !id.trim().is_empty() {
                    node_id = id.trim().to_string();
                }
            }
            if let Some(cfg) = root
                .get("certificate_providers")
                .and_then(|p| p.get("default"))
                .and_then(|d| d.get("config"))
            {
                apply_cert_cfg(cfg, &mut cert_chain, &mut private_key, &mut root_cert);
            }
        }

        xds_uri = first_non_blank(&[
            Some(xds_uri),
            getenv("XDS_ADDRESS"),
            Some(DEFAULT_XDS_ADDRESS.to_string()),
        ]);
        trust_domain = first_non_blank(&[
            getenv("TRUST_DOMAIN"),
            getenv("DUBBO_META_MESH_ID"),
            Some(trust_domain),
        ]);
        namespace = first_non_blank(&[getenv("POD_NAMESPACE"), Some(namespace)]);
        if node_id.is_empty() {
            let ip = first_non_blank(&[getenv("INSTANCE_IP"), Some("127.0.0.1".to_string())]);
            node_id = format!("inherent~{ip}~dubbo-app.{namespace}~{namespace}.svc.{trust_domain}");
        }
        cert_chain = first_non_blank(&[getenv("DUBBO_CERT_CHAIN"), Some(cert_chain)]);
        private_key = first_non_blank(&[getenv("DUBBO_PRIVATE_KEY"), Some(private_key)]);
        root_cert = first_non_blank(&[getenv("DUBBO_CA_ROOT_CERT"), Some(root_cert)]);

        Ok(Self {
            xds_server_uri: xds_uri,
            node_id,
            trust_domain,
            namespace,
            cert_chain_path: cert_chain,
            private_key_path: private_key,
            root_cert_path: root_cert,
            tls_enabled,
        })
    }
}

fn apply_cert_cfg(
    cfg: &JsonValue,
    cert_chain: &mut String,
    private_key: &mut String,
    root_cert: &mut String,
) {
    if let Some(v) = cfg.get("certificate_file").and_then(JsonValue::as_str) {
        if !v.trim().is_empty() {
            *cert_chain = v.trim().to_string();
        }
    }
    if let Some(v) = cfg.get("private_key_file").and_then(JsonValue::as_str) {
        if !v.trim().is_empty() {
            *private_key = v.trim().to_string();
        }
    }
    if let Some(v) = cfg.get("ca_certificate_file").and_then(JsonValue::as_str) {
        if !v.trim().is_empty() {
            *root_cert = v.trim().to_string();
        }
    }
}

fn first_non_blank(vals: &[Option<String>]) -> String {
    for v in vals {
        if let Some(s) = v {
            let trimmed = s.trim();
            if !trimmed.is_empty() {
                return trimmed.to_string();
            }
        }
    }
    String::new()
}
