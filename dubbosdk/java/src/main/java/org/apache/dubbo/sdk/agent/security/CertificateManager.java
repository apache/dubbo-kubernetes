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
package org.apache.dubbo.sdk.agent.security;

import javax.net.ssl.KeyManager;
import javax.net.ssl.KeyManagerFactory;
import javax.net.ssl.SSLContext;
import javax.net.ssl.SSLEngine;
import javax.net.ssl.TrustManager;
import javax.net.ssl.TrustManagerFactory;
import javax.net.ssl.X509ExtendedKeyManager;
import javax.net.ssl.X509ExtendedTrustManager;
import java.io.ByteArrayInputStream;
import java.io.Closeable;
import java.io.IOException;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.GeneralSecurityException;
import java.security.KeyFactory;
import java.security.KeyStore;
import java.security.MessageDigest;
import java.security.Principal;
import java.security.PrivateKey;
import java.security.SecureRandom;
import java.security.cert.Certificate;
import java.security.cert.CertificateException;
import java.security.cert.CertificateFactory;
import java.security.cert.X509Certificate;
import java.security.spec.PKCS8EncodedKeySpec;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Base64;
import java.util.List;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * Loads workload PEM credentials (cert-chain.pem, key.pem, root-cert.pem)
 * provisioned by dubbod and hot-reloads the SSLContext on rotation without
 * restarting the JVM.
 */
public final class CertificateManager implements Closeable {

    private static final Pattern PEM_BLOCK = Pattern.compile(
            "-----BEGIN ([A-Z0-9 ]+)-----([\\s\\S]*?)-----END \\1-----");

    private final Path certChainPath;
    private final Path privateKeyPath;
    private final Path rootCertPath;
    private final AtomicReference<X509ExtendedKeyManager> activeKeyManager = new AtomicReference<>();
    private final AtomicReference<X509ExtendedTrustManager> activeTrustManager = new AtomicReference<>();
    private final X509ExtendedKeyManager reloadableKeyManager = new ReloadableKeyManager(activeKeyManager);
    private final X509ExtendedTrustManager reloadableTrustManager = new ReloadableTrustManager(activeTrustManager);
    private final AtomicReference<byte[]> lastFingerprint = new AtomicReference<>();
    private final AtomicLong reloadCount = new AtomicLong();
    private final SSLContext sslContext;
    private final ScheduledExecutorService watcher;

    public CertificateManager(Path certChainPath, Path privateKeyPath, Path rootCertPath)
            throws IOException, GeneralSecurityException {
        this.certChainPath = certChainPath;
        this.privateKeyPath = privateKeyPath;
        this.rootCertPath = rootCertPath;
        this.sslContext = SSLContext.getInstance("TLS");
        reload();
        this.sslContext.init(
                new KeyManager[]{reloadableKeyManager},
                new TrustManager[]{reloadableTrustManager},
                new SecureRandom());
        this.watcher = Executors.newSingleThreadScheduledExecutor(r -> {
            Thread t = new Thread(r, "dubbo-sdk-agent-cert-watcher");
            t.setDaemon(true);
            return t;
        });
    }

    public void startAutoReload(long intervalSeconds) {
        if (intervalSeconds <= 0) {
            return;
        }
        watcher.scheduleWithFixedDelay(() -> {
            try {
                reloadIfChanged();
            } catch (Exception ignored) {
                // Retain last valid key/trust material on transient rotation races.
            }
        }, intervalSeconds, intervalSeconds, TimeUnit.SECONDS);
    }

    public synchronized boolean reloadIfChanged() throws IOException, GeneralSecurityException {
        byte[] certBytes = Files.readAllBytes(certChainPath);
        byte[] keyBytes = Files.readAllBytes(privateKeyPath);
        byte[] rootBytes = Files.readAllBytes(rootCertPath);
        byte[] fp = fingerprint(certBytes, keyBytes, rootBytes);
        if (Arrays.equals(lastFingerprint.get(), fp)) {
            return false;
        }
        loadMaterial(certBytes, keyBytes, rootBytes, fp);
        return true;
    }

    public synchronized void reload() throws IOException, GeneralSecurityException {
        byte[] certBytes = Files.readAllBytes(certChainPath);
        byte[] keyBytes = Files.readAllBytes(privateKeyPath);
        byte[] rootBytes = Files.readAllBytes(rootCertPath);
        loadMaterial(certBytes, keyBytes, rootBytes, fingerprint(certBytes, keyBytes, rootBytes));
    }

    private void loadMaterial(byte[] certBytes, byte[] keyBytes, byte[] rootBytes, byte[] fp)
            throws IOException, GeneralSecurityException {
        List<X509Certificate> chain = parseCertificates(certBytes);
        List<X509Certificate> roots = parseCertificates(rootBytes);
        if (chain.isEmpty()) {
            throw new CertificateException("No workload certificates found in " + certChainPath);
        }
        if (roots.isEmpty()) {
            throw new CertificateException("No CA root certificates found in " + rootCertPath);
        }
        PrivateKey privateKey = parsePrivateKey(keyBytes);

        char[] emptyPass = new char[0];
        KeyStore identityStore = KeyStore.getInstance(KeyStore.getDefaultType());
        identityStore.load(null, null);
        identityStore.setKeyEntry("workload", privateKey, emptyPass, chain.toArray(new Certificate[0]));

        KeyManagerFactory kmf = KeyManagerFactory.getInstance(KeyManagerFactory.getDefaultAlgorithm());
        kmf.init(identityStore, emptyPass);
        X509ExtendedKeyManager km = findKeyManager(kmf.getKeyManagers());

        KeyStore trustStore = KeyStore.getInstance(KeyStore.getDefaultType());
        trustStore.load(null, null);
        for (int i = 0; i < roots.size(); i++) {
            trustStore.setCertificateEntry("ca-" + i, roots.get(i));
        }
        TrustManagerFactory tmf = TrustManagerFactory.getInstance(TrustManagerFactory.getDefaultAlgorithm());
        tmf.init(trustStore);
        X509ExtendedTrustManager tm = findTrustManager(tmf.getTrustManagers());

        activeKeyManager.set(km);
        activeTrustManager.set(tm);
        lastFingerprint.set(fp);
        reloadCount.incrementAndGet();
    }

    public SSLContext getSslContext() {
        return sslContext;
    }

    public X509ExtendedKeyManager getKeyManager() {
        return reloadableKeyManager;
    }

    public X509ExtendedTrustManager getTrustManager() {
        return reloadableTrustManager;
    }

    public Path getCertChainPath() {
        return certChainPath;
    }

    public Path getPrivateKeyPath() {
        return privateKeyPath;
    }

    public Path getRootCertPath() {
        return rootCertPath;
    }

    public long getReloadCount() {
        return reloadCount.get();
    }

    @Override
    public void close() {
        watcher.shutdownNow();
    }

    private static byte[] fingerprint(byte[] a, byte[] b, byte[] c) throws GeneralSecurityException {
        MessageDigest md = MessageDigest.getInstance("SHA-256");
        md.update(a);
        md.update((byte) 0);
        md.update(b);
        md.update((byte) 0);
        md.update(c);
        return md.digest();
    }

    private static List<X509Certificate> parseCertificates(byte[] pemBytes) throws GeneralSecurityException {
        String pem = new String(pemBytes, StandardCharsets.UTF_8);
        CertificateFactory cf = CertificateFactory.getInstance("X.509");
        List<X509Certificate> certs = new ArrayList<>();
        Matcher m = PEM_BLOCK.matcher(pem);
        while (m.find()) {
            if ("CERTIFICATE".equals(m.group(1))) {
                byte[] der = Base64.getMimeDecoder().decode(m.group(2));
                certs.add((X509Certificate) cf.generateCertificate(new ByteArrayInputStream(der)));
            }
        }
        return certs;
    }

    private static PrivateKey parsePrivateKey(byte[] pemBytes) throws GeneralSecurityException {
        String pem = new String(pemBytes, StandardCharsets.UTF_8);
        Matcher m = PEM_BLOCK.matcher(pem);
        while (m.find()) {
            String type = m.group(1);
            if ("PRIVATE KEY".equals(type)) {
                byte[] der = Base64.getMimeDecoder().decode(m.group(2));
                PKCS8EncodedKeySpec spec = new PKCS8EncodedKeySpec(der);
                for (String alg : new String[]{"EC", "RSA", "Ed25519"}) {
                    try {
                        return KeyFactory.getInstance(alg).generatePrivate(spec);
                    } catch (GeneralSecurityException ignored) {
                        // Try next algorithm.
                    }
                }
            }
        }
        throw new GeneralSecurityException("Unsupported or missing PKCS#8 PRIVATE KEY PEM block");
    }

    private static X509ExtendedKeyManager findKeyManager(KeyManager[] managers) throws GeneralSecurityException {
        for (KeyManager km : managers) {
            if (km instanceof X509ExtendedKeyManager x509) {
                return x509;
            }
        }
        throw new GeneralSecurityException("No X509ExtendedKeyManager available");
    }

    private static X509ExtendedTrustManager findTrustManager(TrustManager[] managers) throws GeneralSecurityException {
        for (TrustManager tm : managers) {
            if (tm instanceof X509ExtendedTrustManager x509) {
                return x509;
            }
        }
        throw new GeneralSecurityException("No X509ExtendedTrustManager available");
    }

    private static final class ReloadableKeyManager extends X509ExtendedKeyManager {
        private final AtomicReference<X509ExtendedKeyManager> delegate;

        ReloadableKeyManager(AtomicReference<X509ExtendedKeyManager> delegate) {
            this.delegate = delegate;
        }

        @Override public String[] getClientAliases(String k, Principal[] i) { return delegate.get().getClientAliases(k, i); }
        @Override public String chooseClientAlias(String[] k, Principal[] i, Socket s) { return delegate.get().chooseClientAlias(k, i, s); }
        @Override public String[] getServerAliases(String k, Principal[] i) { return delegate.get().getServerAliases(k, i); }
        @Override public String chooseServerAlias(String k, Principal[] i, Socket s) { return delegate.get().chooseServerAlias(k, i, s); }
        @Override public X509Certificate[] getCertificateChain(String a) { return delegate.get().getCertificateChain(a); }
        @Override public PrivateKey getPrivateKey(String a) { return delegate.get().getPrivateKey(a); }
        @Override public String chooseEngineClientAlias(String[] k, Principal[] i, SSLEngine e) { return delegate.get().chooseEngineClientAlias(k, i, e); }
        @Override public String chooseEngineServerAlias(String k, Principal[] i, SSLEngine e) { return delegate.get().chooseEngineServerAlias(k, i, e); }
    }

    private static final class ReloadableTrustManager extends X509ExtendedTrustManager {
        private final AtomicReference<X509ExtendedTrustManager> delegate;

        ReloadableTrustManager(AtomicReference<X509ExtendedTrustManager> delegate) {
            this.delegate = delegate;
        }

        @Override public void checkClientTrusted(X509Certificate[] c, String a, Socket s) throws CertificateException { delegate.get().checkClientTrusted(c, a, s); }
        @Override public void checkServerTrusted(X509Certificate[] c, String a, Socket s) throws CertificateException { delegate.get().checkServerTrusted(c, a, s); }
        @Override public void checkClientTrusted(X509Certificate[] c, String a, SSLEngine e) throws CertificateException { delegate.get().checkClientTrusted(c, a, e); }
        @Override public void checkServerTrusted(X509Certificate[] c, String a, SSLEngine e) throws CertificateException { delegate.get().checkServerTrusted(c, a, e); }
        @Override public void checkClientTrusted(X509Certificate[] c, String a) throws CertificateException { delegate.get().checkClientTrusted(c, a); }
        @Override public void checkServerTrusted(X509Certificate[] c, String a) throws CertificateException { delegate.get().checkServerTrusted(c, a); }
        @Override public X509Certificate[] getAcceptedIssuers() { return delegate.get().getAcceptedIssuers(); }
    }
}
