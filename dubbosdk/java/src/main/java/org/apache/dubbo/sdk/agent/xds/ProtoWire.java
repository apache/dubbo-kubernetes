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
package org.apache.dubbo.sdk.agent.xds;

import javax.net.ssl.SSLContext;
import javax.net.ssl.SSLParameters;
import javax.net.ssl.SSLSocket;
import java.io.ByteArrayOutputStream;
import java.io.Closeable;
import java.io.DataInputStream;
import java.io.EOFException;
import java.io.IOException;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Zero-dependency Protobuf wire codec and RFC 7540 HTTP/2 gRPC client for
 * dubbod's /service.discovery.v1.AggregatedDiscoveryService/StreamAggregatedResources.
 */
public final class ProtoWire {

    public static final String ADS_PATH =
            "/service.discovery.v1.AggregatedDiscoveryService/StreamAggregatedResources";
    public static final String TYPE_LISTENER = "type.googleapis.com/listener.v1.Listener";
    public static final String TYPE_ROUTE = "type.googleapis.com/route.v1.RouteConfiguration";
    public static final String TYPE_CLUSTER = "type.googleapis.com/cluster.v1.Cluster";
    public static final String TYPE_ENDPOINT = "type.googleapis.com/endpoint.v1.ClusterLoadAssignment";
    public static final String TYPE_HCM =
            "type.googleapis.com/extensions.filters.network.http_connection_manager.v1.HttpConnectionManager";

    public static final byte[] H2_PREFACE = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n".getBytes(StandardCharsets.US_ASCII);
    public static final int FRAME_DATA = 0x0;
    public static final int FRAME_HEADERS = 0x1;
    public static final int FRAME_RST_STREAM = 0x3;
    public static final int FRAME_SETTINGS = 0x4;
    public static final int FRAME_PING = 0x6;
    public static final int FRAME_GOAWAY = 0x7;
    public static final int FRAME_WINDOW_UPDATE = 0x8;
    public static final int FLAG_ACK = 0x1;
    public static final int FLAG_END_STREAM = 0x1;
    public static final int FLAG_END_HEADERS = 0x4;

    private ProtoWire() {
    }

    public record Field(int fieldNum, int wireType, long varint, byte[] bytes) {
        public String asString() {
            return new String(bytes, StandardCharsets.UTF_8);
        }
    }

    public record AnyMessage(String typeUrl, byte[] value) {
    }

    public record DiscoveryResponse(String versionInfo, String typeUrl, String nonce, List<AnyMessage> resources) {
    }

    public record ListenerInfo(String name, List<String> rdsNames, List<Map<String, List<XdsSnapshot.RouteRule>>> inlineRoutes) {
    }

    public record ClusterInfo(String name, String edsServiceName) {
    }

    public record ClaInfo(String clusterName, List<XdsSnapshot.Endpoint> endpoints) {
    }

    public static void writeVarint(ByteArrayOutputStream out, long value) {
        long v = value;
        while (true) {
            if ((v & ~0x7FL) == 0) {
                out.write((int) v);
                return;
            }
            out.write(((int) v & 0x7F) | 0x80);
            v >>>= 7;
        }
    }

    public static void writeString(ByteArrayOutputStream out, int fieldNum, String value) {
        if (value == null || value.isEmpty()) {
            return;
        }
        byte[] raw = value.getBytes(StandardCharsets.UTF_8);
        writeBytes(out, fieldNum, raw);
    }

    public static void writeBytes(ByteArrayOutputStream out, int fieldNum, byte[] value) {
        if (value == null || value.length == 0) {
            return;
        }
        writeVarint(out, ((long) fieldNum << 3) | 2);
        writeVarint(out, value.length);
        out.write(value, 0, value.length);
    }

    public static void writeUint32(ByteArrayOutputStream out, int fieldNum, int value) {
        if (value == 0) {
            return;
        }
        writeVarint(out, ((long) fieldNum << 3));
        writeVarint(out, Integer.toUnsignedLong(value));
    }

    public static List<Field> decodeFields(byte[] buf) {
        List<Field> out = new ArrayList<>();
        int pos = 0;
        while (pos < buf.length) {
            long[] tagRes = readVarint(buf, pos);
            long tag = tagRes[0];
            pos = (int) tagRes[1];
            int fieldNum = (int) (tag >>> 3);
            int wireType = (int) (tag & 0x7);
            switch (wireType) {
                case 0 -> {
                    long[] valRes = readVarint(buf, pos);
                    pos = (int) valRes[1];
                    out.add(new Field(fieldNum, wireType, valRes[0], new byte[0]));
                }
                case 1 -> {
                    byte[] slice = new byte[8];
                    System.arraycopy(buf, pos, slice, 0, 8);
                    pos += 8;
                    out.add(new Field(fieldNum, wireType, 0, slice));
                }
                case 2 -> {
                    long[] lenRes = readVarint(buf, pos);
                    int len = (int) lenRes[0];
                    pos = (int) lenRes[1];
                    byte[] slice = new byte[len];
                    System.arraycopy(buf, pos, slice, 0, len);
                    pos += len;
                    out.add(new Field(fieldNum, wireType, 0, slice));
                }
                case 5 -> {
                    byte[] slice = new byte[4];
                    System.arraycopy(buf, pos, slice, 0, 4);
                    pos += 4;
                    out.add(new Field(fieldNum, wireType, 0, slice));
                }
                default -> throw new IllegalArgumentException("Unsupported protobuf wire type: " + wireType);
            }
        }
        return out;
    }

    private static long[] readVarint(byte[] buf, int offset) {
        long result = 0;
        int shift = 0;
        int pos = offset;
        while (pos < buf.length) {
            int b = buf[pos++] & 0xFF;
            result |= (long) (b & 0x7F) << shift;
            if ((b & 0x80) == 0) {
                return new long[]{result, pos};
            }
            shift += 7;
            if (shift > 64) {
                throw new IllegalArgumentException("Protobuf varint overflow");
            }
        }
        throw new IllegalArgumentException("Truncated protobuf varint");
    }

    public static byte[] encodeAny(String typeUrl, byte[] value) {
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        writeString(out, 1, typeUrl);
        writeBytes(out, 2, value);
        return out.toByteArray();
    }

    public static AnyMessage decodeAny(byte[] buf) {
        String typeUrl = "";
        byte[] value = new byte[0];
        for (Field f : decodeFields(buf)) {
            if (f.fieldNum() == 1 && f.wireType() == 2) {
                typeUrl = f.asString();
            } else if (f.fieldNum() == 2 && f.wireType() == 2) {
                value = f.bytes();
            }
        }
        return new AnyMessage(typeUrl, value);
    }

    public static byte[] encodeDiscoveryRequest(
            String versionInfo,
            String nodeId,
            String namespace,
            List<String> resourceNames,
            String typeUrl,
            String responseNonce,
            String errorMessage) {
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        writeString(out, 1, versionInfo);
        if (nodeId != null && !nodeId.isEmpty()) {
            ByteArrayOutputStream meta = new ByteArrayOutputStream();
            writeStructEntry(meta, "GENERATOR", "triple");
            writeStructEntry(meta, "NAMESPACE", namespace == null || namespace.isEmpty() ? "default" : namespace);
            ByteArrayOutputStream node = new ByteArrayOutputStream();
            writeString(node, 1, nodeId);
            writeBytes(node, 3, meta.toByteArray());
            writeBytes(out, 2, node.toByteArray());
        }
        if (resourceNames != null) {
            for (String name : resourceNames) {
                writeString(out, 3, name);
            }
        }
        writeString(out, 4, typeUrl);
        writeString(out, 5, responseNonce);
        if (errorMessage != null && !errorMessage.isEmpty()) {
            ByteArrayOutputStream status = new ByteArrayOutputStream();
            writeUint32(status, 1, 3);
            writeString(status, 2, errorMessage);
            writeBytes(out, 6, status.toByteArray());
        }
        return out.toByteArray();
    }

    private static void writeStructEntry(ByteArrayOutputStream structOut, String key, String value) {
        ByteArrayOutputStream valMsg = new ByteArrayOutputStream();
        writeString(valMsg, 3, value);
        ByteArrayOutputStream entry = new ByteArrayOutputStream();
        writeString(entry, 1, key);
        writeBytes(entry, 2, valMsg.toByteArray());
        writeBytes(structOut, 1, entry.toByteArray());
    }

    public static byte[] encodeDiscoveryResponse(
            String versionInfo,
            String typeUrl,
            String nonce,
            List<AnyMessage> resources) {
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        writeString(out, 1, versionInfo);
        if (resources != null) {
            for (AnyMessage res : resources) {
                writeBytes(out, 2, encodeAny(res.typeUrl(), res.value()));
            }
        }
        writeString(out, 4, typeUrl);
        writeString(out, 5, nonce);
        return out.toByteArray();
    }

    public static DiscoveryResponse decodeDiscoveryResponse(byte[] buf) {
        String version = "";
        String typeUrl = "";
        String nonce = "";
        List<AnyMessage> resources = new ArrayList<>();
        for (Field f : decodeFields(buf)) {
            if (f.fieldNum() == 1 && f.wireType() == 2) {
                version = f.asString();
            } else if (f.fieldNum() == 2 && f.wireType() == 2) {
                resources.add(decodeAny(f.bytes()));
            } else if (f.fieldNum() == 4 && f.wireType() == 2) {
                typeUrl = f.asString();
            } else if (f.fieldNum() == 5 && f.wireType() == 2) {
                nonce = f.asString();
            }
        }
        return new DiscoveryResponse(version, typeUrl, nonce, resources);
    }

    private static int decodeUInt32Value(byte[] buf) {
        for (Field f : decodeFields(buf)) {
            if (f.fieldNum() == 1 && f.wireType() == 0) {
                return (int) f.varint();
            }
        }
        return 0;
    }

    public static ListenerInfo decodeListener(byte[] buf) {
        String name = "";
        List<String> rdsNames = new ArrayList<>();
        List<Map<String, List<XdsSnapshot.RouteRule>>> inlineRoutes = new ArrayList<>();
        for (Field f : decodeFields(buf)) {
            if (f.fieldNum() == 1 && f.wireType() == 2) {
                name = f.asString();
            } else if (f.fieldNum() == 19 && f.wireType() == 2) {
                for (Field af : decodeFields(f.bytes())) {
                    if (af.fieldNum() == 1 && af.wireType() == 2) {
                        AnyMessage hcmAny = decodeAny(af.bytes());
                        for (Field hf : decodeFields(hcmAny.value())) {
                            if (hf.fieldNum() == 3 && hf.wireType() == 2) {
                                for (Field rf : decodeFields(hf.bytes())) {
                                    if (rf.fieldNum() == 2 && rf.wireType() == 2) {
                                        rdsNames.add(rf.asString());
                                    }
                                }
                            } else if (hf.fieldNum() == 4 && hf.wireType() == 2) {
                                inlineRoutes.add(decodeRouteConfiguration(hf.bytes()));
                            }
                        }
                    }
                }
            }
        }
        return new ListenerInfo(name, rdsNames, inlineRoutes);
    }

    public static Map<String, List<XdsSnapshot.RouteRule>> decodeRouteConfiguration(byte[] buf) {
        Map<String, List<XdsSnapshot.RouteRule>> byDomain = new LinkedHashMap<>();
        for (Field f : decodeFields(buf)) {
            if (f.fieldNum() == 2 && f.wireType() == 2) {
                List<String> domains = new ArrayList<>();
                List<XdsSnapshot.RouteRule> rules = new ArrayList<>();
                for (Field vf : decodeFields(f.bytes())) {
                    if (vf.fieldNum() == 2 && vf.wireType() == 2) {
                        domains.add(vf.asString());
                    } else if (vf.fieldNum() == 3 && vf.wireType() == 2) {
                        String prefix = "/";
                        List<XdsSnapshot.RouteRule> routeTargets = new ArrayList<>();
                        for (Field rf : decodeFields(vf.bytes())) {
                            if (rf.fieldNum() == 2 && rf.wireType() == 2) {
                                for (Field mf : decodeFields(rf.bytes())) {
                                    if ((mf.fieldNum() == 1 || mf.fieldNum() == 2) && mf.wireType() == 2) {
                                        String p = mf.asString();
                                        if (!p.isEmpty()) {
                                            prefix = p;
                                        }
                                    }
                                }
                            } else if (rf.fieldNum() == 3 && rf.wireType() == 2) {
                                for (Field af : decodeFields(rf.bytes())) {
                                    if (af.fieldNum() == 1 && af.wireType() == 2) {
                                        routeTargets.add(new XdsSnapshot.RouteRule(prefix, af.asString(), 100));
                                    } else if (af.fieldNum() == 3 && af.wireType() == 2) {
                                        for (Field wf : decodeFields(af.bytes())) {
                                            if (wf.fieldNum() == 1 && wf.wireType() == 2) {
                                                String cname = "";
                                                int weight = 1;
                                                for (Field cwf : decodeFields(wf.bytes())) {
                                                    if (cwf.fieldNum() == 1 && cwf.wireType() == 2) {
                                                        cname = cwf.asString();
                                                    } else if (cwf.fieldNum() == 2 && cwf.wireType() == 2) {
                                                        int w = decodeUInt32Value(cwf.bytes());
                                                        weight = w > 0 ? w : 1;
                                                    }
                                                }
                                                if (!cname.isEmpty()) {
                                                    routeTargets.add(new XdsSnapshot.RouteRule(prefix, cname, weight));
                                                }
                                            }
                                        }
                                    }
                                }
                            }
                        }
                        for (XdsSnapshot.RouteRule rr : routeTargets) {
                            rules.add(new XdsSnapshot.RouteRule(prefix, rr.clusterName(), rr.weight()));
                        }
                    }
                }
                for (String d : domains) {
                    if (!d.isEmpty()) {
                        byDomain.computeIfAbsent(d, k -> new ArrayList<>()).addAll(rules);
                    }
                }
            }
        }
        return byDomain;
    }

    public static ClusterInfo decodeCluster(byte[] buf) {
        String name = "";
        String eds = "";
        for (Field f : decodeFields(buf)) {
            if (f.fieldNum() == 1 && f.wireType() == 2) {
                name = f.asString();
            } else if (f.fieldNum() == 3 && f.wireType() == 2) {
                for (Field ef : decodeFields(f.bytes())) {
                    if (ef.fieldNum() == 2 && ef.wireType() == 2) {
                        eds = ef.asString();
                    }
                }
            }
        }
        return new ClusterInfo(name, eds.isEmpty() ? name : eds);
    }

    public static ClaInfo decodeClusterLoadAssignment(byte[] buf) {
        String clusterName = "";
        List<XdsSnapshot.Endpoint> endpoints = new ArrayList<>();
        for (Field f : decodeFields(buf)) {
            if (f.fieldNum() == 1 && f.wireType() == 2) {
                clusterName = f.asString();
            } else if (f.fieldNum() == 2 && f.wireType() == 2) {
                for (Field lf : decodeFields(f.bytes())) {
                    if (lf.fieldNum() == 2 && lf.wireType() == 2) {
                        String host = "";
                        int port = 0;
                        int healthStatus = 0;
                        int weight = 1;
                        for (Field lbf : decodeFields(lf.bytes())) {
                            if (lbf.fieldNum() == 1 && lbf.wireType() == 2) {
                                for (Field epf : decodeFields(lbf.bytes())) {
                                    if (epf.fieldNum() == 1 && epf.wireType() == 2) {
                                        for (Field af : decodeFields(epf.bytes())) {
                                            if (af.fieldNum() == 1 && af.wireType() == 2) {
                                                for (Field saf : decodeFields(af.bytes())) {
                                                    if (saf.fieldNum() == 2 && saf.wireType() == 2) {
                                                        host = saf.asString();
                                                    } else if (saf.fieldNum() == 3 && saf.wireType() == 0) {
                                                        port = (int) saf.varint();
                                                    }
                                                }
                                            }
                                        }
                                    }
                                }
                            } else if (lbf.fieldNum() == 2 && lbf.wireType() == 0) {
                                healthStatus = (int) lbf.varint();
                            } else if (lbf.fieldNum() == 4 && lbf.wireType() == 2) {
                                int w = decodeUInt32Value(lbf.bytes());
                                weight = w > 0 ? w : 1;
                            }
                        }
                        if (!host.isEmpty() && port > 0) {
                            endpoints.add(new XdsSnapshot.Endpoint(host, port, weight, healthStatus == 0 || healthStatus == 1));
                        }
                    }
                }
            }
        }
        return new ClaInfo(clusterName, endpoints);
    }

    public static byte[] encodeHpackLiteralHeaders(List<Map.Entry<String, String>> headers) {
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        for (Map.Entry<String, String> entry : headers) {
            out.write(0x00);
            writeHpackString(out, entry.getKey());
            writeHpackString(out, entry.getValue());
        }
        return out.toByteArray();
    }

    private static void writeHpackString(ByteArrayOutputStream out, String s) {
        byte[] raw = s.getBytes(StandardCharsets.UTF_8);
        int len = raw.length;
        if (len < 127) {
            out.write(len);
        } else {
            out.write(127);
            int rem = len - 127;
            while (rem >= 128) {
                out.write((rem & 0x7F) | 0x80);
                rem >>>= 7;
            }
            out.write(rem);
        }
        out.write(raw, 0, raw.length);
    }

    public static byte[] h2Frame(int frameType, int flags, int streamId, byte[] payload) {
        int len = payload.length;
        byte[] out = new byte[9 + len];
        out[0] = (byte) ((len >>> 16) & 0xFF);
        out[1] = (byte) ((len >>> 8) & 0xFF);
        out[2] = (byte) (len & 0xFF);
        out[3] = (byte) frameType;
        out[4] = (byte) flags;
        int sid = streamId & 0x7FFFFFFF;
        out[5] = (byte) ((sid >>> 24) & 0xFF);
        out[6] = (byte) ((sid >>> 16) & 0xFF);
        out[7] = (byte) ((sid >>> 8) & 0xFF);
        out[8] = (byte) (sid & 0xFF);
        System.arraycopy(payload, 0, out, 9, len);
        return out;
    }

    public static byte[] frameGrpcMessage(byte[] payload) {
        int len = payload.length;
        byte[] out = new byte[5 + len];
        out[0] = 0;
        out[1] = (byte) ((len >>> 24) & 0xFF);
        out[2] = (byte) ((len >>> 16) & 0xFF);
        out[3] = (byte) ((len >>> 8) & 0xFF);
        out[4] = (byte) (len & 0xFF);
        System.arraycopy(payload, 0, out, 5, len);
        return out;
    }

    public static byte[] uint32Be(int v) {
        return new byte[]{
                (byte) ((v >>> 24) & 0xFF),
                (byte) ((v >>> 16) & 0xFF),
                (byte) ((v >>> 8) & 0xFF),
                (byte) (v & 0xFF)
        };
    }

    public static final class H2GrpcAdsStream implements Closeable {
        private final Socket socket;
        private final DataInputStream in;
        private final OutputStream out;
        private final int streamId = 1;
        private final ByteArrayOutputStream rxBuf = new ByteArrayOutputStream();

        public H2GrpcAdsStream(String host, int port, boolean useTls, SSLContext sslContext, int timeoutMs) throws IOException {
            Socket sock;
            if (useTls) {
                SSLContext ctx = sslContext != null ? sslContext : defaultSslContext();
                SSLSocket sslSock = (SSLSocket) ctx.getSocketFactory().createSocket();
                sslSock.connect(new InetSocketAddress(host, port), timeoutMs);
                sslSock.setSoTimeout(timeoutMs);
                SSLParameters params = sslSock.getSSLParameters();
                params.setApplicationProtocols(new String[]{"h2"});
                sslSock.setSSLParameters(params);
                sslSock.startHandshake();
                sock = sslSock;
            } else {
                sock = new Socket();
                sock.connect(new InetSocketAddress(host, port), timeoutMs);
                sock.setSoTimeout(timeoutMs);
            }
            this.socket = sock;
            this.in = new DataInputStream(sock.getInputStream());
            this.out = sock.getOutputStream();

            out.write(H2_PREFACE);
            out.write(h2Frame(FRAME_SETTINGS, 0, 0, new byte[0]));
            out.write(h2Frame(FRAME_WINDOW_UPDATE, 0, 0, uint32Be(16 * 1024 * 1024)));
            byte[] hdrs = encodeHpackLiteralHeaders(List.of(
                    Map.entry(":method", "POST"),
                    Map.entry(":scheme", useTls ? "https" : "http"),
                    Map.entry(":path", ADS_PATH),
                    Map.entry(":authority", host + ":" + port),
                    Map.entry("content-type", "application/grpc"),
                    Map.entry("te", "trailers")
            ));
            out.write(h2Frame(FRAME_HEADERS, FLAG_END_HEADERS, streamId, hdrs));
            out.flush();
        }

        private static SSLContext defaultSslContext() throws IOException {
            try {
                return SSLContext.getDefault();
            } catch (Exception e) {
                throw new IOException("Unable to load default SSLContext", e);
            }
        }

        public void sendMessage(byte[] payload) throws IOException {
            byte[] framed = frameGrpcMessage(payload);
            int offset = 0;
            while (offset < framed.length) {
                int len = Math.min(16384, framed.length - offset);
                byte[] chunk = new byte[len];
                System.arraycopy(framed, offset, chunk, 0, len);
                out.write(h2Frame(FRAME_DATA, 0, streamId, chunk));
                offset += len;
            }
            out.flush();
        }

        public byte[] recvMessage() throws IOException {
            while (true) {
                byte[] buffered = rxBuf.toByteArray();
                if (buffered.length >= 5) {
                    int msgLen = ((buffered[1] & 0xFF) << 24)
                            | ((buffered[2] & 0xFF) << 16)
                            | ((buffered[3] & 0xFF) << 8)
                            | (buffered[4] & 0xFF);
                    if (buffered.length >= 5 + msgLen) {
                        byte[] msg = new byte[msgLen];
                        System.arraycopy(buffered, 5, msg, 0, msgLen);
                        rxBuf.reset();
                        rxBuf.write(buffered, 5 + msgLen, buffered.length - (5 + msgLen));
                        return msg;
                    }
                }

                byte[] hdr = new byte[9];
                in.readFully(hdr);
                int len = ((hdr[0] & 0xFF) << 16) | ((hdr[1] & 0xFF) << 8) | (hdr[2] & 0xFF);
                int ftype = hdr[3] & 0xFF;
                int flags = hdr[4] & 0xFF;
                int sid = (((hdr[5] & 0x7F) << 24) | ((hdr[6] & 0xFF) << 16) | ((hdr[7] & 0xFF) << 8) | (hdr[8] & 0xFF));
                byte[] payload = new byte[len];
                if (len > 0) {
                    in.readFully(payload);
                }

                if (ftype == FRAME_SETTINGS) {
                    if ((flags & FLAG_ACK) == 0) {
                        out.write(h2Frame(FRAME_SETTINGS, FLAG_ACK, 0, new byte[0]));
                        out.flush();
                    }
                } else if (ftype == FRAME_PING) {
                    if ((flags & FLAG_ACK) == 0) {
                        out.write(h2Frame(FRAME_PING, FLAG_ACK, 0, payload));
                        out.flush();
                    }
                } else if (ftype == FRAME_DATA && sid == streamId) {
                    int start = 0;
                    int end = payload.length;
                    if ((flags & 0x08) != 0 && payload.length > 0) {
                        int pad = payload[0] & 0xFF;
                        start = 1;
                        end = Math.max(start, payload.length - pad);
                    }
                    if (end > start) {
                        rxBuf.write(payload, start, end - start);
                    }
                    if (len > 0) {
                        byte[] inc = uint32Be(len);
                        out.write(h2Frame(FRAME_WINDOW_UPDATE, 0, 0, inc));
                        out.write(h2Frame(FRAME_WINDOW_UPDATE, 0, streamId, inc));
                        out.flush();
                    }
                    if ((flags & FLAG_END_STREAM) != 0 && rxBuf.size() < 5) {
                        throw new EOFException("ADS stream closed by server");
                    }
                } else if (ftype == FRAME_HEADERS && sid == streamId) {
                    if ((flags & FLAG_END_STREAM) != 0 && rxBuf.size() < 5) {
                        throw new EOFException("ADS stream ended with trailers");
                    }
                } else if (ftype == FRAME_RST_STREAM || ftype == FRAME_GOAWAY) {
                    throw new EOFException("HTTP/2 stream terminated (frame=" + ftype + ")");
                }
            }
        }

        @Override
        public void close() {
            try {
                out.write(h2Frame(FRAME_DATA, FLAG_END_STREAM, streamId, new byte[0]));
                out.flush();
            } catch (Exception ignored) {
            }
            try {
                socket.close();
            } catch (Exception ignored) {
            }
        }
    }
}
