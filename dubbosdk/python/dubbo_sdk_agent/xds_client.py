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
import threading
from typing import Dict, List, Optional
import urllib.request

from .bootstrap import BootstrapConfig
from .cert_manager import CertificateManager


@dataclass(frozen=True)
class Endpoint:
    host: str
    port: int
    weight: int = 1
    healthy: bool = True

    @property
    def address(self) -> str:
        return f"{self.host}:{self.port}"


@dataclass(frozen=True)
class RouteRule:
    path_prefix: str
    cluster_name: str
    weight: int = 100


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
        self._cursor = 0

    def resolve_cluster(self, domain: str, path: str = "/") -> Optional[str]:
        rules = self.routes_by_domain.get(domain) or self.routes_by_domain.get("*")
        if not rules:
            return None
        normalized = path or "/"
        best: Optional[RouteRule] = None
        for rule in rules:
            prefix = rule.path_prefix or "/"
            if normalized.startswith(prefix):
                if best is None or len(prefix) > len(best.path_prefix or "/"):
                    best = rule
        return best.cluster_name if best else None

    def select_endpoint(self, cluster_name: str) -> Optional[Endpoint]:
        all_eps = self.endpoints_by_cluster.get(cluster_name)
        if not all_eps:
            return None
        healthy = [ep for ep in all_eps if ep.healthy]
        if not healthy:
            return None
        total_weight = sum(max(1, ep.weight) for ep in healthy)
        with self._lock:
            slot = self._cursor % total_weight
            self._cursor += 1
        cumulative = 0
        for ep in healthy:
            cumulative += max(1, ep.weight)
            if slot < cumulative:
                return ep
        return healthy[0]


class TripleXdsClient:
    def __init__(self, config: BootstrapConfig, cert_manager: Optional[CertificateManager] = None) -> None:
        self._config = config
        self._cert_manager = cert_manager
        self._lock = threading.RLock()
        self._snapshot = XdsSnapshot()
        self._connected = False
        self._stop_event = threading.Event()
        self._poller: Optional[threading.Thread] = None

    def start(self, poll_interval_seconds: float = 15.0) -> None:
        if poll_interval_seconds <= 0 or self._poller is not None:
            return

        def _loop() -> None:
            self.sync_once()
            while not self._stop_event.wait(poll_interval_seconds):
                self.sync_once()

        self._poller = threading.Thread(target=_loop, name="dubbo-sdk-agent-xds", daemon=True)
        self._poller.start()

    def sync_once(self) -> bool:
        try:
            url = build_discovery_url(self._config.xds_server_uri, self._config.tls_enabled)
            payload = json.dumps(
                {
                    "node_id": self._config.node_id,
                    "generator": "triple",
                    "version_info": self.snapshot.version,
                }
            ).encode("utf-8")
            req = urllib.request.Request(
                url,
                data=payload,
                method="POST",
                headers={
                    "content-type": "application/json",
                    "x-dubbo-node-id": self._config.node_id,
                },
            )
            ssl_ctx = self._cert_manager.ssl_context if (url.startswith("https://") and self._cert_manager) else None
            handlers: list[urllib.request.BaseHandler] = [urllib.request.ProxyHandler({})]
            if ssl_ctx is not None:
                handlers.append(urllib.request.HTTPSHandler(context=ssl_ctx))
            opener = urllib.request.build_opener(*handlers)
            with opener.open(req, timeout=5) as resp:
                if 200 <= resp.status < 300:
                    body = resp.read().decode("utf-8").strip()
                    if body:
                        self.apply_discovery_response_json(body)
                    with self._lock:
                        self._connected = True
                    return True
        except Exception:
            pass
        with self._lock:
            self._connected = False
        return False

    def apply_discovery_response_json(self, raw_json: str) -> None:
        data = json.loads(raw_json)
        version = data.get("version_info") if isinstance(data.get("version_info"), str) else self.snapshot.version
        routes: Dict[str, List[RouteRule]] = {}
        for domain, rules in (data.get("routes") or {}).items():
            if not isinstance(rules, list):
                continue
            parsed: List[RouteRule] = []
            for r in rules:
                if isinstance(r, dict) and isinstance(r.get("cluster"), str) and r["cluster"].strip():
                    parsed.append(
                        RouteRule(
                            path_prefix=r.get("path_prefix") if isinstance(r.get("path_prefix"), str) else "/",
                            cluster_name=r["cluster"],
                            weight=int(r.get("weight", 100)),
                        )
                    )
            routes[str(domain)] = parsed

        endpoints: Dict[str, List[Endpoint]] = {}
        for cluster, eps in (data.get("endpoints") or {}).items():
            if not isinstance(eps, list):
                continue
            parsed_eps: List[Endpoint] = []
            for ep in eps:
                if isinstance(ep, dict) and isinstance(ep.get("host"), str) and int(ep.get("port", 0)) > 0:
                    parsed_eps.append(
                        Endpoint(
                            host=ep["host"],
                            port=int(ep["port"]),
                            weight=int(ep.get("weight", 1)),
                            healthy=bool(ep.get("healthy", True)),
                        )
                    )
            endpoints[str(cluster)] = parsed_eps

        with self._lock:
            self._snapshot = XdsSnapshot(version=version, routes_by_domain=routes, endpoints_by_cluster=endpoints)

    def resolve_target(self, service_domain: str, path: str = "/") -> Optional[Endpoint]:
        snap = self.snapshot
        cluster = snap.resolve_cluster(service_domain, path)
        if not cluster:
            return None
        return snap.select_endpoint(cluster)

    @property
    def snapshot(self) -> XdsSnapshot:
        with self._lock:
            return self._snapshot

    @property
    def connected(self) -> bool:
        with self._lock:
            return self._connected

    def close(self) -> None:
        self._stop_event.set()


def build_discovery_url(raw_uri: str, tls_enabled: bool) -> str:
    trimmed = raw_uri.strip()
    if trimmed.startswith("http://") or trimmed.startswith("https://"):
        return trimmed if trimmed.endswith("/v3/discovery:triple") else f"{trimmed}/v3/discovery:triple"
    scheme = "https://" if tls_enabled else "http://"
    return f"{scheme}{trimmed}/v3/discovery:triple"
