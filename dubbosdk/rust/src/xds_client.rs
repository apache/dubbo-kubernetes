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

use std::collections::{BTreeSet, HashMap};
use std::fs;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, RwLock};
use std::time::Duration;

use crate::bootstrap::BootstrapConfig;
use crate::cert_manager::CertificateManager;
use crate::proto_wire::{self, H2GrpcAdsStream};

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RouteRule {
    pub path_prefix: String,
    pub cluster_name: String,
    pub weight: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Endpoint {
    pub host: String,
    pub port: u16,
    pub weight: u32,
    pub healthy: bool,
}

impl Endpoint {
    pub fn address(&self) -> String {
        format!("{}:{}", self.host, self.port)
    }
}

pub struct XdsSnapshot {
    pub version: String,
    pub routes_by_domain: HashMap<String, Vec<RouteRule>>,
    pub endpoints_by_cluster: HashMap<String, Vec<Endpoint>>,
    cursor: AtomicUsize,
}

impl XdsSnapshot {
    pub fn empty() -> Self {
        Self {
            version: String::new(),
            routes_by_domain: HashMap::new(),
            endpoints_by_cluster: HashMap::new(),
            cursor: AtomicUsize::new(0),
        }
    }

    pub fn new(
        version: String,
        routes_by_domain: HashMap<String, Vec<RouteRule>>,
        endpoints_by_cluster: HashMap<String, Vec<Endpoint>>,
    ) -> Self {
        Self {
            version,
            routes_by_domain,
            endpoints_by_cluster,
            cursor: AtomicUsize::new(0),
        }
    }

    pub fn resolve_cluster(&self, domain: &str, path: &str) -> Option<&str> {
        let rules = self
            .routes_by_domain
            .get(domain)
            .or_else(|| {
                domain
                    .rsplit_once(':')
                    .and_then(|(host, _)| self.routes_by_domain.get(host))
            })
            .or_else(|| self.routes_by_domain.get("*"))?;
        let normalized = if path.is_empty() { "/" } else { path };
        let mut best: Option<&RouteRule> = None;
        for rule in rules {
            let prefix = if rule.path_prefix.is_empty() {
                "/"
            } else {
                rule.path_prefix.as_str()
            };
            if normalized.starts_with(prefix)
                && best.map_or(true, |b| prefix.len() > b.path_prefix.len())
            {
                best = Some(rule);
            }
        }
        best.map(|r| r.cluster_name.as_str())
    }

    pub fn select_endpoint(&self, cluster_name: &str) -> Option<Endpoint> {
        let all = self.endpoints_by_cluster.get(cluster_name)?;
        let healthy: Vec<&Endpoint> = all.iter().filter(|ep| ep.healthy).collect();
        if healthy.is_empty() {
            return None;
        }
        let total_weight: usize = healthy.iter().map(|ep| ep.weight.max(1) as usize).sum();
        let slot = self.cursor.fetch_add(1, Ordering::Relaxed) % total_weight;
        let mut cumulative = 0usize;
        for ep in &healthy {
            cumulative += ep.weight.max(1) as usize;
            if slot < cumulative {
                return Some((*ep).clone());
            }
        }
        Some(healthy[0].clone())
    }
}

pub struct TripleXdsClient {
    config: BootstrapConfig,
    cert_manager: Option<Arc<CertificateManager>>,
    snapshot: RwLock<XdsSnapshot>,
    connected: AtomicBool,
    listener_names: RwLock<Vec<String>>,
}

impl TripleXdsClient {
    pub fn new(config: BootstrapConfig) -> Self {
        Self::with_cert_manager(config, None)
    }

    pub fn with_cert_manager(
        config: BootstrapConfig,
        cert_manager: Option<Arc<CertificateManager>>,
    ) -> Self {
        Self {
            config,
            cert_manager,
            snapshot: RwLock::new(XdsSnapshot::empty()),
            connected: AtomicBool::new(false),
            listener_names: RwLock::new(Vec::new()),
        }
    }

    pub fn set_listener_names(&self, names: Vec<String>) {
        if let Ok(mut guard) = self.listener_names.write() {
            *guard = names;
        }
    }

    pub fn update_snapshot(&self, next: XdsSnapshot) {
        if let Ok(mut guard) = self.snapshot.write() {
            *guard = next;
        }
    }

    pub fn is_connected(&self) -> bool {
        self.connected.load(Ordering::Relaxed)
    }

    pub fn version(&self) -> String {
        self.snapshot
            .read()
            .map(|s| s.version.clone())
            .unwrap_or_default()
    }

    pub fn resolve_target(&self, domain: &str, path: &str) -> Option<Endpoint> {
        let guard = self.snapshot.read().ok()?;
        let cluster = guard.resolve_cluster(domain, path)?;
        guard.select_endpoint(cluster)
    }

    pub fn list_healthy_endpoints(&self, domain: &str, path: &str) -> Vec<Endpoint> {
        let guard = match self.snapshot.read() {
            Ok(g) => g,
            Err(_) => return Vec::new(),
        };
        let cluster = match guard.resolve_cluster(domain, path) {
            Some(c) => c,
            None => return Vec::new(),
        };
        guard
            .endpoints_by_cluster
            .get(cluster)
            .map(|eps| eps.iter().filter(|e| e.healthy).cloned().collect())
            .unwrap_or_default()
    }

    pub fn sync_once(&self) -> bool {
        let raw_uri = self.config.xds_server_uri.trim();
        let use_tls = if raw_uri.starts_with("http://") {
            false
        } else if raw_uri.starts_with("https://") {
            true
        } else {
            self.config.tls_enabled
        };
        let addr = strip_scheme(raw_uri);
        let stream_res = if use_tls {
            let server_name = extract_host(&addr);
            match self.load_tls_materials() {
                Ok((root_pem, cert_pem, key_pem)) => H2GrpcAdsStream::connect_tls(
                    &addr,
                    &server_name,
                    &root_pem,
                    &cert_pem,
                    &key_pem,
                    Duration::from_secs(5),
                ),
                Err(e) => Err(std::io::Error::new(std::io::ErrorKind::InvalidData, e)),
            }
        } else {
            H2GrpcAdsStream::connect(&addr, Duration::from_secs(5))
        };

        let mut stream = match stream_res {
            Ok(s) => s,
            Err(_) => {
                self.connected.store(false, Ordering::Relaxed);
                return false;
            }
        };

        let subscribed = self
            .listener_names
            .read()
            .map(|v| v.clone())
            .unwrap_or_default();

        let result = self.run_ads_roundtrip(&mut stream, &subscribed);
        stream.close();
        match result {
            Ok(next) => {
                self.update_snapshot(next);
                self.connected.store(true, Ordering::Relaxed);
                true
            }
            Err(_) => {
                self.connected.store(false, Ordering::Relaxed);
                false
            }
        }
    }

    fn run_ads_roundtrip(
        &self,
        stream: &mut H2GrpcAdsStream,
        listener_names: &[String],
    ) -> Result<XdsSnapshot, String> {
        let mut last_version = self.version();
        let mut routes_by_domain: HashMap<String, Vec<RouteRule>> = HashMap::new();
        let mut endpoints_by_cluster: HashMap<String, Vec<Endpoint>> = HashMap::new();
        let mut rds_names: BTreeSet<String> = BTreeSet::new();

        // 1. LDS
        let lds_resp = self.send_and_recv(stream, proto_wire::TYPE_LISTENER, listener_names)?;
        if !lds_resp.version_info.is_empty() {
            last_version = lds_resp.version_info;
        }
        for res in &lds_resp.resources {
            let (_, rds, inline) = proto_wire::decode_listener(&res.value)?;
            rds_names.extend(rds);
            for map in inline {
                for (d, rules) in map {
                    routes_by_domain.entry(d).or_default().extend(rules);
                }
            }
        }

        // 2. RDS
        if !rds_names.is_empty() {
            let names: Vec<String> = rds_names.into_iter().collect();
            let rds_resp = self.send_and_recv(stream, proto_wire::TYPE_ROUTE, &names)?;
            if !rds_resp.version_info.is_empty() {
                last_version = rds_resp.version_info;
            }
            for res in &rds_resp.resources {
                let map = proto_wire::decode_route_configuration(&res.value)?;
                for (d, rules) in map {
                    routes_by_domain.entry(d).or_default().extend(rules);
                }
            }
        }

        // 3. CDS -> 4. EDS
        let mut clusters: BTreeSet<String> = BTreeSet::new();
        for rules in routes_by_domain.values() {
            for r in rules {
                if !r.cluster_name.is_empty() {
                    clusters.insert(r.cluster_name.clone());
                }
            }
        }
        if !clusters.is_empty() {
            let cnames: Vec<String> = clusters.into_iter().collect();
            let cds_resp = self.send_and_recv(stream, proto_wire::TYPE_CLUSTER, &cnames)?;
            let mut eds_names: BTreeSet<String> = BTreeSet::new();
            for res in &cds_resp.resources {
                let (_, eds_svc) = proto_wire::decode_cluster(&res.value)?;
                if !eds_svc.is_empty() {
                    eds_names.insert(eds_svc);
                }
            }
            if !eds_names.is_empty() {
                let enames: Vec<String> = eds_names.into_iter().collect();
                let eds_resp = self.send_and_recv(stream, proto_wire::TYPE_ENDPOINT, &enames)?;
                if !eds_resp.version_info.is_empty() {
                    last_version = eds_resp.version_info;
                }
                for res in &eds_resp.resources {
                    let (cname, eps) = proto_wire::decode_cluster_load_assignment(&res.value)?;
                    if !cname.is_empty() {
                        endpoints_by_cluster.insert(cname, eps);
                    }
                }
            }
        }

        Ok(XdsSnapshot::new(
            last_version,
            routes_by_domain,
            endpoints_by_cluster,
        ))
    }

    fn send_and_recv(
        &self,
        stream: &mut H2GrpcAdsStream,
        type_url: &str,
        resource_names: &[String],
    ) -> Result<proto_wire::DiscoveryResponse, String> {
        let req = proto_wire::encode_discovery_request(
            "",
            &self.config.node_id,
            &self.config.namespace,
            resource_names,
            type_url,
            "",
        );
        stream.send_message(&req).map_err(|e| e.to_string())?;
        loop {
            let raw = stream.recv_message().map_err(|e| e.to_string())?;
            let resp = proto_wire::decode_discovery_response(&raw)?;
            if resp.type_url == type_url {
                let ack = proto_wire::encode_discovery_request(
                    &resp.version_info,
                    &self.config.node_id,
                    &self.config.namespace,
                    resource_names,
                    type_url,
                    &resp.nonce,
                );
                let _ = stream.send_message(&ack);
                return Ok(resp);
            }
        }
    }
}

fn extract_host(addr: &str) -> String {
    if let Some(rest) = addr.strip_prefix('[') {
        if let Some(end) = rest.find(']') {
            return rest[..end].to_string();
        }
    }
    match addr.rsplit_once(':') {
        Some((host, _)) if !host.is_empty() => host.to_string(),
        _ => addr.to_string(),
    }
}

impl TripleXdsClient {
    fn load_tls_materials(&self) -> Result<(Vec<u8>, Vec<u8>, Vec<u8>), String> {
        if let Some(cm) = &self.cert_manager {
            let _ = cm.reload_if_changed();
            let mats = cm.materials()?;
            return Ok((mats.root_cert_pem, mats.cert_chain_pem, mats.private_key_pem));
        }
        let root = fs::read(&self.config.root_cert_path)
            .map_err(|e| format!("read root cert {}: {e}", self.config.root_cert_path))?;
        let cert = fs::read(&self.config.cert_chain_path)
            .map_err(|e| format!("read cert chain {}: {e}", self.config.cert_chain_path))?;
        let key = fs::read(&self.config.private_key_path)
            .map_err(|e| format!("read private key {}: {e}", self.config.private_key_path))?;
        Ok((root, cert, key))
    }
}

fn strip_scheme(raw: &str) -> String {
    let trimmed = raw.trim().trim_end_matches('/');
    trimmed
        .strip_prefix("https://")
        .or_else(|| trimmed.strip_prefix("http://"))
        .unwrap_or(trimmed)
        .to_string()
}
