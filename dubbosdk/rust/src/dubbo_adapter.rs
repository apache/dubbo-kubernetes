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

//! Apache Dubbo-rust (`dubbo::protocol::triple::TripleInvoker` / `TripleClient`)
//! URI resolution and mTLS credential bridge.
//!
//! Full Tokio/Rustls Triple data-plane streaming is implemented in the sibling
//! `github.com/dubml/xds-api/triple` (`xds-client` + `dubml/triple`) crate; this
//! zero-dependency adapter shares the exact same `triple-bootstrap.json` and
//! `/service.discovery.v1.AggregatedDiscoveryService/StreamAggregatedResources`
//! contract for lightweight workload integration.

use std::time::Duration;

use crate::cert_manager::PemMaterials;
use crate::proto_wire::H2GrpcAdsStream;
use crate::xds_client::Endpoint;
use crate::DubboSdkAgent;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ResolvedInvocation {
    pub uri: String,
    pub authority: String,
    pub endpoint: Endpoint,
    pub has_mtls: bool,
}

/// Directory view mirroring Apache Dubbo-rust's `dubbo::directory::Directory`
/// service URL discovery contract.
pub struct DubboRustRegistryDirectory<'a> {
    agent: &'a DubboSdkAgent,
}

impl<'a> DubboRustRegistryDirectory<'a> {
    pub fn new(agent: &'a DubboSdkAgent) -> Self {
        Self { agent }
    }

    /// Returns all currently healthy Triple service URLs (`tri://<ip>:<port>/<service>`)
    /// discovered via live dubbod ADS for a logical service domain.
    pub fn service_urls(&self, service_domain: &str, service_name: &str) -> Vec<String> {
        let host_only = service_domain
            .rsplit_once(':')
            .map(|(h, _)| h)
            .unwrap_or(service_domain);
        let mut eps = self.agent.xds_client.list_healthy_endpoints(service_domain, "/");
        if eps.is_empty() {
            eps = self.agent.xds_client.list_healthy_endpoints(host_only, "/");
        }
        let svc = service_name.trim_start_matches('/');
        let tls_suffix = if self.agent.cert_materials().is_some() {
            "?ssl-enabled=true"
        } else {
            ""
        };
        eps.into_iter()
            .map(|ep| format!("tri://{}/{svc}{tls_suffix}", ep.address()))
            .collect()
    }
}

pub struct DubboRustInvokerBridge<'a> {
    agent: &'a DubboSdkAgent,
}

impl<'a> DubboRustInvokerBridge<'a> {
    pub fn new(agent: &'a DubboSdkAgent) -> Self {
        Self { agent }
    }

    /// Resolves a Triple service URI (e.g. `https://order.shop.svc.cluster.local:50051/org.apache.dubbo.OrderService/Create`)
    /// through the active xDS snapshot into a concrete endpoint URI while preserving `:authority`.
    pub fn resolve_uri(&self, raw_uri: &str) -> Option<ResolvedInvocation> {
        let (scheme, rest) = match raw_uri.split_once("://") {
            Some((s, r)) => (s, r),
            None => ("http", raw_uri),
        };
        let (authority, path) = match rest.find('/') {
            Some(idx) => (&rest[..idx], &rest[idx..]),
            None => (rest, "/"),
        };
        if authority.is_empty() {
            return None;
        }
        let host_only = authority
            .rsplit_once(':')
            .map(|(h, _)| h)
            .unwrap_or(authority);
        let endpoint = self
            .agent
            .resolve_endpoint(authority, path)
            .or_else(|| self.agent.resolve_endpoint(host_only, path))?;

        let rewritten_uri = format!("{scheme}://{}{path}", endpoint.address());
        let has_mtls = self.agent.cert_materials().is_some();
        Some(ResolvedInvocation {
            uri: rewritten_uri,
            authority: authority.to_string(),
            endpoint,
            has_mtls,
        })
    }

    /// Executes a unary Triple/gRPC HTTP/2 RPC over mTLS (when workload certs are loaded
    /// or `https://` is used) to the xDS-resolved backend while preserving `:authority` and TLS SNI.
    pub fn invoke_unary(
        &self,
        raw_uri: &str,
        content_type: &str,
        req_payload: &[u8],
        timeout: Duration,
    ) -> Result<Vec<u8>, String> {
        let resolved = self
            .resolve_uri(raw_uri)
            .ok_or_else(|| format!("no xDS endpoint resolved for {raw_uri}"))?;
        let path = raw_uri
            .split_once("://")
            .map(|(_, r)| r)
            .unwrap_or(raw_uri)
            .find('/')
            .map(|idx| {
                let rest = raw_uri.split_once("://").map(|(_, r)| r).unwrap_or(raw_uri);
                &rest[idx..]
            })
            .unwrap_or("/");
        let sni = resolved
            .authority
            .rsplit_once(':')
            .map(|(h, _)| h)
            .unwrap_or(&resolved.authority);

        let use_tls = raw_uri.starts_with("https://") || resolved.has_mtls;
        let mut stream = if use_tls {
            if let Some(cm) = &self.agent.cert_manager {
                let _ = cm.reload_if_changed();
            }
            let mats = self
                .agent
                .cert_materials()
                .ok_or_else(|| "missing mTLS certificate materials".to_string())?;
            H2GrpcAdsStream::connect_tls_with_headers(
                &resolved.endpoint.address(),
                sni,
                &resolved.authority,
                path,
                content_type,
                &mats.root_cert_pem,
                &mats.cert_chain_pem,
                &mats.private_key_pem,
                timeout,
            )
            .map_err(|e| format!("mTLS Triple connect failed: {e}"))?
        } else {
            H2GrpcAdsStream::connect_with_headers(
                &resolved.endpoint.address(),
                &resolved.authority,
                path,
                content_type,
                timeout,
            )
            .map_err(|e| format!("Triple connect failed: {e}"))?
        };

        stream
            .send_message_with_end(req_payload, true)
            .map_err(|e| format!("send Triple request: {e}"))?;
        let resp = stream
            .recv_message()
            .map_err(|e| format!("recv Triple response: {e}"))?;
        Ok(resp)
    }

    pub fn mtls_materials(&self) -> Option<PemMaterials> {
        self.agent.cert_materials()
    }
}
