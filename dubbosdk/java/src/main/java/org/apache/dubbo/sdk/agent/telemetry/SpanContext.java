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
package org.apache.dubbo.sdk.agent.telemetry;

import java.security.SecureRandom;
import java.util.Optional;

/**
 * W3C Trace Context (traceparent) representation with parentbased_traceidratio sampling.
 */
public record SpanContext(String traceId, String spanId, String parentSpanId, boolean sampled) {

    private static final SecureRandom RANDOM = new SecureRandom();
    private static final char[] HEX = "0123456789abcdef".toCharArray();

    public static SpanContext newRoot(double samplingRatio) {
        String traceId = randomHex(16);
        String spanId = randomHex(8);
        boolean sampled = shouldSample(traceId, samplingRatio);
        return new SpanContext(traceId, spanId, "", sampled);
    }

    public static SpanContext childOf(SpanContext parent) {
        return new SpanContext(parent.traceId(), randomHex(8), parent.spanId(), parent.sampled());
    }

    public static Optional<SpanContext> parseTraceParent(String header) {
        if (header == null) {
            return Optional.empty();
        }
        String[] parts = header.trim().split("-");
        if (parts.length != 4) {
            return Optional.empty();
        }
        String version = parts[0];
        String traceId = parts[1].toLowerCase();
        String spanId = parts[2].toLowerCase();
        String flags = parts[3].toLowerCase();
        if (!"00".equals(version) || !isValidHex(traceId, 32) || !isValidHex(spanId, 16) || !isValidHex(flags, 2)) {
            return Optional.empty();
        }
        if (isAllZero(traceId) || isAllZero(spanId)) {
            return Optional.empty();
        }
        int flagBits = Integer.parseInt(flags, 16);
        return Optional.of(new SpanContext(traceId, spanId, "", (flagBits & 0x01) == 1));
    }

    public String toTraceParent() {
        return "00-" + traceId + "-" + spanId + "-" + (sampled ? "01" : "00");
    }

    public static boolean shouldSample(String traceId, double ratio) {
        if (ratio <= 0.0) {
            return false;
        }
        if (ratio >= 1.0) {
            return true;
        }
        // Deterministic ratio sampling on lowest 64 bits of traceId.
        long low = Long.parseUnsignedLong(traceId.substring(16), 16);
        long threshold = (long) (ratio * Long.MAX_VALUE);
        return (low & Long.MAX_VALUE) < threshold;
    }

    private static String randomHex(int numBytes) {
        byte[] bytes = new byte[numBytes];
        RANDOM.nextBytes(bytes);
        char[] out = new char[numBytes * 2];
        for (int i = 0; i < numBytes; i++) {
            int v = bytes[i] & 0xFF;
            out[i * 2] = HEX[v >>> 4];
            out[i * 2 + 1] = HEX[v & 0x0F];
        }
        return new String(out);
    }

    private static boolean isValidHex(String s, int expectedLen) {
        if (s.length() != expectedLen) {
            return false;
        }
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            boolean hex = (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f');
            if (!hex) {
                return false;
            }
        }
        return true;
    }

    private static boolean isAllZero(String s) {
        for (int i = 0; i < s.length(); i++) {
            if (s.charAt(i) != '0') {
                return false;
            }
        }
        return true;
    }
}
