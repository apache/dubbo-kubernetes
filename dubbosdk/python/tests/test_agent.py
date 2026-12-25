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

from collections import Counter
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import threading
import unittest

from dubbo_sdk_agent import BootstrapConfig, CertificateManager, DubboSdkAgent, TripleXdsClient


class DubboSdkAgentPythonTest(unittest.TestCase):
    def test_loads_bootstrap_json_and_env_overrides(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            bs_file = Path(tmp) / "triple-bootstrap.json"
            bs_file.write_text(
                json.dumps(
                    {
                        "xds_servers": [
                            {
                                "server_uri": "dubbod.dubbo-system.svc:26012",
                                "channel_creds": [
                                    {
                                        "type": "tls",
                                        "config": {
                                            "certificate_file": "/etc/dubbo/proxy/cert-chain.pem",
                                            "private_key_file": "/etc/dubbo/proxy/key.pem",
                                            "ca_certificate_file": "/etc/dubbo/proxy/root-cert.pem",
                                        },
                                    }
                                ],
                            }
                        ],
                        "node": {"id": "inherent~10.0.0.8~order.shop~shop.svc.cluster.local"},
                    }
                ),
                encoding="utf-8",
            )
            cfg = BootstrapConfig.load(
                {
                    "DUBBO_SDK_AGENT_BOOTSTRAP": str(bs_file),
                    "POD_NAMESPACE": "shop",
                }
            )
            self.assertEqual(cfg.xds_server_uri, "dubbod.dubbo-system.svc:26012")
            self.assertEqual(cfg.node_id, "inherent~10.0.0.8~order.shop~shop.svc.cluster.local")
            self.assertTrue(cfg.tls_enabled)
            self.assertEqual(cfg.root_cert_path, "/etc/dubbo/proxy/root-cert.pem")

    def test_loads_pem_credentials_and_hot_reloads(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            cert_path = Path(tmp) / "cert-chain.pem"
            key_path = Path(tmp) / "key.pem"
            root_path = Path(tmp) / "root-cert.pem"

            def gen(cn: str) -> None:
                subprocess.run(
                    [
                        "openssl",
                        "req",
                        "-x509",
                        "-newkey",
                        "rsa:2048",
                        "-nodes",
                        "-keyout",
                        str(key_path),
                        "-out",
                        str(cert_path),
                        "-days",
                        "1",
                        "-subj",
                        f"/CN={cn}",
                    ],
                    check=True,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                )
                shutil.copyfile(cert_path, root_path)

            gen("workload-v1")
            cm = CertificateManager(str(cert_path), str(key_path), str(root_path))
            try:
                self.assertEqual(cm.reload_count, 1)
                self.assertFalse(cm.reload_if_changed())
                self.assertIsNotNone(cm.ssl_context)

                gen("workload-v2")
                self.assertTrue(cm.reload_if_changed())
                self.assertEqual(cm.reload_count, 2)
            finally:
                cm.close()

    def test_syncs_xds_and_routes_weighted_healthy_endpoints(self) -> None:
        payload = json.dumps(
            {
                "version_info": "v9",
                "routes": {
                    "order.shop.svc.cluster.local": [
                        {
                            "path_prefix": "/org.apache.dubbo.OrderService/",
                            "cluster": "outbound|50051||order.shop.svc.cluster.local",
                            "weight": 100,
                        }
                    ]
                },
                "endpoints": {
                    "outbound|50051||order.shop.svc.cluster.local": [
                        {"host": "10.0.0.1", "port": 50051, "weight": 2, "healthy": True},
                        {"host": "10.0.0.2", "port": 50051, "weight": 1, "healthy": True},
                        {"host": "10.0.0.3", "port": 50051, "weight": 5, "healthy": False},
                    ]
                },
            }
        ).encode("utf-8")

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self) -> None:  # noqa: N802
                self.send_response(200)
                self.send_header("content-type", "application/json")
                self.end_headers()
                self.wfile.write(payload)

            def log_message(self, format: str, *args: object) -> None:  # noqa: A002
                return

        server = HTTPServer(("127.0.0.1", 0), Handler)
        t = threading.Thread(target=server.serve_forever, daemon=True)
        t.start()
        try:
            port = server.server_address[1]
            cfg = BootstrapConfig.load({"XDS_ADDRESS": f"http://127.0.0.1:{port}", "POD_NAMESPACE": "shop"})
            client = TripleXdsClient(cfg, None)
            try:
                self.assertTrue(client.sync_once())
                self.assertTrue(client.connected)
                self.assertEqual(client.snapshot.version, "v9")

                hits: Counter[str] = Counter()
                for _ in range(6):
                    ep = client.resolve_target("order.shop.svc.cluster.local", "/org.apache.dubbo.OrderService/Create")
                    self.assertIsNotNone(ep)
                    assert ep is not None
                    self.assertNotEqual(ep.host, "10.0.0.3")
                    hits[ep.address] += 1
                self.assertEqual(hits["10.0.0.1:50051"], 4)
                self.assertEqual(hits["10.0.0.2:50051"], 2)
            finally:
                client.close()
        finally:
            server.shutdown()
            server.server_close()

    def test_agent_boots_fail_open_and_detects_dubbo_modules(self) -> None:
        agent = DubboSdkAgent.start_fail_open({"XDS_ADDRESS": "dubbod.dubbo-system.svc:26012"}, start_background_loops=False)
        self.assertIsNotNone(agent)
        assert agent is not None
        self.assertIs(DubboSdkAgent.get_instance(), agent)
        try:
            try:
                __import__("dubbo.protocol.triple.invoker")
            except ModuleNotFoundError:
                pass
            self.assertIn("dubbo", agent.observed_modules)
            self.assertIn("dubbo-python-core", agent.detected_capabilities)
            agent.sdk_detector.observe("dubbo.protocol.triple.invoker")
            self.assertIn("dubbo-python-triple", agent.detected_capabilities)
        finally:
            agent.close()
        self.assertIsNone(DubboSdkAgent.get_instance())


if __name__ == "__main__":
    unittest.main()
