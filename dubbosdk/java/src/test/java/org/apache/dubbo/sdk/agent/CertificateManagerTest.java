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

import org.apache.dubbo.sdk.agent.security.CertificateManager;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;

import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.KeyStore;
import java.security.PrivateKey;
import java.security.cert.Certificate;
import java.util.Base64;

import static org.junit.jupiter.api.Assertions.*;

class CertificateManagerTest {

    @Test
    void loadsPemCredentialsAndHotReloadsOnRotation(@TempDir Path dir) throws Exception {
        Path certPath = dir.resolve("cert-chain.pem");
        Path keyPath = dir.resolve("key.pem");
        Path rootPath = dir.resolve("root-cert.pem");

        generateSelfSignedPem(dir.resolve("ks1.p12"), "CN=workload-v1", certPath, keyPath, rootPath);

        try (CertificateManager cm = new CertificateManager(certPath, keyPath, rootPath)) {
            assertNotNull(cm.getSslContext());
            assertEquals(1L, cm.getReloadCount());
            assertFalse(cm.reloadIfChanged(), "Unchanged files should not trigger reload");

            // Capture key/trust managers once (as Netty SslContext does) and verify rotation reflects live.
            var km = cm.getKeyManager();
            var tm = cm.getTrustManager();
            assertEquals("CN=workload-v1", km.getCertificateChain("workload")[0].getSubjectX500Principal().getName());
            assertEquals("CN=workload-v1", tm.getAcceptedIssuers()[0].getSubjectX500Principal().getName());

            // Rotate credentials on disk and verify zero-downtime reload
            generateSelfSignedPem(dir.resolve("ks2.p12"), "CN=workload-v2", certPath, keyPath, rootPath);
            assertTrue(cm.reloadIfChanged(), "Rotated files should trigger reload");
            assertEquals(2L, cm.getReloadCount());
            assertEquals("CN=workload-v2", km.getCertificateChain("workload")[0].getSubjectX500Principal().getName());
            assertEquals("CN=workload-v2", tm.getAcceptedIssuers()[0].getSubjectX500Principal().getName());
        }
    }

    private static void generateSelfSignedPem(Path keystore, String dname, Path certOut, Path keyOut, Path rootOut)
            throws Exception {
        Process p = new ProcessBuilder(
                "keytool", "-genkeypair",
                "-alias", "workload",
                "-keyalg", "RSA",
                "-keysize", "2048",
                "-validity", "1",
                "-dname", dname,
                "-keystore", keystore.toString(),
                "-storetype", "PKCS12",
                "-storepass", "changeit",
                "-keypass", "changeit"
        ).redirectErrorStream(true).start();
        int exit = p.waitFor();
        assertEquals(0, exit, "keytool failed: " + new String(p.getInputStream().readAllBytes(), StandardCharsets.UTF_8));

        KeyStore ks = KeyStore.getInstance("PKCS12");
        try (InputStream in = Files.newInputStream(keystore)) {
            ks.load(in, "changeit".toCharArray());
        }
        PrivateKey key = (PrivateKey) ks.getKey("workload", "changeit".toCharArray());
        Certificate cert = ks.getCertificate("workload");

        String certPem = toPem("CERTIFICATE", cert.getEncoded());
        String keyPem = toPem("PRIVATE KEY", key.getEncoded());
        Files.writeString(certOut, certPem, StandardCharsets.UTF_8);
        Files.writeString(rootOut, certPem, StandardCharsets.UTF_8);
        Files.writeString(keyOut, keyPem, StandardCharsets.UTF_8);
    }

    private static String toPem(String type, byte[] der) {
        String encoded = Base64.getMimeEncoder(64, new byte[]{'\n'}).encodeToString(der);
        return "-----BEGIN " + type + "-----\n" + encoded + "\n-----END " + type + "-----\n";
    }
}
