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
import json
from pathlib import Path
import shutil
import socket
import struct
import subprocess
import tempfile
import threading
import unittest

from dubbo_sdk_agent import BootstrapConfig, CertificateManager, DubboSdkAgent, TripleXdsClient
from dubbo_sdk_agent import proto_wire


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
        cluster_name = "outbound|50051||order.shop.svc.cluster.local"
        route_name = "50051"

        hcm = proto_wire.encode_bytes(3, proto_wire.encode_string(2, route_name))
        api_listener = proto_wire.encode_bytes(1, proto_wire.encode_any(proto_wire.TYPE_HCM, hcm))
        listener_msg = proto_wire.encode_string(1, "order.shop.svc.cluster.local:50051") + proto_wire.encode_bytes(
            19, api_listener
        )

        rmatch = proto_wire.encode_string(1, "/org.apache.dubbo.OrderService/")
        raction = proto_wire.encode_string(1, cluster_name)
        rentry = proto_wire.encode_bytes(2, rmatch) + proto_wire.encode_bytes(3, raction)
        vh = (
            proto_wire.encode_string(1, "order-vh")
            + proto_wire.encode_string(2, "order.shop.svc.cluster.local")
            + proto_wire.encode_bytes(3, rentry)
        )
        route_cfg_msg = proto_wire.encode_string(1, route_name) + proto_wire.encode_bytes(2, vh)

        cluster_msg = proto_wire.encode_string(1, cluster_name) + proto_wire.encode_bytes(
            3, proto_wire.encode_string(2, cluster_name)
        )

        def make_lb_ep(host: str, port: int, weight: int, health: int) -> bytes:
            sa = proto_wire.encode_string(2, host) + proto_wire.encode_uint32(3, port)
            ep = proto_wire.encode_bytes(1, proto_wire.encode_bytes(1, sa))
            return (
                proto_wire.encode_bytes(1, ep)
                + proto_wire.encode_uint32(2, health)
                + proto_wire.encode_bytes(4, proto_wire.encode_uint32(1, weight))
            )

        locality = (
            proto_wire.encode_bytes(2, make_lb_ep("10.0.0.1", 50051, 2, 1))
            + proto_wire.encode_bytes(2, make_lb_ep("10.0.0.2", 50051, 1, 1))
            + proto_wire.encode_bytes(2, make_lb_ep("10.0.0.3", 50051, 5, 2))
        )
        cla_msg = proto_wire.encode_string(1, cluster_name) + proto_wire.encode_bytes(2, locality)

        srv_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        srv_sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        srv_sock.bind(("127.0.0.1", 0))
        srv_sock.listen(1)
        port = srv_sock.getsockname()[1]

        def serve_h2() -> None:
            conn, _ = srv_sock.accept()
            conn.settimeout(5.0)
            try:
                _ = proto_wire._recv_exact(conn, len(proto_wire.H2_PREFACE))
                conn.sendall(proto_wire.h2_frame(proto_wire.FRAME_SETTINGS, 0, 0, b""))
                rx = bytearray()
                sent: set[str] = set()
                hdrs_sent = False
                while True:
                    try:
                        hdr = proto_wire._recv_exact(conn, 9)
                    except EOFError:
                        break
                    ln = (hdr[0] << 16) | (hdr[1] << 8) | hdr[2]
                    ftype, flags = hdr[3], hdr[4]
                    sid = struct.unpack("!I", hdr[5:9])[0] & 0x7FFFFFFF
                    payload = proto_wire._recv_exact(conn, ln) if ln > 0 else b""
                    if ftype == proto_wire.FRAME_DATA and (flags & proto_wire.FLAG_END_STREAM) and ln == 0:
                        break
                    if ftype == proto_wire.FRAME_SETTINGS and not (flags & proto_wire.FLAG_ACK):
                        conn.sendall(proto_wire.h2_frame(proto_wire.FRAME_SETTINGS, proto_wire.FLAG_ACK, 0, b""))
                    elif ftype == proto_wire.FRAME_HEADERS and not hdrs_sent:
                        hdrs_sent = True
                        resp_hdrs = proto_wire.encode_hpack_literal_headers(
                            [(":status", "200"), ("content-type", "application/grpc")]
                        )
                        conn.sendall(proto_wire.h2_frame(proto_wire.FRAME_HEADERS, proto_wire.FLAG_END_HEADERS, sid, resp_hdrs))
                    elif ftype == proto_wire.FRAME_DATA:
                        rx.extend(payload)
                        while len(rx) >= 5:
                            mlen = struct.unpack("!I", rx[1:5])[0]
                            if len(rx) < 5 + mlen:
                                break
                            msg = bytes(rx[5 : 5 + mlen])
                            del rx[: 5 + mlen]
                            text = msg.decode("utf-8", errors="ignore")
                            out_type = ""
                            out_res = b""
                            if proto_wire.TYPE_LISTENER in text and "lds" not in sent:
                                sent.add("lds")
                                out_type, out_res = proto_wire.TYPE_LISTENER, listener_msg
                            elif proto_wire.TYPE_ROUTE in text and "rds" not in sent:
                                sent.add("rds")
                                out_type, out_res = proto_wire.TYPE_ROUTE, route_cfg_msg
                            elif proto_wire.TYPE_CLUSTER in text and "cds" not in sent:
                                sent.add("cds")
                                out_type, out_res = proto_wire.TYPE_CLUSTER, cluster_msg
                            elif proto_wire.TYPE_ENDPOINT in text and "eds" not in sent:
                                sent.add("eds")
                                out_type, out_res = proto_wire.TYPE_ENDPOINT, cla_msg
                            if out_res:
                                resp = proto_wire.encode_discovery_response(
                                    version_info="v9",
                                    type_url=out_type,
                                    nonce=f"n-{out_type}",
                                    resources=[(out_type, out_res)],
                                )
                                conn.sendall(
                                    proto_wire.h2_frame(
                                        proto_wire.FRAME_DATA, 0, sid, proto_wire.frame_grpc_message(resp)
                                    )
                                )
            finally:
                conn.close()
                srv_sock.close()

        t = threading.Thread(target=serve_h2, daemon=True)
        t.start()
        try:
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
            t.join(timeout=2.0)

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

    def test_dubbo_hook_patches_triple_client_with_xds_endpoint_and_ssl_context(self) -> None:
        from types import SimpleNamespace
        from dubbo_sdk_agent import Endpoint, RouteRule, XdsSnapshot, patch_triple_module

        with tempfile.TemporaryDirectory() as tmp:
            cert_path = Path(tmp) / "cert-chain.pem"
            key_path = Path(tmp) / "key.pem"
            root_path = Path(tmp) / "root-cert.pem"
            subprocess.run(
                [
                    "openssl", "req", "-x509", "-newkey", "ec",
                    "-pkeyopt", "ec_paramgen_curve:prime256v1",
                    "-nodes", "-keyout", str(key_path), "-out", str(cert_path),
                    "-days", "1", "-subj", "/CN=py-hook-test",
                ],
                check=True,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            shutil.copyfile(cert_path, root_path)

            agent = DubboSdkAgent.start_fail_open(
                {
                    "XDS_ADDRESS": "dubbod.dubbo-system.svc:26012",
                    "DUBBO_CERT_CHAIN": str(cert_path),
                    "DUBBO_PRIVATE_KEY": str(key_path),
                    "DUBBO_CA_ROOT_CERT": str(root_path),
                },
                start_background_loops=False,
            )
            assert agent is not None
            try:
                agent.xds_client.update_snapshot(
                    XdsSnapshot(
                        version="v3",
                        routes_by_domain={
                            "order.shop.svc.cluster.local:50051": [RouteRule("/", "c1", 100)]
                        },
                        endpoints_by_cluster={"c1": [Endpoint("10.30.0.9", 50051, 1, True)]},
                    )
                )

                class MockTripleClient:
                    def __init__(self, url: str, ssl_context: object = None) -> None:
                        self.url = url
                        self.ssl_context = ssl_context

                mock_mod = SimpleNamespace(TripleClient=MockTripleClient)
                self.assertTrue(patch_triple_module(mock_mod, DubboSdkAgent.get_instance))
                cli = MockTripleClient("https://order.shop.svc.cluster.local:50051/OrderService/Create")
                self.assertEqual(cli.url, "https://10.30.0.9:50051/OrderService/Create")
                self.assertIs(cli.ssl_context, agent.get_ssl_context())

                # Verify official apache/dubbo-python dubbo.url.URL object rewriting
                # and automatic post-import patching via sys.meta_path.
                pkg_root = Path(tmp) / "fake_site"
                (pkg_root / "dubbo" / "protocol" / "triple").mkdir(parents=True)
                (pkg_root / "dubbo" / "__init__.py").write_text("", encoding="utf-8")
                (pkg_root / "dubbo" / "protocol" / "__init__.py").write_text("", encoding="utf-8")
                (pkg_root / "dubbo" / "protocol" / "triple" / "__init__.py").write_text("", encoding="utf-8")
                (pkg_root / "dubbo" / "protocol" / "triple" / "connection.py").write_text(
                    "class FakeURL:\n"
                    "    def __init__(self, host, port, path='', parameters=None, attributes=None):\n"
                    "        self.host = host\n"
                    "        self.port = port\n"
                    "        self.path = path\n"
                    "        self.parameters = dict(parameters or {})\n"
                    "        self.attributes = dict(attributes or {})\n"
                    "    def replace(self, **changes):\n"
                    "        return FakeURL(\n"
                    "            host=changes.get('host', self.host),\n"
                    "            port=changes.get('port', self.port),\n"
                    "            path=changes.get('path', self.path),\n"
                    "            parameters=changes.get('parameters', self.parameters),\n"
                    "            attributes=changes.get('attributes', self.attributes),\n"
                    "        )\n"
                    "class TripleClient:\n"
                    "    def __init__(self, url):\n"
                    "        self.url = url\n"
                    "        self.closed = False\n"
                    "    async def open_stream(self, headers, *, end_stream=False):\n"
                    "        return f'{self.url.host}:{self.url.port}'\n"
                    "    async def aclose(self):\n"
                    "        self.closed = True\n",
                    encoding="utf-8",
                )
                import asyncio
                import importlib
                import sys
                sys.path.insert(0, str(pkg_root))
                try:
                    conn_mod = importlib.import_module("dubbo.protocol.triple.connection")
                    orig_url = conn_mod.FakeURL("order.shop.svc.cluster.local", 50051, "OrderService")
                    client = conn_mod.TripleClient(orig_url)
                    self.assertEqual(client.url.host, "10.30.0.9")
                    self.assertEqual(client.url.port, 50051)
                    self.assertEqual(client.url.parameters.get("ssl-enabled"), "true")
                    self.assertIs(client.url.attributes.get("dubbo.ssl_context"), agent.get_ssl_context())
                    self.assertIn("dubbo-python-triple", agent.detected_capabilities)

                    # Verify dynamic per-request LB & EDS rotation on open_stream() + aclose().
                    agent.xds_client.update_snapshot(
                        XdsSnapshot(
                            version="v4",
                            routes_by_domain={
                                "order.shop.svc.cluster.local:50051": [RouteRule("/", "c1", 100)]
                            },
                            endpoints_by_cluster={
                                "c1": [
                                    Endpoint("10.30.0.10", 50051, 1, True),
                                    Endpoint("10.30.0.11", 50051, 1, True),
                                ]
                            },
                        )
                    )
                    async def _run_calls() -> tuple[str, str]:
                        r1 = await client.open_stream([(b":path", b"/OrderService/Create")])
                        r2 = await client.open_stream([(b":path", b"/OrderService/Create")])
                        await client.aclose()
                        return r1, r2

                    r1, r2 = asyncio.run(_run_calls())
                    self.assertEqual({r1, r2}, {"10.30.0.10:50051", "10.30.0.11:50051"})
                    self.assertTrue(client.closed)
                finally:
                    sys.path.remove(str(pkg_root))
                    for k in list(sys.modules.keys()):
                        if k == "dubbo" or k.startswith("dubbo."):
                            sys.modules.pop(k, None)
            finally:
                agent.close()


if __name__ == "__main__":
    unittest.main()
