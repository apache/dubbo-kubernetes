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
import threading
from typing import Dict, List, Optional, Sequence, Tuple
from urllib.parse import urlparse

from .bootstrap import BootstrapConfig
from .cert_manager import CertificateManager
from . import proto_wire


@dataclass(frozen=True)
class RouteRule:
    path_prefix: str
    cluster_name: str
    weight: int = 100


@dataclass(frozen=True)
class Endpoint:
    host: str
    port: int
    weight: int = 1
    healthy: bool = True

    @property
    def address(self) -> str:
        return f"{self.host}:{self.port}"


class XdsSnapshot:
    def __init__(
        self,
        version: str = "",
        routes_by_domain: Optional[Dict[str, List[RouteRule]]] = None,
        endpoints_by_cluster: Optional[Dict[str, List[Endpoint]]] = None,
    ) -> None:
        self.version = version
        self.routes_by_domain = dict(routes_by_domain or {})
        self.endpoints_by_cluster = dict(endpoints_by_cluster or {})
        self._lock = threading.Lock()
        self._rr: Dict[str, int] = {}

    def resolve_cluster(self, domain: str, path: str = "/") -> Optional[str]:
        rules = self.routes_by_domain.get(domain)
        if not rules and ":" in domain:
            rules = self.routes_by_domain.get(domain.rsplit(":", 1)[0])
        if not rules:
            rules = self.routes_by_domain.get("*", [])
        matching = [r for r in rules if not r.path_prefix or path.startswith(r.path_prefix)]
        if not matching:
            return None
        if len(matching) == 1:
            return matching[0].cluster_name

        total = sum(max(1, r.weight) for r in matching)
        key = f"route:{domain}"
        with self._lock:
            idx = self._rr.get(key, 0) % total
            self._rr[key] = self._rr.get(key, 0) + 1
        cursor = 0
        for r in matching:
            cursor += max(1, r.weight)
            if idx < cursor:
                return r.cluster_name
        return matching[0].cluster_name

    def select_endpoint(self, cluster: str) -> Optional[Endpoint]:
        raw = self.endpoints_by_cluster.get(cluster, [])
        healthy = [ep for ep in raw if ep.healthy]
        if not healthy:
            return None
        total = sum(max(1, ep.weight) for ep in healthy)
        key = f"ep:{cluster}"
        with self._lock:
            idx = self._rr.get(key, 0) % total
            self._rr[key] = self._rr.get(key, 0) + 1
        cursor = 0
        for ep in healthy:
            cursor += max(1, ep.weight)
            if idx < cursor:
                return ep
        return healthy[0]


class TripleXdsClient:
    def __init__(self, config: BootstrapConfig, cert_manager: Optional[CertificateManager]) -> None:
        self._config = config
        self._cert_manager = cert_manager
        self._lock = threading.RLock()
        self._snapshot = XdsSnapshot()
        self._connected = False
        self._listener_names: List[str] = []
        self._stop_event = threading.Event()
        self._poller: Optional[threading.Thread] = None

    @property
    def snapshot(self) -> XdsSnapshot:
        with self._lock:
            return self._snapshot

    @property
    def connected(self) -> bool:
        with self._lock:
            return self._connected

    def set_listener_names(self, names: Sequence[str]) -> None:
        with self._lock:
            self._listener_names = list(names)

    def update_snapshot(self, snapshot: XdsSnapshot) -> None:
        with self._lock:
            self._snapshot = snapshot

    def start(self, initial_backoff_seconds: float = 0.1) -> None:
        if self._poller is not None:
            return
        min_backoff = min(max(0.05, initial_backoff_seconds), 5.0)

        def _loop() -> None:
            backoff = min_backoff
            while not self._stop_event.is_set():
                ok = self.sync_once()
                wait_for = 5.0 if ok else backoff
                if self._stop_event.wait(wait_for):
                    return
                backoff = min_backoff if ok else min(backoff * 2.0, 5.0)

        self._poller = threading.Thread(target=_loop, name="dubbo-sdk-agent-xds", daemon=True)
        self._poller.start()

    def sync_once(self, timeout_seconds: float = 5.0) -> bool:
        stream: Optional[proto_wire.H2GrpcAdsStream] = None
        try:
            host, port, use_tls = parse_ads_target(self._config.xds_server_uri, self._config.tls_enabled)
            ssl_ctx = self._cert_manager.ssl_context if (use_tls and self._cert_manager) else None
            stream = proto_wire.H2GrpcAdsStream(host, port, use_tls, ssl_ctx, timeout=timeout_seconds)

            with self._lock:
                listener_names = list(self._listener_names)
                last_version = self._snapshot.version

            def send_and_recv(type_url: str, resource_names: Sequence[str]) -> Dict[str, object]:
                req = proto_wire.encode_discovery_request(
                    node_id=self._config.node_id,
                    namespace=self._config.namespace,
                    resource_names=resource_names,
                    type_url=type_url,
                )
                stream.send_message(req)
                while True:
                    raw = stream.recv_message()
                    resp = proto_wire.decode_discovery_response(raw)
                    if resp["type_url"] == type_url:
                        ack = proto_wire.encode_discovery_request(
                            version_info=str(resp["version_info"]),
                            node_id=self._config.node_id,
                            namespace=self._config.namespace,
                            resource_names=resource_names,
                            type_url=type_url,
                            response_nonce=str(resp["nonce"]),
                        )
                        stream.send_message(ack)
                        return resp

            routes_by_domain: Dict[str, List[RouteRule]] = {}
            endpoints_by_cluster: Dict[str, List[Endpoint]] = {}
            rds_names: set[str] = set()

            # 1. LDS
            lds_resp = send_and_recv(proto_wire.TYPE_LISTENER, listener_names)
            if lds_resp["version_info"]:
                last_version = str(lds_resp["version_info"])
            for _, res_bytes in lds_resp["resources"]:  # type: ignore[index]
                _, rds, inline_list = proto_wire.decode_listener(res_bytes)
                rds_names.update(rds)
                for inline_map in inline_list:
                    for domain, rules in inline_map.items():
                        routes_by_domain.setdefault(domain, []).extend(
                            RouteRule(path_prefix=p, cluster_name=c, weight=w) for p, c, w in rules
                        )

            # 2. RDS
            if rds_names:
                rds_resp = send_and_recv(proto_wire.TYPE_ROUTE, sorted(rds_names))
                if rds_resp["version_info"]:
                    last_version = str(rds_resp["version_info"])
                for _, res_bytes in rds_resp["resources"]:  # type: ignore[index]
                    rmap = proto_wire.decode_route_configuration(res_bytes)
                    for domain, rules in rmap.items():
                        routes_by_domain.setdefault(domain, []).extend(
                            RouteRule(path_prefix=p, cluster_name=c, weight=w) for p, c, w in rules
                        )

            # 3. CDS -> 4. EDS
            clusters = sorted({r.cluster_name for rules in routes_by_domain.values() for r in rules if r.cluster_name})
            if clusters:
                cds_resp = send_and_recv(proto_wire.TYPE_CLUSTER, clusters)
                eds_names: set[str] = set()
                for _, res_bytes in cds_resp["resources"]:  # type: ignore[index]
                    _, eds_svc = proto_wire.decode_cluster(res_bytes)
                    if eds_svc:
                        eds_names.add(eds_svc)
                if eds_names:
                    eds_resp = send_and_recv(proto_wire.TYPE_ENDPOINT, sorted(eds_names))
                    if eds_resp["version_info"]:
                        last_version = str(eds_resp["version_info"])
                    for _, res_bytes in eds_resp["resources"]:  # type: ignore[index]
                        cname, eps = proto_wire.decode_cluster_load_assignment(res_bytes)
                        if cname:
                            endpoints_by_cluster[cname] = [
                                Endpoint(host=h, port=p, weight=w, healthy=hl) for h, p, w, hl in eps
                            ]

            with self._lock:
                self._snapshot = XdsSnapshot(last_version, routes_by_domain, endpoints_by_cluster)
                self._connected = True
            return True
        except Exception:
            with self._lock:
                self._connected = False
            return False
        finally:
            if stream is not None:
                stream.close()

    def resolve_target(self, domain: str, path: str = "/") -> Optional[Endpoint]:
        snap = self.snapshot
        cluster = snap.resolve_cluster(domain, path)
        if not cluster:
            return None
        return snap.select_endpoint(cluster)

    def close(self) -> None:
        self._stop_event.set()
        with self._lock:
            self._connected = False


def parse_ads_target(raw_uri: str, tls_enabled: bool) -> Tuple[str, int, bool]:
    trimmed = (raw_uri or "").strip().rstrip("/")
    if trimmed.startswith("http://"):
        parsed = urlparse(trimmed)
        return parsed.hostname or "127.0.0.1", parsed.port or 80, False
    if trimmed.startswith("https://"):
        parsed = urlparse(trimmed)
        return parsed.hostname or "127.0.0.1", parsed.port or 443, True
    parsed = urlparse(("https://" if tls_enabled else "http://") + trimmed)
    default_port = 26012 if tls_enabled else 15010
    return parsed.hostname or "127.0.0.1", parsed.port or default_port, tls_enabled
