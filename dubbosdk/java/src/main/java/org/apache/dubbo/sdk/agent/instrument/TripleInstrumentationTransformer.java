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

import java.lang.instrument.ClassFileTransformer;
import java.security.ProtectionDomain;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;

/**
 * Fail-open ClassFileTransformer identifying Apache Dubbo Triple, Dubbo 3.3+ xDS,
 * HTTP/1.2 transport, and gRPC xDS classes loaded in the target JVM.
 */
public final class TripleInstrumentationTransformer implements ClassFileTransformer {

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
        if (className != null) {
            String capability = classifyTarget(className);
            if (capability != null) {
                observedTargetClasses.add(className);
                detectedCapabilities.add(capability);
            }
        }
        // Fail-open pass-through unless bytecode rewriting is explicitly enabled.
        return null;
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
