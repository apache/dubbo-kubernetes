// Licensed to the Apache Software Foundation (ASF) under one or more
// contributor license agreements.  See the NOTICE file distributed with
// this work for additional information regarding copyright ownership.
// The ASF licenses this file to You under the Apache License, Version 2.0
// (the "License"); you may not use this file except in compliance with
// the License.  You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

use std::fs;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::RwLock;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PemMaterials {
    pub cert_chain_pem: Vec<u8>,
    pub private_key_pem: Vec<u8>,
    pub root_cert_pem: Vec<u8>,
}

pub struct CertificateManager {
    cert_chain_path: PathBuf,
    private_key_path: PathBuf,
    root_cert_path: PathBuf,
    state: RwLock<(PemMaterials, u64)>,
    reload_count: AtomicU64,
}

impl CertificateManager {
    pub fn new(
        cert_chain_path: impl Into<PathBuf>,
        private_key_path: impl Into<PathBuf>,
        root_cert_path: impl Into<PathBuf>,
    ) -> Result<Self, String> {
        let cert_chain_path = cert_chain_path.into();
        let private_key_path = private_key_path.into();
        let root_cert_path = root_cert_path.into();
        let (materials, fp) = read_and_validate(&cert_chain_path, &private_key_path, &root_cert_path)?;
        Ok(Self {
            cert_chain_path,
            private_key_path,
            root_cert_path,
            state: RwLock::new((materials, fp)),
            reload_count: AtomicU64::new(1),
        })
    }

    pub fn reload_if_changed(&self) -> Result<bool, String> {
        let (materials, fp) =
            read_and_validate(&self.cert_chain_path, &self.private_key_path, &self.root_cert_path)?;
        {
            let guard = self.state.read().map_err(|_| "lock poisoned".to_string())?;
            if guard.1 == fp {
                return Ok(false);
            }
        }
        {
            let mut guard = self.state.write().map_err(|_| "lock poisoned".to_string())?;
            *guard = (materials, fp);
        }
        self.reload_count.fetch_add(1, Ordering::SeqCst);
        Ok(true)
    }

    pub fn materials(&self) -> Result<PemMaterials, String> {
        let guard = self.state.read().map_err(|_| "lock poisoned".to_string())?;
        Ok(guard.0.clone())
    }

    pub fn reload_count(&self) -> u64 {
        self.reload_count.load(Ordering::SeqCst)
    }
}

fn read_and_validate(
    cert_path: &PathBuf,
    key_path: &PathBuf,
    root_path: &PathBuf,
) -> Result<(PemMaterials, u64), String> {
    let cert = fs::read(cert_path).map_err(|e| format!("read cert {:?}: {e}", cert_path))?;
    let key = fs::read(key_path).map_err(|e| format!("read key {:?}: {e}", key_path))?;
    let root = fs::read(root_path).map_err(|e| format!("read root {:?}: {e}", root_path))?;

    validate_pem(&cert, "BEGIN CERTIFICATE")?;
    validate_pem(&key, "PRIVATE KEY")?;
    validate_pem(&root, "BEGIN CERTIFICATE")?;

    let fp = fnv1a_hash(&[&cert, &key, &root]);
    Ok((
        PemMaterials {
            cert_chain_pem: cert,
            private_key_pem: key,
            root_cert_pem: root,
        },
        fp,
    ))
}

fn validate_pem(data: &[u8], marker: &str) -> Result<(), String> {
    let text = std::str::from_utf8(data).map_err(|e| format!("invalid UTF-8 PEM: {e}"))?;
    if !text.contains(marker) {
        return Err(format!("missing PEM marker {marker}"));
    }
    Ok(())
}

fn fnv1a_hash(chunks: &[&[u8]]) -> u64 {
    let mut hash: u64 = 0xcbf29ce484222325;
    for chunk in chunks {
        for &b in *chunk {
            hash ^= b as u64;
            hash = hash.wrapping_mul(0x100000001b3);
        }
        hash ^= 0;
        hash = hash.wrapping_mul(0x100000001b3);
    }
    hash
}
