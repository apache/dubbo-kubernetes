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

use std::collections::BTreeMap;
use std::io::{Read, Write};
use std::net::TcpStream;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::RwLock;
use std::time::Duration;

use crate::bootstrap::BootstrapConfig;
use crate::json::{parse_json, JsonValue};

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

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RouteRule {
    pub path_prefix: String,
    pub cluster_name: String,
    pub weight: u32,
}

pub struct XdsSnapshot {
    pub version: String,
    pub routes_by_domain: BTreeMap<String, Vec<RouteRule>>,
    pub endpoints_by_cluster: BTreeMap<String, Vec<Endpoint>>,
    cursor: AtomicUsize,
}

impl XdsSnapshot {
    pub fn empty() -> Self {
        Self {
            version: String::new(),
            routes_by_domain: BTreeMap::new(),
            endpoints_by_cluster: BTreeMap::new(),
            cursor: AtomicUsize::new(0),
        }
    }

    pub fn resolve_cluster(&self, domain: &str, path: &str) -> Option<&str> {
        let rules = self
            .routes_by_domain
            .get(domain)
            .or_else(|| self.routes_by_domain.get("*"))?;
        let normalized = if path.is_empty() { "/" } else { path };
        let mut best: Option<&RouteRule> = None;
        for rule in rules {
            let prefix = if rule.path_prefix.is_empty() {
                "/"
            } else {
                rule.path_prefix.as_str()
            };
            if normalized.starts_with(prefix) {
                if best.map_or(true, |b| prefix.len() > b.path_prefix.len()) {
                    best = Some(rule);
                }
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
    snapshot: RwLock<XdsSnapshot>,
    connected: AtomicBool,
}

impl TripleXdsClient {
    pub fn new(config: BootstrapConfig) -> Self {
        Self {
            config,
            snapshot: RwLock::new(XdsSnapshot::empty()),
            connected: AtomicBool::new(false),
        }
    }

    pub fn sync_once(&self) -> bool {
        let addr = strip_scheme(&self.config.xds_server_uri);
        let version = self
            .snapshot
            .read()
            .map(|s| s.version.clone())
            .unwrap_or_default();
        let body = format!(
            "{{\"node_id\":\"{}\",\"generator\":\"triple\",\"version_info\":\"{}\"}}",
            self.config.node_id, version
        );

        let Ok(mut stream) = TcpStream::connect(addr) else {
            self.connected.store(false, Ordering::SeqCst);
            return false;
        };
        let _ = stream.set_read_timeout(Some(Duration::from_secs(5)));
        let _ = stream.set_write_timeout(Some(Duration::from_secs(5)));

        let req = format!(
            "POST /v3/discovery:triple HTTP/1.1\r\nHost: {addr}\r\nContent-Type: application/json\r\nX-Dubbo-Node-ID: {}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
            self.config.node_id,
            body.len()
        );
        if stream.write_all(req.as_bytes()).is_err() {
            self.connected.store(false, Ordering::SeqCst);
            return false;
        }
        let mut response = String::new();
        if stream.read_to_string(&mut response).is_err() {
            self.connected.store(false, Ordering::SeqCst);
            return false;
        }
        let Some((head, resp_body)) = response.split_once("\r\n\r\n") else {
            self.connected.store(false, Ordering::SeqCst);
            return false;
        };
        let status_ok = head
            .lines()
            .next()
            .and_then(|l| l.split_whitespace().nth(1))
            .and_then(|c| c.parse::<u16>().ok())
            .map_or(false, |c| (200..300).contains(&c));

        if !status_ok {
            self.connected.store(false, Ordering::SeqCst);
            return false;
        }
        let trimmed = resp_body.trim();
        if !trimmed.is_empty() && self.apply_discovery_response_json(trimmed).is_err() {
            self.connected.store(false, Ordering::SeqCst);
            return false;
        }
        self.connected.store(true, Ordering::SeqCst);
        true
    }

    pub fn apply_discovery_response_json(&self, raw_json: &str) -> Result<(), String> {
        let root = parse_json(raw_json)?;
        let version = root
            .get("version_info")
            .and_then(JsonValue::as_str)
            .unwrap_or("")
            .to_string();

        let mut routes_by_domain = BTreeMap::new();
        if let Some(routes) = root.get("routes").and_then(JsonValue::as_object) {
            for (domain, val) in routes {
                let mut parsed = Vec::new();
                if let Some(arr) = val.as_array() {
                    for item in arr {
                        let cluster = item
                            .get("cluster")
                            .and_then(JsonValue::as_str)
                            .unwrap_or("")
                            .trim();
                        if cluster.is_empty() {
                            continue;
                        }
                        let prefix = item
                            .get("path_prefix")
                            .and_then(JsonValue::as_str)
                            .unwrap_or("/")
                            .to_string();
                        let weight = item
                            .get("weight")
                            .and_then(JsonValue::as_i64)
                            .unwrap_or(100)
                            .max(1) as u32;
                        parsed.push(RouteRule {
                            path_prefix: prefix,
                            cluster_name: cluster.to_string(),
                            weight,
                        });
                    }
                }
                routes_by_domain.insert(domain.clone(), parsed);
            }
        }

        let mut endpoints_by_cluster = BTreeMap::new();
        if let Some(endpoints) = root.get("endpoints").and_then(JsonValue::as_object) {
            for (cluster, val) in endpoints {
                let mut parsed = Vec::new();
                if let Some(arr) = val.as_array() {
                    for item in arr {
                        let host = item
                            .get("host")
                            .and_then(JsonValue::as_str)
                            .unwrap_or("")
                            .trim();
                        let port = item.get("port").and_then(JsonValue::as_i64).unwrap_or(0);
                        if host.is_empty() || port <= 0 || port > u16::MAX as i64 {
                            continue;
                        }
                        let weight = item
                            .get("weight")
                            .and_then(JsonValue::as_i64)
                            .unwrap_or(1)
                            .max(1) as u32;
                        let healthy = item
                            .get("healthy")
                            .and_then(JsonValue::as_bool)
                            .unwrap_or(true);
                        parsed.push(Endpoint {
                            host: host.to_string(),
                            port: port as u16,
                            weight,
                            healthy,
                        });
                    }
                }
                endpoints_by_cluster.insert(cluster.clone(), parsed);
            }
        }

        let mut guard = self
            .snapshot
            .write()
            .map_err(|_| "snapshot lock poisoned".to_string())?;
        *guard = XdsSnapshot {
            version,
            routes_by_domain,
            endpoints_by_cluster,
            cursor: AtomicUsize::new(0),
        };
        Ok(())
    }

    pub fn resolve_target(&self, service_domain: &str, path: &str) -> Option<Endpoint> {
        let guard = self.snapshot.read().ok()?;
        let cluster = guard.resolve_cluster(service_domain, path)?;
        guard.select_endpoint(cluster)
    }

    pub fn version(&self) -> String {
        self.snapshot
            .read()
            .map(|s| s.version.clone())
            .unwrap_or_default()
    }

    pub fn is_connected(&self) -> bool {
        self.connected.load(Ordering::SeqCst)
    }
}

fn strip_scheme(uri: &str) -> &str {
    let trimmed = uri.trim();
    let without_scheme = trimmed
        .strip_prefix("http://")
        .or_else(|| trimmed.strip_prefix("https://"))
        .unwrap_or(trimmed);
    without_scheme.split('/').next().unwrap_or(without_scheme)
}
