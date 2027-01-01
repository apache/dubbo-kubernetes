/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */
package org.apache.dubbo.sdk.agent;

import org.apache.dubbo.sdk.agent.instrument.DubboSdkRuntimeBridge;
import org.apache.dubbo.sdk.agent.instrument.TripleInstrumentationTransformer;
import org.apache.dubbo.sdk.agent.security.CertificateManager;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;

import javax.net.ssl.SSLContext;
import javax.tools.JavaCompiler;
import javax.tools.ToolProvider;
import java.lang.reflect.Method;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;

import static org.junit.jupiter.api.Assertions.*;

class BytecodeInstrumentationTest {

    @Test
    void rewritesXdsTransportAndTripleInvokerBytecodeToInvokeRuntimeBridge(@TempDir Path tempDir) throws Exception {
        // Generate self-signed cert pair for CertificateManager.
        Path cert = tempDir.resolve("cert-chain.pem");
        Path key = tempDir.resolve("key.pem");
        Path root = tempDir.resolve("root-cert.pem");
        Process p = new ProcessBuilder(
                "openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1",
                "-nodes", "-keyout", key.toString(), "-out", cert.toString(),
                "-days", "1", "-subj", "/CN=dubbo-java-workload")
                .redirectErrorStream(true)
                .start();
        assertEquals(0, p.waitFor());
        Files.copy(cert, root);

        // Compile realistic Apache Dubbo XdsTransport and TripleInvoker classes.
        Path srcDir = tempDir.resolve("src");
        Path classesDir = tempDir.resolve("classes");
        Files.createDirectories(srcDir.resolve("org/apache/dubbo/xds/transport"));
        Files.createDirectories(srcDir.resolve("org/apache/dubbo/rpc/protocol/tri"));
        Files.createDirectories(classesDir);

        Path xdsTransportSrc = srcDir.resolve("org/apache/dubbo/xds/transport/XdsTransport.java");
        Files.writeString(xdsTransportSrc, """
                package org.apache.dubbo.xds.transport;
                import javax.net.ssl.SSLContext;
                public class XdsTransport {
                    public static class MockBuilder {
                        public SSLContext injectedSsl;
                        public MockBuilder useTransportSecurity() { return this; }
                        public MockBuilder sslContext(SSLContext ctx) { this.injectedSsl = ctx; return this; }
                    }
                    public static SSLContext connect(String address, String credential) {
                        MockBuilder builder = new MockBuilder();
                        if ("tls".equals(credential)) {
                            builder.useTransportSecurity();
                        }
                        return builder.injectedSsl;
                    }
                }
                """);

        Path tripleInvokerSrc = srcDir.resolve("org/apache/dubbo/rpc/protocol/tri/TripleInvoker.java");
        Files.writeString(tripleInvokerSrc, """
                package org.apache.dubbo.rpc.protocol.tri;
                public class TripleInvoker {
                    public String doInvoke(String method) {
                        return "ok:" + method;
                    }
                }
                """);

        JavaCompiler compiler = ToolProvider.getSystemJavaCompiler();
        assertNotNull(compiler, "JDK JavaCompiler required for bytecode test");
        int rc = compiler.run(null, null, null,
                "-d", classesDir.toString(),
                xdsTransportSrc.toString(),
                tripleInvokerSrc.toString());
        assertEquals(0, rc);

        TripleInstrumentationTransformer transformer = new TripleInstrumentationTransformer();
        try (CertificateManager cm = new CertificateManager(cert, key, root)) {
            DubboSdkRuntimeBridge.install(null, cm, transformer);

            byte[] origXds = Files.readAllBytes(classesDir.resolve("org/apache/dubbo/xds/transport/XdsTransport.class"));
            byte[] origBuilder = Files.readAllBytes(classesDir.resolve("org/apache/dubbo/xds/transport/XdsTransport$MockBuilder.class"));
            byte[] origTri = Files.readAllBytes(classesDir.resolve("org/apache/dubbo/rpc/protocol/tri/TripleInvoker.class"));

            byte[] rewrittenXds = transformer.transform(null, "org/apache/dubbo/xds/transport/XdsTransport", null, null, origXds);
            byte[] rewrittenTri = transformer.transform(null, "org/apache/dubbo/rpc/protocol/tri/TripleInvoker", null, null, origTri);

            assertNotNull(rewrittenXds, "XdsTransport bytecode must be rewritten");
            assertNotNull(rewrittenTri, "TripleInvoker bytecode must be rewritten");

            ClassLoader isolated = new ClassLoader(BytecodeInstrumentationTest.class.getClassLoader()) {
                @Override
                protected Class<?> findClass(String name) throws ClassNotFoundException {
                    if ("org.apache.dubbo.xds.transport.XdsTransport".equals(name)) {
                        return defineClass(name, rewrittenXds, 0, rewrittenXds.length);
                    }
                    if ("org.apache.dubbo.xds.transport.XdsTransport$MockBuilder".equals(name)) {
                        return defineClass(name, origBuilder, 0, origBuilder.length);
                    }
                    if ("org.apache.dubbo.rpc.protocol.tri.TripleInvoker".equals(name)) {
                        return defineClass(name, rewrittenTri, 0, rewrittenTri.length);
                    }
                    throw new ClassNotFoundException(name);
                }
            };

            Class<?> xdsCls = isolated.loadClass("org.apache.dubbo.xds.transport.XdsTransport");
            Method connect = xdsCls.getMethod("connect", String.class, String.class);
            SSLContext injected = (SSLContext) connect.invoke(null, "dubbod.dubbo-system.svc:26012", "tls");
            assertSame(cm.getSslContext(), injected, "Rewritten XdsTransport must receive mTLS SSLContext");
            assertEquals(1L, DubboSdkRuntimeBridge.getXdsTransportTlsHookCount());

            Class<?> triCls = isolated.loadClass("org.apache.dubbo.rpc.protocol.tri.TripleInvoker");
            Object invoker = triCls.getDeclaredConstructor().newInstance();
            Method doInvoke = triCls.getMethod("doInvoke", String.class);
            assertEquals("ok:SayHello", doInvoke.invoke(invoker, "SayHello"));
            assertEquals(1L, DubboSdkRuntimeBridge.getTripleInvokerHookCount());

            // Verify pure-Triple TripleProtocol.refer(Class, URL) & SslContexts.clientSslContexts(URL) rewriting.
            Path urlSrc = srcDir.resolve("org/apache/dubbo/common/URL.java");
            Path protoSrc = srcDir.resolve("org/apache/dubbo/rpc/protocol/tri/TripleProtocol.java");
            Path sslSrc = srcDir.resolve("org/apache/dubbo/remoting/transport/netty4/ssl/SslContexts.java");
            Files.createDirectories(urlSrc.getParent());
            Files.createDirectories(sslSrc.getParent());
            Files.writeString(urlSrc, """
                    package org.apache.dubbo.common;
                    import java.util.HashMap;
                    import java.util.Map;
                    public class URL {
                        private final String host;
                        private final int port;
                        private final String path;
                        private final Map<String, String> params;
                        public URL(String host, int port, String path, Map<String, String> params) {
                            this.host = host; this.port = port; this.path = path; this.params = new HashMap<>(params);
                        }
                        public String getHost() { return host; }
                        public int getPort() { return port; }
                        public String getPath() { return path; }
                        public String getParameter(String k) { return params.get(k); }
                        public URL setHost(String h) { return new URL(h, port, path, params); }
                        public URL setPort(int p) { return new URL(host, p, path, params); }
                        public URL addParameter(String k, String v) {
                            Map<String, String> next = new HashMap<>(params); next.put(k, v);
                            return new URL(host, port, path, next);
                        }
                    }
                    """);
            Files.writeString(protoSrc, """
                    package org.apache.dubbo.rpc.protocol.tri;
                    import org.apache.dubbo.common.URL;
                    public class TripleProtocol {
                        public Object refer(Class<?> type, URL url) {
                            return url;
                        }
                    }
                    """);
            Files.writeString(sslSrc, """
                    package org.apache.dubbo.remoting.transport.netty4.ssl;
                    import org.apache.dubbo.common.URL;
                    import java.util.function.Supplier;
                    public class SslContexts {
                        public static Supplier<Object> clientSslContexts(URL url) {
                            return () -> null;
                        }
                    }
                    """);
            assertEquals(0, compiler.run(null, null, null,
                    "-d", classesDir.toString(),
                    urlSrc.toString(), protoSrc.toString(), sslSrc.toString()));

            var xdsClient = new org.apache.dubbo.sdk.agent.xds.TripleXdsClient(
                    org.apache.dubbo.sdk.agent.config.BootstrapConfig.load(java.util.Map.of("XDS_ADDRESS", "127.0.0.1:1"), ""),
                    cm);
            xdsClient.updateSnapshot(new org.apache.dubbo.sdk.agent.xds.XdsSnapshot(
                    "v1",
                    java.util.Map.of("order.shop.svc.cluster.local:50051",
                            java.util.List.of(new org.apache.dubbo.sdk.agent.xds.XdsSnapshot.RouteRule("/", "c1", 100))),
                    java.util.Map.of("c1",
                            java.util.List.of(new org.apache.dubbo.sdk.agent.xds.XdsSnapshot.Endpoint("10.55.0.12", 50051, 1, true)))));
            DubboSdkRuntimeBridge.install(xdsClient, cm, transformer);

            byte[] origUrl = Files.readAllBytes(classesDir.resolve("org/apache/dubbo/common/URL.class"));
            byte[] origProto = Files.readAllBytes(classesDir.resolve("org/apache/dubbo/rpc/protocol/tri/TripleProtocol.class"));
            byte[] origSsl = Files.readAllBytes(classesDir.resolve("org/apache/dubbo/remoting/transport/netty4/ssl/SslContexts.class"));
            byte[] rewrittenProto = transformer.transform(null, "org/apache/dubbo/rpc/protocol/tri/TripleProtocol", null, null, origProto);
            byte[] rewrittenSsl = transformer.transform(null, "org/apache/dubbo/remoting/transport/netty4/ssl/SslContexts", null, null, origSsl);
            assertNotNull(rewrittenProto, "TripleProtocol.refer must be rewritten");
            assertNotNull(rewrittenSsl, "SslContexts.clientSslContexts must be rewritten");

            ClassLoader isolatedPure = new ClassLoader(BytecodeInstrumentationTest.class.getClassLoader()) {
                @Override
                protected Class<?> findClass(String name) throws ClassNotFoundException {
                    return switch (name) {
                        case "org.apache.dubbo.common.URL" -> defineClass(name, origUrl, 0, origUrl.length);
                        case "org.apache.dubbo.rpc.protocol.tri.TripleProtocol" -> defineClass(name, rewrittenProto, 0, rewrittenProto.length);
                        case "org.apache.dubbo.remoting.transport.netty4.ssl.SslContexts" -> defineClass(name, rewrittenSsl, 0, rewrittenSsl.length);
                        default -> throw new ClassNotFoundException(name);
                    };
                }
            };
            Class<?> urlCls = isolatedPure.loadClass("org.apache.dubbo.common.URL");
            Object origUrlObj = urlCls.getConstructor(String.class, int.class, String.class, java.util.Map.class)
                    .newInstance("order.shop.svc.cluster.local", 50051, "org.apache.dubbo.OrderService", java.util.Map.of());
            Class<?> protoCls = isolatedPure.loadClass("org.apache.dubbo.rpc.protocol.tri.TripleProtocol");
            Object rewrittenUrlObj = protoCls.getMethod("refer", Class.class, urlCls)
                    .invoke(protoCls.getDeclaredConstructor().newInstance(), Object.class, origUrlObj);
            assertEquals("10.55.0.12", urlCls.getMethod("getHost").invoke(rewrittenUrlObj));
            assertEquals(50051, urlCls.getMethod("getPort").invoke(rewrittenUrlObj));
            assertEquals("true", urlCls.getMethod("getParameter", String.class).invoke(rewrittenUrlObj, "ssl-enabled"));
            assertEquals(1L, DubboSdkRuntimeBridge.getTripleProtocolUrlRewriteCount());

            Class<?> sslCls = isolatedPure.loadClass("org.apache.dubbo.remoting.transport.netty4.ssl.SslContexts");
            java.util.function.Supplier<?> sup = (java.util.function.Supplier<?>) sslCls.getMethod("clientSslContexts", urlCls)
                    .invoke(null, rewrittenUrlObj);
            assertSame(cm.getSslContext(), sup.get());
            assertEquals(1L, DubboSdkRuntimeBridge.getNettySslSupplierHookCount());
        } finally {
            DubboSdkRuntimeBridge.reset();
        }
    }
}
