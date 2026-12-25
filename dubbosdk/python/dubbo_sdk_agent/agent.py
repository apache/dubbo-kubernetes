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

from pathlib import Path
import ssl
import sys
import threading
from typing import Mapping, Optional

from .bootstrap import BootstrapConfig
from .cert_manager import CertificateManager
from .dubbo_hook import patch_triple_module
from .sdk_detector import SdkDetector
from .xds_client import Endpoint, TripleXdsClient


class DubboSdkAgent:
    _lock = threading.Lock()
    _instance: Optional["DubboSdkAgent"] = None

    def __init__(
        self,
        config: BootstrapConfig,
        cert_manager: Optional[CertificateManager],
        xds_client: TripleXdsClient,
        sdk_detector: Optional[SdkDetector] = None,
    ) -> None:
        self.config = config
        self.cert_manager = cert_manager
        self.xds_client = xds_client
        self.sdk_detector = sdk_detector or SdkDetector()

    @classmethod
    def start_fail_open(
        cls,
        env: Optional[Mapping[str, str]] = None,
        start_background_loops: bool = True,
    ) -> Optional["DubboSdkAgent"]:
        try:
            config = BootstrapConfig.load(env)
            cert_manager = _load_cert_manager_if_present(config)
            xds_client = TripleXdsClient(config, cert_manager)
            sdk_detector = SdkDetector(
                post_import_hook=lambda mod: patch_triple_module(mod, cls.get_instance)
            )
            sdk_detector.install()

            if start_background_loops:
                if cert_manager is not None:
                    cert_manager.start_auto_reload(60.0)
                xds_client.start(15.0)

            agent = cls(config, cert_manager, xds_client, sdk_detector)
            with cls._lock:
                prev = cls._instance
                cls._instance = agent
            if prev is not None:
                prev.close()
            agent.patch_loaded_modules()
            return agent
        except Exception as exc:
            sys.stderr.write(f"[dubbo-sdk-agent-python] initialization failed (fail-open): {exc}\n")
            return None

    @classmethod
    def get_instance(cls) -> Optional["DubboSdkAgent"]:
        with cls._lock:
            return cls._instance

    def resolve_endpoint(self, service_domain: str, path: str = "/") -> Optional[Endpoint]:
        return self.xds_client.resolve_target(service_domain, path)

    def get_ssl_context(self) -> Optional[ssl.SSLContext]:
        return self.cert_manager.ssl_context if self.cert_manager else None

    def patch_loaded_modules(self) -> int:
        count = 0
        for name in ("dubbo.protocol.triple.invoker", "dubbo.protocol.triple.connection"):
            mod = sys.modules.get(name)
            if mod is not None and patch_triple_module(mod, type(self).get_instance):
                count += 1
        return count

    @property
    def observed_modules(self) -> set[str]:
        return self.sdk_detector.observed_modules

    @property
    def detected_capabilities(self) -> set[str]:
        return self.sdk_detector.detected_capabilities

    def close(self) -> None:
        self.sdk_detector.uninstall()
        self.xds_client.close()
        if self.cert_manager is not None:
            self.cert_manager.close()
        with type(self)._lock:
            if type(self)._instance is self:
                type(self)._instance = None


def _load_cert_manager_if_present(config: BootstrapConfig) -> Optional[CertificateManager]:
    paths = [Path(config.cert_chain_path), Path(config.private_key_path), Path(config.root_cert_path)]
    if not all(p.is_file() for p in paths):
        return None
    try:
        return CertificateManager(config.cert_chain_path, config.private_key_path, config.root_cert_path)
    except Exception as exc:
        sys.stderr.write(f"[dubbo-sdk-agent-python] workload certificate load skipped: {exc}\n")
        return None
