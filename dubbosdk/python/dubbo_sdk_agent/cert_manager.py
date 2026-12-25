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

import hashlib
from pathlib import Path
import ssl
import threading
from typing import Optional


class CertificateManager:
    """Loads workload PEM credentials and hot-reloads ssl.SSLContext on rotation."""

    def __init__(self, cert_chain_path: str, private_key_path: str, root_cert_path: str) -> None:
        self._cert_chain_path = Path(cert_chain_path)
        self._private_key_path = Path(private_key_path)
        self._root_cert_path = Path(root_cert_path)
        self._lock = threading.RLock()
        self._last_fingerprint = ""
        self._reload_count = 0
        self._ssl_context: Optional[ssl.SSLContext] = None
        self._stop_event = threading.Event()
        self._watcher: Optional[threading.Thread] = None
        self.reload()

    def reload(self) -> None:
        with self._lock:
            fp = self._compute_fingerprint()
            self._apply(fp)

    def reload_if_changed(self) -> bool:
        with self._lock:
            fp = self._compute_fingerprint()
            if fp == self._last_fingerprint:
                return False
            self._apply(fp)
            return True

    def _compute_fingerprint(self) -> str:
        h = hashlib.sha256()
        h.update(self._cert_chain_path.read_bytes())
        h.update(b"\x00")
        h.update(self._private_key_path.read_bytes())
        h.update(b"\x00")
        h.update(self._root_cert_path.read_bytes())
        return h.hexdigest()

    def _apply(self, fp: str) -> None:
        ctx = ssl.create_default_context(cafile=str(self._root_cert_path))
        ctx.load_cert_chain(certfile=str(self._cert_chain_path), keyfile=str(self._private_key_path))
        self._ssl_context = ctx
        self._last_fingerprint = fp
        self._reload_count += 1

    def start_auto_reload(self, interval_seconds: float = 60.0) -> None:
        if interval_seconds <= 0 or self._watcher is not None:
            return

        def _loop() -> None:
            while not self._stop_event.wait(interval_seconds):
                try:
                    self.reload_if_changed()
                except Exception:
                    pass

        self._watcher = threading.Thread(target=_loop, name="dubbo-sdk-agent-cert-watcher", daemon=True)
        self._watcher.start()

    @property
    def ssl_context(self) -> ssl.SSLContext:
        with self._lock:
            assert self._ssl_context is not None
            return self._ssl_context

    @property
    def reload_count(self) -> int:
        with self._lock:
            return self._reload_count

    def close(self) -> None:
        self._stop_event.set()
