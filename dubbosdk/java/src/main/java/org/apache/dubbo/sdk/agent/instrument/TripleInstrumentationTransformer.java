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

import org.objectweb.asm.ClassReader;
import org.objectweb.asm.ClassVisitor;
import org.objectweb.asm.ClassWriter;
import org.objectweb.asm.MethodVisitor;
import org.objectweb.asm.Opcodes;

import java.lang.instrument.ClassFileTransformer;
import java.security.ProtectionDomain;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;

/**
 * Fail-open ClassFileTransformer identifying Apache Dubbo Triple, Dubbo 3.3+ xDS,
 * HTTP/1.2 transport, and gRPC xDS classes, and rewriting:
 *  - org/apache/dubbo/xds/transport/XdsTransport: injects mTLS SslContext into
 *    NettyChannelBuilder right after useTransportSecurity() for dubbod:26012.
 *  - org/apache/dubbo/rpc/protocol/tri/TripleInvoker: registers runtime hook on doInvoke.
 */
public final class TripleInstrumentationTransformer implements ClassFileTransformer {

    private static final String XDS_TRANSPORT_CLASS = "org/apache/dubbo/xds/transport/XdsTransport";
    private static final String TRIPLE_INVOKER_CLASS = "org/apache/dubbo/rpc/protocol/tri/TripleInvoker";
    private static final String TRIPLE_PROTOCOL_CLASS = "org/apache/dubbo/rpc/protocol/tri/TripleProtocol";
    private static final String NETTY4_SSL_CONTEXTS_CLASS = "org/apache/dubbo/remoting/transport/netty4/ssl/SslContexts";
    private static final String BRIDGE_INTERNAL_NAME = "org/apache/dubbo/sdk/agent/instrument/DubboSdkRuntimeBridge";

    private static final Map<String, String> TARGET_CAPABILITIES = createTargetCapabilities();

    private final Set<String> observedTargetClasses = ConcurrentHashMap.newKeySet();
    private final Set<String> detectedCapabilities = ConcurrentHashMap.newKeySet();

    private static Map<String, String> createTargetCapabilities() {
        Map<String, String> map = new LinkedHashMap<>();
        map.put("org/apache/dubbo/rpc/protocol/tri/", "dubbo-triple");
        map.put("org/apache/dubbo/xds/", "dubbo-xds");
        map.put("org/apache/dubbo/remoting/http12/", "dubbo-http12");
        map.put("org/apache/dubbo/registry/xds/", "dubbo-legacy-xds");
        map.put("io/grpc/xds/", "grpc-xds");
        return Collections.unmodifiableMap(map);
    }

    @Override
    public byte[] transform(
            ClassLoader loader,
            String className,
            Class<?> classBeingRedefined,
            ProtectionDomain protectionDomain,
            byte[] classfileBuffer) {
        if (className == null) {
            return null;
        }
        String capability = classifyTarget(className);
        if (capability != null) {
            observedTargetClasses.add(className);
            detectedCapabilities.add(capability);
        }
        if (classfileBuffer == null || classfileBuffer.length == 0) {
            return null;
        }
        try {
            if (XDS_TRANSPORT_CLASS.equals(className)) {
                return rewriteXdsTransport(classfileBuffer);
            }
            if (TRIPLE_INVOKER_CLASS.equals(className)) {
                return rewriteTripleInvoker(classfileBuffer);
            }
            if (TRIPLE_PROTOCOL_CLASS.equals(className)) {
                return rewriteTripleProtocol(classfileBuffer);
            }
            if (NETTY4_SSL_CONTEXTS_CLASS.equals(className)) {
                return rewriteNetty4SslContexts(classfileBuffer);
            }
        } catch (Throwable ignored) {
            // Fail-open: never break target JVM class loading.
        }
        return null;
    }

    private static byte[] rewriteXdsTransport(byte[] classfileBuffer) {
        ClassReader reader = new ClassReader(classfileBuffer);
        ClassWriter writer = new ClassWriter(reader, ClassWriter.COMPUTE_MAXS);
        final boolean[] modified = {false};
        ClassVisitor visitor = new ClassVisitor(Opcodes.ASM9, writer) {
            @Override
            public MethodVisitor visitMethod(int access, String name, String descriptor, String signature, String[] exceptions) {
                MethodVisitor mv = super.visitMethod(access, name, descriptor, signature, exceptions);
                if (!"connect".equals(name)) {
                    return mv;
                }
                return new MethodVisitor(Opcodes.ASM9, mv) {
                    @Override
                    public void visitMethodInsn(int opcode, String owner, String mName, String mDesc, boolean isInterface) {
                        if ("useTransportSecurity".equals(mName) && mDesc.startsWith("()")) {
                            super.visitMethodInsn(opcode, owner, mName, mDesc, isInterface);
                            if (!mDesc.endsWith(")V")) {
                                // Stack top holds the returned builder reference.
                                super.visitInsn(Opcodes.DUP);
                                super.visitMethodInsn(
                                        Opcodes.INVOKESTATIC,
                                        BRIDGE_INTERNAL_NAME,
                                        "configureXdsTransportTls",
                                        "(Ljava/lang/Object;)V",
                                        false);
                                modified[0] = true;
                            }
                            return;
                        }
                        super.visitMethodInsn(opcode, owner, mName, mDesc, isInterface);
                    }
                };
            }
        };
        reader.accept(visitor, 0);
        return modified[0] ? writer.toByteArray() : null;
    }

    private static byte[] rewriteTripleInvoker(byte[] classfileBuffer) {
        ClassReader reader = new ClassReader(classfileBuffer);
        ClassWriter writer = new ClassWriter(reader, ClassWriter.COMPUTE_MAXS);
        final boolean[] modified = {false};
        ClassVisitor visitor = new ClassVisitor(Opcodes.ASM9, writer) {
            @Override
            public MethodVisitor visitMethod(int access, String name, String descriptor, String signature, String[] exceptions) {
                MethodVisitor mv = super.visitMethod(access, name, descriptor, signature, exceptions);
                if (!"doInvoke".equals(name) || (access & Opcodes.ACC_STATIC) != 0) {
                    return mv;
                }
                return new MethodVisitor(Opcodes.ASM9, mv) {
                    @Override
                    public void visitCode() {
                        super.visitCode();
                        super.visitVarInsn(Opcodes.ALOAD, 0);
                        super.visitMethodInsn(
                                Opcodes.INVOKESTATIC,
                                BRIDGE_INTERNAL_NAME,
                                "onTripleInvokerObserved",
                                "(Ljava/lang/Object;)V",
                                false);
                        modified[0] = true;
                    }
                };
            }
        };
        reader.accept(visitor, 0);
        return modified[0] ? writer.toByteArray() : null;
    }

    private static byte[] rewriteTripleProtocol(byte[] classfileBuffer) {
        ClassReader reader = new ClassReader(classfileBuffer);
        ClassWriter writer = new ClassWriter(reader, ClassWriter.COMPUTE_MAXS);
        final boolean[] modified = {false};
        ClassVisitor visitor = new ClassVisitor(Opcodes.ASM9, writer) {
            @Override
            public MethodVisitor visitMethod(int access, String name, String descriptor, String signature, String[] exceptions) {
                MethodVisitor mv = super.visitMethod(access, name, descriptor, signature, exceptions);
                if (!"refer".equals(name) || (access & Opcodes.ACC_STATIC) != 0
                        || !descriptor.startsWith("(Ljava/lang/Class;Lorg/apache/dubbo/common/URL;)")) {
                    return mv;
                }
                return new MethodVisitor(Opcodes.ASM9, mv) {
                    @Override
                    public void visitCode() {
                        super.visitCode();
                        super.visitVarInsn(Opcodes.ALOAD, 2);
                        super.visitMethodInsn(
                                Opcodes.INVOKESTATIC,
                                BRIDGE_INTERNAL_NAME,
                                "rewriteTripleUrl",
                                "(Ljava/lang/Object;)Ljava/lang/Object;",
                                false);
                        super.visitTypeInsn(Opcodes.CHECKCAST, "org/apache/dubbo/common/URL");
                        super.visitVarInsn(Opcodes.ASTORE, 2);
                        modified[0] = true;
                    }
                };
            }
        };
        reader.accept(visitor, 0);
        return modified[0] ? writer.toByteArray() : null;
    }

    private static byte[] rewriteNetty4SslContexts(byte[] classfileBuffer) {
        ClassReader reader = new ClassReader(classfileBuffer);
        ClassWriter writer = new ClassWriter(reader, ClassWriter.COMPUTE_MAXS);
        final boolean[] modified = {false};
        ClassVisitor visitor = new ClassVisitor(Opcodes.ASM9, writer) {
            @Override
            public MethodVisitor visitMethod(int access, String name, String descriptor, String signature, String[] exceptions) {
                MethodVisitor mv = super.visitMethod(access, name, descriptor, signature, exceptions);
                if ((access & Opcodes.ACC_STATIC) == 0) {
                    return mv;
                }
                if ("clientSslContexts".equals(name)
                        && "(Lorg/apache/dubbo/common/URL;)Ljava/util/function/Supplier;".equals(descriptor)) {
                    return new MethodVisitor(Opcodes.ASM9, mv) {
                        @Override
                        public void visitInsn(int opcode) {
                            if (opcode == Opcodes.ARETURN) {
                                super.visitVarInsn(Opcodes.ALOAD, 0);
                                super.visitMethodInsn(
                                        Opcodes.INVOKESTATIC,
                                        BRIDGE_INTERNAL_NAME,
                                        "enhanceNettyClientSslContextSupplier",
                                        "(Ljava/util/function/Supplier;Ljava/lang/Object;)Ljava/util/function/Supplier;",
                                        false);
                                modified[0] = true;
                            }
                            super.visitInsn(opcode);
                        }
                    };
                }
                if ("buildClientSslContext".equals(name)
                        && "(Lorg/apache/dubbo/common/URL;)Lio/netty/handler/ssl/SslContext;".equals(descriptor)) {
                    return new MethodVisitor(Opcodes.ASM9, mv) {
                        @Override
                        public void visitInsn(int opcode) {
                            if (opcode == Opcodes.ARETURN) {
                                super.visitVarInsn(Opcodes.ALOAD, 0);
                                super.visitMethodInsn(
                                        Opcodes.INVOKESTATIC,
                                        BRIDGE_INTERNAL_NAME,
                                        "enhanceNettyClientSslContext",
                                        "(Ljava/lang/Object;Ljava/lang/Object;)Ljava/lang/Object;",
                                        false);
                                super.visitTypeInsn(Opcodes.CHECKCAST, "io/netty/handler/ssl/SslContext");
                                modified[0] = true;
                            }
                            super.visitInsn(opcode);
                        }
                    };
                }
                return mv;
            }
        };
        reader.accept(visitor, 0);
        return modified[0] ? writer.toByteArray() : null;
    }

    public static String classifyTarget(String internalClassName) {
        if (internalClassName == null) {
            return null;
        }
        for (Map.Entry<String, String> entry : TARGET_CAPABILITIES.entrySet()) {
            if (internalClassName.startsWith(entry.getKey())) {
                return entry.getValue();
            }
        }
        return null;
    }

    public static boolean matchesTarget(String internalClassName) {
        return classifyTarget(internalClassName) != null;
    }

    public Set<String> getObservedTargetClasses() {
        return Collections.unmodifiableSet(observedTargetClasses);
    }

    public Set<String> getDetectedCapabilities() {
        return Collections.unmodifiableSet(detectedCapabilities);
    }
}
