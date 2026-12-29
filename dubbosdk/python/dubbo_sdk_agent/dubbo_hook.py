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


def patch_triple_module(module: Any, agent_provider: Callable[[], Any]) -> bool:
    """Fail-open, idempotent patch for dubbo.protocol.triple.{invoker,connection} classes.

    Wraps TripleClient / TripleInvoker initialization or invocation methods so
    outbound Triple targets are resolved via xDS and configured with workload mTLS.
    """
    patched = False
    for cls_name in ("TripleClient", "TripleInvoker"):
        cls = getattr(module, cls_name, None)
        if cls is None or getattr(cls, _PATCHED_ATTR, False):
            continue
        orig_init = getattr(cls, "__init__", None)
        if not callable(orig_init):
            continue

        def _make_init(orig: Callable[..., Any]) -> Callable[..., Any]:
            def _wrapped_init(self: Any, *args: Any, **kwargs: Any) -> None:
                agent = agent_provider() if callable(agent_provider) else agent_provider
                if agent is not None:
                    if "url" in kwargs and isinstance(kwargs["url"], str):
                        new_url, ssl_ctx = resolve_triple_target(kwargs["url"], agent)
                        kwargs["url"] = new_url
                        if ssl_ctx is not None and kwargs.get("ssl_context") is None:
                            kwargs["ssl_context"] = ssl_ctx
                    elif args and isinstance(args[0], str):
                        new_url, ssl_ctx = resolve_triple_target(args[0], agent)
                        args = (new_url,) + args[1:]
                        if ssl_ctx is not None and kwargs.get("ssl_context") is None:
                            kwargs["ssl_context"] = ssl_ctx
                orig(self, *args, **kwargs)

            return _wrapped_init

        try:
            setattr(cls, "__init__", _make_init(orig_init))
            setattr(cls, _PATCHED_ATTR, True)
            patched = True
        except Exception:
            pass
    return patched
