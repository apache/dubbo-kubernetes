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
package org.apache.dubbo.sdk.agent.instrument;

import org.apache.dubbo.sdk.agent.security.CertificateManager;
import org.apache.dubbo.sdk.agent.xds.TripleXdsClient;
import org.apache.dubbo.sdk.agent.xds.XdsSnapshot;

import javax.net.ssl.KeyManager;
import javax.net.ssl.SSLContext;
import javax.net.ssl.TrustManager;
import java.lang.reflect.Method;
import java.util.Collections;
import java.util.List;
import java.util.Optional;
import java.util.Set;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;
import java.util.function.Supplier;

/**
 * Global in-process bridge exposing active xDS resolution, mTLS SSLContext,
 * detected Dubbo SDK capabilities, and bytecode hook callbacks to instrumented
 * Apache Dubbo classes.
 */
public final class DubboSdkRuntimeBridge {

    private static final String SHADED_GRPC_SSL_CONTEXTS =
            "io.grpc.netty.shaded.io.grpc.netty.GrpcSslContexts";
    private static final String UNSHADED_GRPC_SSL_CONTEXTS =
            "io.grpc.netty.GrpcSslContexts";

    private static final AtomicReference<TripleXdsClient> XDS_CLIENT = new AtomicReference<>();
    private static final AtomicReference<CertificateManager> CERT_MANAGER = new AtomicReference<>();
    private static final AtomicReference<TripleInstrumentationTransformer> TRANSFORMER = new AtomicReference<>();
    private static final AtomicLong XDS_TRANSPORT_TLS_HOOK_COUNT = new AtomicLong();
    private static final AtomicLong TRIPLE_INVOKER_HOOK_COUNT = new AtomicLong();
    private static final AtomicLong TRIPLE_PROTOCOL_URL_REWRITE_COUNT = new AtomicLong();
    private static final AtomicLong NETTY_SSL_SUPPLIER_HOOK_COUNT = new AtomicLong();

    private DubboSdkRuntimeBridge() {
    }

    public static void install(TripleXdsClient xds, CertificateManager certs) {
        install(xds, certs, null);
    }

    public static void install(
            TripleXdsClient xds,
            CertificateManager certs,
            TripleInstrumentationTransformer transformer) {
        XDS_CLIENT.set(xds);
        CERT_MANAGER.set(certs);
        TRANSFORMER.set(transformer);
    }

    public static void reset() {
        XDS_CLIENT.set(null);
        CERT_MANAGER.set(null);
        TRANSFORMER.set(null);
        XDS_TRANSPORT_TLS_HOOK_COUNT.set(0);
        TRIPLE_INVOKER_HOOK_COUNT.set(0);
        TRIPLE_PROTOCOL_URL_REWRITE_COUNT.set(0);
        NETTY_SSL_SUPPLIER_HOOK_COUNT.set(0);
    }

    public static Optional<XdsSnapshot.Endpoint> resolveEndpoint(String serviceDomain, String path) {
        TripleXdsClient client = XDS_CLIENT.get();
        return client == null ? Optional.empty() : client.resolveTarget(serviceDomain, path);
    }

    public static Optional<SSLContext> getSslContext() {
        CertificateManager cm = CERT_MANAGER.get();
        return cm == null ? Optional.empty() : Optional.of(cm.getSslContext());
    }

    public static Set<String> getDetectedCapabilities() {
        TripleInstrumentationTransformer t = TRANSFORMER.get();
        return t == null ? Collections.emptySet() : t.getDetectedCapabilities();
    }

    public static Set<String> getObservedTargetClasses() {
        TripleInstrumentationTransformer t = TRANSFORMER.get();
        return t == null ? Collections.emptySet() : t.getObservedTargetClasses();
    }

    public static long getXdsTransportTlsHookCount() {
        return XDS_TRANSPORT_TLS_HOOK_COUNT.get();
    }

    public static long getTripleInvokerHookCount() {
        return TRIPLE_INVOKER_HOOK_COUNT.get();
    }

    /**
     * Invoked by ASM-rewritten org.apache.dubbo.xds.transport.XdsTransport right after
     * builder.useTransportSecurity(). Injects the hot-reloading Dubbo workload mTLS
     * KeyManager and TrustManager (root-cert.pem + cert-chain.pem + key.pem) into
     * NettyChannelBuilder so Apache Dubbo 3.3+ can authenticate directly to dubbod:26012.
     */
    public static void configureXdsTransportTls(Object channelBuilder) {
        XDS_TRANSPORT_TLS_HOOK_COUNT.incrementAndGet();
        if (channelBuilder == null) {
            return;
        }
        CertificateManager cm = CERT_MANAGER.get();
        if (cm == null) {
            return;
        }
        try {
            ClassLoader cl = channelBuilder.getClass().getClassLoader();
            if (tryConfigureNettySslContext(channelBuilder, cm, cl, SHADED_GRPC_SSL_CONTEXTS)) {
                return;
            }
            if (tryConfigureNettySslContext(channelBuilder, cm, cl, UNSHADED_GRPC_SSL_CONTEXTS)) {
                return;
            }
            // Fallback for lightweight or custom builders exposing sslContext(SSLContext).
            try {
                Method m = channelBuilder.getClass().getMethod("sslContext", SSLContext.class);
                m.invoke(channelBuilder, cm.getSslContext());
            } catch (NoSuchMethodException ignored) {
                // Fail-open if builder has no compatible SSL hook.
            }
        } catch (Throwable ignored) {
            // Fail-open to avoid breaking workload startup.
        }
    }

    private static boolean tryConfigureNettySslContext(
            Object channelBuilder,
            CertificateManager cm,
            ClassLoader cl,
            String grpcSslContextsClassName) {
        try {
            Class<?> grpcSslContexts = Class.forName(grpcSslContextsClassName, true, cl);
            Object sslBuilder = grpcSslContexts.getMethod("forClient").invoke(null);
            Class<?> builderClass = sslBuilder.getClass();
            builderClass.getMethod("keyManager", KeyManager.class).invoke(sslBuilder, cm.getKeyManager());
            builderClass.getMethod("trustManager", TrustManager.class).invoke(sslBuilder, cm.getTrustManager());
            Object nettySslContext = builderClass.getMethod("build").invoke(sslBuilder);
            for (Method m : channelBuilder.getClass().getMethods()) {
                if ("sslContext".equals(m.getName()) && m.getParameterCount() == 1
                        && m.getParameterTypes()[0].isInstance(nettySslContext)) {
                    m.invoke(channelBuilder, nettySslContext);
                    return true;
                }
            }
        } catch (Throwable ignored) {
            return false;
        }
        return false;
    }

    /**
     * Invoked by ASM-rewritten org.apache.dubbo.rpc.protocol.tri.TripleInvoker.
     */
    public static void onTripleInvokerObserved(Object invoker) {
        TRIPLE_INVOKER_HOOK_COUNT.incrementAndGet();
    }

    public static long getTripleProtocolUrlRewriteCount() {
        return TRIPLE_PROTOCOL_URL_REWRITE_COUNT.get();
    }

    public static long getNettySslSupplierHookCount() {
        return NETTY_SSL_SUPPLIER_HOOK_COUNT.get();
    }

    /**
     * Invoked by ASM-rewritten org.apache.dubbo.rpc.protocol.tri.TripleProtocol.refer(Class, URL)
     * so pure-Triple clients without dubbo-xds transparently resolve xDS endpoints and enable mTLS.
     */
    public static Object rewriteTripleUrl(Object urlObj) {
        if (urlObj == null) {
            return null;
        }
        try {
            Class<?> urlCls = urlObj.getClass();
            String host = (String) urlCls.getMethod("getHost").invoke(urlObj);
            int port = (Integer) urlCls.getMethod("getPort").invoke(urlObj);
            String path = (String) urlCls.getMethod("getPath").invoke(urlObj);
            String lookupPath = (path == null || path.isEmpty()) ? "/" : (path.startsWith("/") ? path : "/" + path);

            Object current = urlObj;
            if (host != null && !host.isEmpty()) {
                String domainWithPort = port > 0 ? host + ":" + port : host;
                Optional<XdsSnapshot.Endpoint> ep = resolveEndpoint(domainWithPort, lookupPath);
                if (ep.isEmpty()) {
                    ep = resolveEndpoint(host, lookupPath);
                }
                if (ep.isPresent()) {
                    current = urlCls.getMethod("setHost", String.class).invoke(current, ep.get().host());
                    current = urlCls.getMethod("setPort", int.class).invoke(current, ep.get().port());
                    TRIPLE_PROTOCOL_URL_REWRITE_COUNT.incrementAndGet();
                }
            }
            if (CERT_MANAGER.get() != null) {
                try {
                    current = urlCls.getMethod("addParameter", String.class, String.class)
                            .invoke(current, "ssl-enabled", "true");
                } catch (NoSuchMethodException ignored) {
                    // Fail-open if custom URL lacks addParameter(String, String).
                }
            }
            return current;
        } catch (Throwable ignored) {
            return urlObj;
        }
    }

    /**
     * Invoked by ASM-rewritten org.apache.dubbo.remoting.transport.netty4.ssl.SslContexts.clientSslContexts(URL)
     * so pure-Triple Netty4 connections use hot-reloading workload mTLS when no explicit user CertManager TLS is set.
     */
    @SuppressWarnings("unchecked")
    public static Supplier<Object> enhanceNettyClientSslContextSupplier(Supplier<?> origSupplier, Object urlObj) {
        Supplier<Object> fallback = (Supplier<Object>) origSupplier;
        return () -> {
            Object existing = fallback != null ? fallback.get() : null;
            return enhanceNettyClientSslContext(existing, urlObj);
        };
    }

    /**
     * Invoked by ASM-rewritten org.apache.dubbo.remoting.transport.netty4.ssl.SslContexts.buildClientSslContext(URL)
     * across Apache Dubbo 3.3.x releases.
     */
    public static Object enhanceNettyClientSslContext(Object existing, Object urlObj) {
        NETTY_SSL_SUPPLIER_HOOK_COUNT.incrementAndGet();
        if (existing != null) {
            return existing;
        }
        CertificateManager cm = CERT_MANAGER.get();
        if (cm == null) {
            return null;
        }
        ClassLoader cl = urlObj != null ? urlObj.getClass().getClassLoader() : DubboSdkRuntimeBridge.class.getClassLoader();
        Object nettyCtx = tryBuildNettyH2ClientSslContext(cm, cl);
        return nettyCtx != null ? nettyCtx : cm.getSslContext();
    }

    private static Object tryBuildNettyH2ClientSslContext(CertificateManager cm, ClassLoader cl) {
        try {
            Class<?> sslCtxBuilderCls = Class.forName("io.netty.handler.ssl.SslContextBuilder", true, cl);
            Object builder = sslCtxBuilderCls.getMethod("forClient").invoke(null);
            Class<?> builderCls = builder.getClass();
            builderCls.getMethod("keyManager", KeyManager.class).invoke(builder, cm.getKeyManager());
            builderCls.getMethod("trustManager", TrustManager.class).invoke(builder, cm.getTrustManager());
            try {
                Class<?> apnCls = Class.forName("io.netty.handler.ssl.ApplicationProtocolConfig", true, cl);
                Class<?> protoCls = Class.forName("io.netty.handler.ssl.ApplicationProtocolConfig$Protocol", true, cl);
                Class<?> selCls = Class.forName("io.netty.handler.ssl.ApplicationProtocolConfig$SelectorFailureBehavior", true, cl);
                Class<?> selectedCls = Class.forName("io.netty.handler.ssl.ApplicationProtocolConfig$SelectedListenerFailureBehavior", true, cl);
                Object apn = apnCls.getConstructor(protoCls, selCls, selectedCls, Iterable.class).newInstance(
                        Enum.valueOf((Class<Enum>) protoCls, "ALPN"),
                        Enum.valueOf((Class<Enum>) selCls, "NO_ADVERTISE"),
                        Enum.valueOf((Class<Enum>) selectedCls, "ACCEPT"),
                        List.of("h2", "http/1.1"));
                builderCls.getMethod("applicationProtocolConfig", apnCls).invoke(builder, apn);
            } catch (Throwable ignored) {
                // Proceed without ALPN override if Netty ALPN classes differ.
            }
            return builderCls.getMethod("build").invoke(builder);
        } catch (Throwable ignored) {
            return null;
        }
    }
}
