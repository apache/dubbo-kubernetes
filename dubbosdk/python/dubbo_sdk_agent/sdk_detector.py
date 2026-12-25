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

from importlib.abc import Loader, MetaPathFinder
import sys
import threading
from typing import Any, Callable, Optional, Sequence, Set, Tuple

TARGET_CAPABILITIES: Tuple[Tuple[str, str], ...] = (
    ("dubbo.protocol.triple", "dubbo-python-triple"),
    ("dubbo.protocol", "dubbo-python-protocol"),
    ("dubbo.registry", "dubbo-python-registry"),
    ("dubbo.cluster", "dubbo-python-cluster"),
    ("dubbo.transport", "dubbo-python-transport"),
    ("dubbo", "dubbo-python-core"),
)

_AUTO_PATCH_MODULES: Set[str] = {
    "dubbo.protocol.triple.connection",
    "dubbo.protocol.triple.invoker",
}


class _PostImportPatchLoader(Loader):
    """Wraps a real module loader to invoke a fail-open post-import hook after exec_module."""

    def __init__(self, inner: Any, hook: Callable[[Any], None]) -> None:
        self._inner = inner
        self._hook = hook

    def create_module(self, spec: Any) -> Any:
        if hasattr(self._inner, "create_module"):
            return self._inner.create_module(spec)
        return None

    def exec_module(self, module: Any) -> None:
        self._inner.exec_module(module)
        try:
            self._hook(module)
        except Exception:
            pass

    def __getattr__(self, item: str) -> Any:
        return getattr(self._inner, item)


def classify_target(module_name: str) -> Optional[str]:
    if not module_name:
        return None
    for prefix, capability in TARGET_CAPABILITIES:
        if module_name == prefix or module_name.startswith(prefix + "."):
            return capability
    return None


class SdkDetector(MetaPathFinder):
    """Fail-open sys.meta_path observer recognizing and patching Apache Dubbo Python modules."""

    def __init__(self, post_import_hook: Optional[Callable[[Any], None]] = None) -> None:
        self._lock = threading.Lock()
        self._observed_modules: Set[str] = set()
        self._detected_capabilities: Set[str] = set()
        self._installed = False
        self._post_import_hook = post_import_hook
        self._in_progress = threading.local()

    def observe(self, module_name: str) -> Optional[str]:
        capability = classify_target(module_name)
        if capability is None:
            return None
        with self._lock:
            self._observed_modules.add(module_name)
            self._detected_capabilities.add(capability)
        return capability

    def find_spec(self, fullname: str, path: Optional[Sequence[str]], target: object = None) -> Any:
        try:
            self.observe(fullname)
        except Exception:
            pass

        if self._post_import_hook is None or fullname not in _AUTO_PATCH_MODULES:
            return None

        active = getattr(self._in_progress, "names", None)
        if active is None:
            active = set()
            self._in_progress.names = active
        if fullname in active:
            return None

        active.add(fullname)
        try:
            for finder in list(sys.meta_path):
                if finder is self or not hasattr(finder, "find_spec"):
                    continue
                spec = finder.find_spec(fullname, path, target)
                if spec is not None:
                    if spec.loader is not None and hasattr(spec.loader, "exec_module"):
                        spec.loader = _PostImportPatchLoader(spec.loader, self._post_import_hook)
                    return spec
        except Exception:
            return None
        finally:
            active.discard(fullname)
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
