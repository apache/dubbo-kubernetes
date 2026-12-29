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

from importlib.abc import MetaPathFinder
import sys
import threading
from typing import Optional, Sequence, Set, Tuple

TARGET_CAPABILITIES: Tuple[Tuple[str, str], ...] = (
    ("dubbo.protocol.triple", "dubbo-python-triple"),
    ("dubbo.protocol", "dubbo-python-protocol"),
    ("dubbo.registry", "dubbo-python-registry"),
    ("dubbo.cluster", "dubbo-python-cluster"),
    ("dubbo.transport", "dubbo-python-transport"),
    ("dubbo", "dubbo-python-core"),
)


def classify_target(module_name: str) -> Optional[str]:
    if not module_name:
        return None
    for prefix, capability in TARGET_CAPABILITIES:
        if module_name == prefix or module_name.startswith(prefix + "."):
            return capability
    return None


class SdkDetector(MetaPathFinder):
    """Fail-open sys.meta_path observer recognizing Apache Dubbo Python modules."""

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._observed_modules: Set[str] = set()
        self._detected_capabilities: Set[str] = set()
        self._installed = False

    def observe(self, module_name: str) -> Optional[str]:
        capability = classify_target(module_name)
        if capability is None:
            return None
        with self._lock:
            self._observed_modules.add(module_name)
            self._detected_capabilities.add(capability)
        return capability

    def find_spec(self, fullname: str, path: Optional[Sequence[str]], target: object = None) -> None:
        try:
            self.observe(fullname)
        except Exception:
            pass
        return None

    def install(self) -> None:
        with self._lock:
            if self._installed:
                return
            sys.meta_path.insert(0, self)
            self._installed = True
        for name in list(sys.modules.keys()):
            self.observe(name)

    def uninstall(self) -> None:
        with self._lock:
            if not self._installed:
                return
            try:
                sys.meta_path.remove(self)
            except ValueError:
                pass
            self._installed = False

    @property
    def observed_modules(self) -> Set[str]:
        with self._lock:
            return set(self._observed_modules)

    @property
    def detected_capabilities(self) -> Set[str]:
        with self._lock:
            return set(self._detected_capabilities)
