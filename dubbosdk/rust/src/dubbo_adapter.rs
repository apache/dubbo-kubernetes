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

use crate::cert_manager::PemMaterials;
use crate::xds_client::Endpoint;
use crate::DubboSdkAgent;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ResolvedInvocation {
    pub uri: String,
    pub authority: String,
    pub endpoint: Endpoint,
    pub has_mtls: bool,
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

    pub fn mtls_materials(&self) -> Option<PemMaterials> {
        self.agent.cert_materials()
    }
}
