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
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;

/**
 * Fail-open ClassFileTransformer identifying Dubbo Triple and gRPC invocation
 * classes loaded in the target JVM so runtime hooks can attach cleanly.
 */
public final class TripleInstrumentationTransformer implements ClassFileTransformer {

    private static final String[] TARGET_PREFIXES = {
            "org/apache/dubbo/rpc/protocol/tri/",
            "org/apache/dubbo/registry/xds/",
            "io/grpc/xds/"
    };

    private final Set<String> observedTargetClasses = ConcurrentHashMap.newKeySet();

    @Override
    public byte[] transform(
            ClassLoader loader,
            String className,
            Class<?> classBeingRedefined,
            ProtectionDomain protectionDomain,
            byte[] classfileBuffer) {
        if (className != null && matchesTarget(className)) {
            observedTargetClasses.add(className);
        }
        // Fail-open pass-through unless bytecode rewriting is explicitly enabled.
        return null;
    }

    public static boolean matchesTarget(String internalClassName) {
        for (String prefix : TARGET_PREFIXES) {
            if (internalClassName.startsWith(prefix)) {
                return true;
            }
        }
        return false;
    }

    public Set<String> getObservedTargetClasses() {
        return Collections.unmodifiableSet(observedTargetClasses);
    }
}
