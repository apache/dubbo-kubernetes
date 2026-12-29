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
import org.apache.dubbo.sdk.agent.xds.XdsSnapshot;
import org.junit.jupiter.api.Test;

import java.util.List;
import java.util.Map;

import static org.junit.jupiter.api.Assertions.*;

class DubboSdkAgentTest {

    @Test
    void bootsFailOpenWiresBridgeAndTracksTripleClasses() {
        DubboSdkAgent agent = DubboSdkAgent.startFailOpen(
                "xdsAddress=dubbod.dubbo-system.svc:26012",
                null,
                Map.of("POD_NAMESPACE", "demo"),
                false);
        assertNotNull(agent);
        try {
            assertSame(agent, DubboSdkAgent.getInstance());
            agent.getXdsClient().updateSnapshot(new XdsSnapshot(
                    "v1",
                    Map.of("demo.svc", List.of(new XdsSnapshot.RouteRule("/", "demo-cluster", 100))),
                    Map.of("demo-cluster", List.of(new XdsSnapshot.Endpoint("10.1.0.5", 50051, 1, true)))
            ));

            var ep = DubboSdkRuntimeBridge.resolveEndpoint("demo.svc", "/Hello/Say");
            assertTrue(ep.isPresent());
            assertEquals("10.1.0.5:50051", ep.get().address());

            TripleInstrumentationTransformer transformer = agent.getTransformer();
            assertNull(transformer.transform(null, "org/apache/dubbo/rpc/protocol/tri/TripleInvoker", null, null, new byte[0]));
            assertNull(transformer.transform(null, "org/apache/dubbo/xds/bootstrap/Bootstrapper", null, null, new byte[0]));
            assertNull(transformer.transform(null, "org/apache/dubbo/remoting/http12/h2/Http2ServerChannelObserver", null, null, new byte[0]));
            assertNull(transformer.transform(null, "com/example/UnrelatedService", null, null, new byte[0]));
            assertTrue(transformer.getObservedTargetClasses().contains("org/apache/dubbo/rpc/protocol/tri/TripleInvoker"));
            assertTrue(transformer.getObservedTargetClasses().contains("org/apache/dubbo/xds/bootstrap/Bootstrapper"));
            assertTrue(transformer.getObservedTargetClasses().contains("org/apache/dubbo/remoting/http12/h2/Http2ServerChannelObserver"));
            assertFalse(transformer.getObservedTargetClasses().contains("com/example/UnrelatedService"));
            assertTrue(DubboSdkRuntimeBridge.getDetectedCapabilities().contains("dubbo-triple"));
            assertTrue(DubboSdkRuntimeBridge.getDetectedCapabilities().contains("dubbo-xds"));
            assertTrue(DubboSdkRuntimeBridge.getDetectedCapabilities().contains("dubbo-http12"));
        } finally {
            agent.close();
        }
        assertNull(DubboSdkAgent.getInstance());
    }
}
