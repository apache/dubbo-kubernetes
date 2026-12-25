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

"""Runtime hooks integrating DubboSdkAgent into Apache Dubbo Python Triple transport."""

from __future__ import annotations

import ssl
from typing import Any, Callable, Optional, Tuple
from urllib.parse import urlparse, urlunparse

_PATCHED_ATTR = "_dubbo_sdk_agent_patched"
_DUBBO_SSL_CONTEXT_ATTR = "dubbo.ssl_context"
_DUBBO_SSL_ENABLED_KEY = "ssl-enabled"


def _is_dubbo_url_object(obj: Any) -> bool:
    return (
        obj is not None
        and not isinstance(obj, str)
        and hasattr(obj, "host")
        and hasattr(obj, "port")
        and hasattr(obj, "parameters")
        and hasattr(obj, "attributes")
        and callable(getattr(obj, "replace", None))
    )


def resolve_triple_url_object(
    url_obj: Any,
    agent: Any,
    method_path: str = "/",
) -> Any:
    """Rewrites an official apache/dubbo-python dubbo.url.URL via xDS and attaches mTLS SSLContext."""
    if not agent or not _is_dubbo_url_object(url_obj):
        return url_obj

    changes: dict[str, Any] = {}
    hostname = getattr(url_obj, "host", None) or ""
    port = getattr(url_obj, "port", None)
    if hostname:
        domain_with_port = f"{hostname}:{port}" if port else hostname
        url_path = getattr(url_obj, "path", "") or ""
        lookup_path = method_path if method_path and method_path != "/" else (
            f"/{url_path.lstrip('/')}" if url_path else "/"
        )
        ep = agent.resolve_endpoint(domain_with_port, lookup_path) or agent.resolve_endpoint(hostname, lookup_path)
        if ep is not None:
            changes["host"] = ep.host
            changes["port"] = ep.port

    ssl_ctx = agent.get_ssl_context() if hasattr(agent, "get_ssl_context") else None
    if ssl_ctx is not None:
        attrs = dict(getattr(url_obj, "attributes", {}) or {})
        if attrs.get(_DUBBO_SSL_CONTEXT_ATTR) is None:
            attrs[_DUBBO_SSL_CONTEXT_ATTR] = ssl_ctx
            changes["attributes"] = attrs
            params = dict(getattr(url_obj, "parameters", {}) or {})
            if params.get(_DUBBO_SSL_ENABLED_KEY) is None:
                params[_DUBBO_SSL_ENABLED_KEY] = "true"
                changes["parameters"] = params

    if not changes:
        return url_obj
    try:
        return url_obj.replace(**changes)
    except Exception:
        return url_obj


def resolve_triple_target(
    raw_url: str,
    agent: Any,
    method_path: str = "/",
) -> Tuple[str, Optional[ssl.SSLContext]]:
    """Rewrites a Triple target URL using the active xDS snapshot and returns mTLS SSLContext."""
    if not agent:
        return raw_url, None
    ssl_ctx = agent.get_ssl_context() if hasattr(agent, "get_ssl_context") else None
    if not raw_url:
        return raw_url, ssl_ctx

    parsed = urlparse(raw_url if "://" in raw_url else f"tri://{raw_url}")
    hostname = parsed.hostname or ""
    if not hostname:
        return raw_url, ssl_ctx

    domain_with_port = f"{hostname}:{parsed.port}" if parsed.port else hostname
    path = method_path or parsed.path or "/"
    ep = agent.resolve_endpoint(domain_with_port, path) or agent.resolve_endpoint(hostname, path)
    if ep is None:
        return raw_url, ssl_ctx

    new_netloc = f"{ep.host}:{ep.port}"
    rewritten = urlunparse(parsed._replace(netloc=new_netloc))
    if "://" not in raw_url:
        rewritten = rewritten.removeprefix("tri://")
    return rewritten, ssl_ctx


def _cert_generation(agent: Any) -> int:
    cm = getattr(agent, "cert_manager", None)
    return int(getattr(cm, "reload_count", 0)) if cm is not None else 0


def _extract_path_from_headers(headers: Any) -> str:
    if not headers:
        return "/"
    try:
        items = headers.items() if hasattr(headers, "items") else headers
        for k, v in items:
            key = k.decode("latin1") if isinstance(k, (bytes, bytearray)) else str(k)
            if key == ":path":
                val = v.decode("latin1") if isinstance(v, (bytes, bytearray)) else str(v)
                return val or "/"
    except Exception:
        pass
    return "/"


def patch_triple_module(module: Any, agent_provider: Callable[[], Any]) -> bool:
    """Fail-open, idempotent patch for dubbo.protocol.triple.{invoker,connection} classes.

    Wraps TripleClient / TripleInvoker initialization and TripleClient.open_stream/aclose so
    outbound Triple targets are resolved via xDS per request, pick up live EDS & mTLS cert
    rotations, and configure workload mTLS automatically.
    """
    patched = False
    for cls_name in ("TripleClient", "TripleInvoker"):
        cls = getattr(module, cls_name, None)
        if cls is None or getattr(cls, _PATCHED_ATTR, False):
            continue
        orig_init = getattr(cls, "__init__", None)
        if not callable(orig_init):
            continue

        def _make_init(orig: Callable[..., Any], target_cls_name: str) -> Callable[..., Any]:
            def _wrapped_init(self: Any, *args: Any, **kwargs: Any) -> None:
                agent = agent_provider() if callable(agent_provider) else agent_provider
                orig_url_val: Any = None
                if agent is not None:
                    if "url" in kwargs:
                        raw_url = kwargs["url"]
                        orig_url_val = raw_url
                        if _is_dubbo_url_object(raw_url):
                            kwargs["url"] = resolve_triple_url_object(raw_url, agent)
                        elif isinstance(raw_url, str):
                            new_url, ssl_ctx = resolve_triple_target(raw_url, agent)
                            kwargs["url"] = new_url
                            if ssl_ctx is not None and kwargs.get("ssl_context") is None:
                                kwargs["ssl_context"] = ssl_ctx
                    elif args:
                        first = args[0]
                        orig_url_val = first
                        if _is_dubbo_url_object(first):
                            args = (resolve_triple_url_object(first, agent),) + args[1:]
                        elif isinstance(first, str):
                            new_url, ssl_ctx = resolve_triple_target(first, agent)
                            args = (new_url,) + args[1:]
                            if ssl_ctx is not None and kwargs.get("ssl_context") is None:
                                kwargs["ssl_context"] = ssl_ctx
                orig(self, *args, **kwargs)
                if target_cls_name == "TripleClient":
                    self._dubbo_orig_url = orig_url_val
                    self._dubbo_cert_gen = _cert_generation(agent) if agent is not None else 0
                    self._dubbo_dynamic_clients = {}

            return _wrapped_init

        try:
            setattr(cls, "__init__", _make_init(orig_init, cls_name))

            if cls_name == "TripleClient":
                orig_open_stream = getattr(cls, "open_stream", None)
                if callable(orig_open_stream):
                    def _make_open_stream(
                        orig_fn: Callable[..., Any], client_cls: Any
                    ) -> Callable[..., Any]:
                        async def _wrapped_open_stream(
                            self: Any, headers: Any, *args: Any, **kwargs: Any
                        ) -> Any:
                            agent = agent_provider() if callable(agent_provider) else agent_provider
                            orig_url = getattr(self, "_dubbo_orig_url", None)
                            if agent is not None and _is_dubbo_url_object(orig_url):
                                method_path = _extract_path_from_headers(headers)
                                resolved_url = resolve_triple_url_object(orig_url, agent, method_path)
                                cert_gen = _cert_generation(agent)
                                cur_url = getattr(self, "url", None)
                                cur_key = (
                                    getattr(cur_url, "host", None),
                                    getattr(cur_url, "port", None),
                                    getattr(self, "_dubbo_cert_gen", 0),
                                )
                                target_key = (
                                    getattr(resolved_url, "host", None),
                                    getattr(resolved_url, "port", None),
                                    cert_gen,
                                )
                                if target_key != cur_key and target_key[0]:
                                    peers = getattr(self, "_dubbo_dynamic_clients", None)
                                    if peers is None:
                                        peers = {}
                                        self._dubbo_dynamic_clients = peers
                                    peer = peers.get(target_key)
                                    if peer is None:
                                        peer = object.__new__(client_cls)
                                        orig_init(peer, resolved_url)
                                        peer._dubbo_orig_url = None
                                        peer._dubbo_cert_gen = cert_gen
                                        peer._dubbo_dynamic_clients = {}
                                        aenter = getattr(peer, "__aenter__", None)
                                        if callable(aenter):
                                            await aenter()
                                        peers[target_key] = peer
                                    return await orig_fn(peer, headers, *args, **kwargs)
                            return await orig_fn(self, headers, *args, **kwargs)

                        return _wrapped_open_stream

                    setattr(cls, "open_stream", _make_open_stream(orig_open_stream, cls))

                orig_aclose = getattr(cls, "aclose", None)
                if callable(orig_aclose):
                    def _make_aclose(orig_fn: Callable[..., Any]) -> Callable[..., Any]:
                        async def _wrapped_aclose(self: Any) -> Any:
                            peers = getattr(self, "_dubbo_dynamic_clients", None)
                            if isinstance(peers, dict):
                                for peer in list(peers.values()):
                                    try:
                                        await orig_fn(peer)
                                    except Exception:
                                        pass
                                peers.clear()
                            return await orig_fn(self)

                        return _wrapped_aclose

                    setattr(cls, "aclose", _make_aclose(orig_aclose))

            setattr(cls, _PATCHED_ATTR, True)
            patched = True
        except Exception:
            pass
    return patched
