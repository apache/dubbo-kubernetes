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

from dataclasses import dataclass
import json
import os
from pathlib import Path
from typing import Mapping, Optional

DEFAULT_XDS_ADDRESS = "dubbod.dubbo-system.svc:26012"
DEFAULT_BOOTSTRAP_PATH = "/etc/dubbo/proxy/triple-bootstrap.json"
DEFAULT_CERT_DIR = "/etc/dubbo/proxy"


def _first_non_blank(*values: Optional[str]) -> str:
    for v in values:
        if isinstance(v, str) and v.strip():
            return v.strip()
    return ""


@dataclass(frozen=True)
class BootstrapConfig:
    xds_server_uri: str
    node_id: str
    trust_domain: str
    namespace: str
    cert_chain_path: str
    private_key_path: str
    root_cert_path: str
    tls_enabled: bool

    @classmethod
    def load(cls, env: Optional[Mapping[str, str]] = None) -> "BootstrapConfig":
        src = env if env is not None else os.environ
        xds_uri = ""
        node_id = ""
        trust_domain = "cluster.local"
        namespace = "default"
        cert_chain = f"{DEFAULT_CERT_DIR}/cert-chain.pem"
        private_key = f"{DEFAULT_CERT_DIR}/key.pem"
        root_cert = f"{DEFAULT_CERT_DIR}/root-cert.pem"
        tls_enabled = True

        bootstrap_path = _first_non_blank(
            src.get("DUBBO_SDK_AGENT_BOOTSTRAP"),
            src.get("TRIPLE_XDS_BOOTSTRAP"),
            DEFAULT_BOOTSTRAP_PATH,
        )
        if bootstrap_path and Path(bootstrap_path).is_file():
            raw = json.loads(Path(bootstrap_path).read_text(encoding="utf-8"))
            servers = raw.get("xds_servers") or []
            if servers and isinstance(servers[0], dict):
                srv = servers[0]
                if isinstance(srv.get("server_uri"), str) and srv["server_uri"].strip():
                    xds_uri = srv["server_uri"].strip()
                creds = srv.get("channel_creds") or []
                if creds and isinstance(creds[0], dict):
                    cred = creds[0]
                    cred_type = cred.get("type")
                    if isinstance(cred_type, str):
                        tls_enabled = cred_type.lower() != "insecure"
                    cfg = cred.get("config")
                    if isinstance(cfg, dict):
                        cert_chain = _first_non_blank(cfg.get("certificate_file"), cert_chain)
                        private_key = _first_non_blank(cfg.get("private_key_file"), private_key)
                        root_cert = _first_non_blank(cfg.get("ca_certificate_file"), root_cert)
            node = raw.get("node")
            if isinstance(node, dict) and isinstance(node.get("id"), str) and node["id"].strip():
                node_id = node["id"].strip()
            providers = raw.get("certificate_providers")
            if isinstance(providers, dict):
                default_prov = providers.get("default")
                if isinstance(default_prov, dict) and isinstance(default_prov.get("config"), dict):
                    cfg = default_prov["config"]
                    cert_chain = _first_non_blank(cfg.get("certificate_file"), cert_chain)
                    private_key = _first_non_blank(cfg.get("private_key_file"), private_key)
                    root_cert = _first_non_blank(cfg.get("ca_certificate_file"), root_cert)

        xds_uri = _first_non_blank(xds_uri, src.get("XDS_ADDRESS"), DEFAULT_XDS_ADDRESS)
        trust_domain = _first_non_blank(src.get("TRUST_DOMAIN"), src.get("DUBBO_META_MESH_ID"), trust_domain)
        namespace = _first_non_blank(src.get("POD_NAMESPACE"), namespace)
        if not node_id:
            ip = _first_non_blank(src.get("INSTANCE_IP"), "127.0.0.1")
            node_id = f"inherent~{ip}~dubbo-app.{namespace}~{namespace}.svc.{trust_domain}"

        cert_chain = _first_non_blank(src.get("DUBBO_CERT_CHAIN"), cert_chain)
        private_key = _first_non_blank(src.get("DUBBO_PRIVATE_KEY"), private_key)
        root_cert = _first_non_blank(src.get("DUBBO_CA_ROOT_CERT"), root_cert)

        return cls(
            xds_server_uri=xds_uri,
            node_id=node_id,
            trust_domain=trust_domain,
            namespace=namespace,
            cert_chain_path=cert_chain,
            private_key_path=private_key,
            root_cert_path=root_cert,
            tls_enabled=tls_enabled,
        )
