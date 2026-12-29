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
        } finally {
            DubboSdkRuntimeBridge.reset();
        }
    }
}
