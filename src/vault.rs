//! One random master key, stored only wrapped: by a passphrase, a recovery code and optionally the desktop keyring.
use crate::config::write_private;
use anyhow::{Context, Result, anyhow, bail};
use argon2::{Algorithm, Argon2, Params, Version};
use base64::{Engine as _, prelude::BASE64_STANDARD as B64};
use chacha20poly1305::{KeyInit, XChaCha20Poly1305, aead::Aead, aead::Payload};
use hkdf::Hkdf;
use hmac::{Hmac, Mac};
use rand::Rng;
use serde::{Deserialize, Serialize};
use sha2::Sha256;
use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::time::Instant;
use zeroize::{Zeroize, Zeroizing};

/// 32 secret bytes in a dedicated memory page, locked out of swap and wiped on drop.
/// Page isolation ensures dropping a temporary key never unlocks live keys on Linux.
pub struct Key {
    ptr: *mut u8,
    len: usize,
    locked: bool,
}

unsafe impl Send for Key {}
unsafe impl Sync for Key {}

impl Key {
    fn new(mut bytes: [u8; 32]) -> Self {
        let page = unsafe { libc::sysconf(libc::_SC_PAGESIZE) };
        let len = if page > 0 { page as usize } else { 4096 }.max(32);
        let raw = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                len,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_PRIVATE | libc::MAP_ANONYMOUS,
                -1,
                0,
            )
        };
        assert_ne!(raw, libc::MAP_FAILED, "mmap failed for key page");
        let ptr = raw.cast::<u8>();
        let locked = unsafe { libc::mlock(ptr.cast(), len) } == 0;
        unsafe {
            libc::madvise(ptr.cast(), len, libc::MADV_DONTDUMP);
            std::ptr::copy_nonoverlapping(bytes.as_ptr(), ptr, 32);
        }
        bytes.zeroize();
        Self { ptr, len, locked }
    }
    pub fn random() -> Self {
        let mut bytes = [0u8; 32];
        rand::rng().fill_bytes(&mut bytes);
        Self::new(bytes)
    }
    pub fn from_bytes(bytes: [u8; 32]) -> Self {
        Self::new(bytes)
    }
    pub fn bytes(&self) -> &[u8; 32] {
        unsafe { &*self.ptr.cast::<[u8; 32]>() }
    }
    pub fn derive(&self, label: &str) -> Key {
        let mut out = [0u8; 32];
        Hkdf::<Sha256>::new(None, self.bytes())
            .expand(label.as_bytes(), &mut out)
            .expect("32 bytes is a valid HKDF length");
        Key::new(out)
    }
}

impl Drop for Key {
    fn drop(&mut self) {
        unsafe {
            let slice = std::slice::from_raw_parts_mut(self.ptr, 32);
            slice.zeroize();
            if self.locked {
                libc::munlock(self.ptr.cast(), self.len);
            }
            libc::munmap(self.ptr.cast(), self.len);
        }
    }
}

#[derive(Clone, Copy)]
pub struct Cost {
    pub m_kib: u32,
    pub passes: u32,
}

impl Cost {
    /// 256 MiB and at least 3 passes, raised until one unlock takes about a second here.
    pub fn tuned() -> Result<Self> {
        let floor = Cost {
            m_kib: 256 * 1024,
            passes: 3,
        };
        let start = Instant::now();
        kdf(b"tune", &[0; 16], floor)?;
        let passes = (3.0 / start.elapsed().as_secs_f64().max(0.01)) as u32;
        Ok(Cost {
            passes: passes.clamp(3, 16),
            ..floor
        })
    }
}

fn kdf(secret: &[u8], salt: &[u8], cost: Cost) -> Result<Key> {
    let params =
        Params::new(cost.m_kib, cost.passes, 4, Some(32)).map_err(|e| anyhow!("argon2: {e}"))?;
    let mut out = [0u8; 32];
    Argon2::new(Algorithm::Argon2id, Version::V0x13, params)
        .hash_password_into(secret, salt, &mut out)
        .map_err(|e| anyhow!("argon2: {e}"))?;
    Ok(Key::new(out))
}

#[derive(Serialize, Deserialize, Clone)]
struct Wrap {
    kind: String,
    nonce: String,
    key: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    salt: String,
    #[serde(default)]
    m_kib: u32,
    #[serde(default)]
    passes: u32,
}

#[derive(Serialize, Deserialize)]
struct File {
    version: u32,
    wrap: Vec<Wrap>,
}

fn seal(kek: &Key, master: &Key, kind: &str) -> Result<(String, String)> {
    let mut nonce = [0u8; 24];
    rand::rng().fill_bytes(&mut nonce);
    let ct = XChaCha20Poly1305::new(kek.bytes().into())
        .encrypt(
            &nonce.into(),
            Payload {
                msg: master.bytes(),
                aad: kind.as_bytes(),
            },
        )
        .map_err(|_| anyhow!("could not wrap the master key"))?;
    Ok((B64.encode(nonce), B64.encode(ct)))
}

fn open(kek: &Key, wrap: &Wrap) -> Result<Key> {
    let nonce: [u8; 24] = B64
        .decode(&wrap.nonce)?
        .try_into()
        .map_err(|_| anyhow!("damaged vault nonce"))?;
    let plain = Zeroizing::new(
        XChaCha20Poly1305::new(kek.bytes().into())
            .decrypt(
                &nonce.into(),
                Payload {
                    msg: &B64.decode(&wrap.key)?,
                    aad: wrap.kind.as_bytes(),
                },
            )
            .map_err(|_| anyhow!("wrong passphrase"))?,
    );
    Ok(Key::new(
        plain.as_slice().try_into().context("damaged vault key")?,
    ))
}

fn secret_wrap(kind: &str, secret: &[u8], master: &Key, cost: Cost) -> Result<Wrap> {
    let mut salt = [0u8; 16];
    rand::rng().fill_bytes(&mut salt);
    let (nonce, key) = seal(&kdf(secret, &salt, cost)?, master, kind)?;
    Ok(Wrap {
        kind: kind.into(),
        nonce,
        key,
        salt: B64.encode(salt),
        m_kib: cost.m_kib,
        passes: cost.passes,
    })
}

pub struct Vault {
    path: PathBuf,
}

impl Vault {
    pub fn new(data: &Path) -> Self {
        Self {
            path: data.join("vault.toml"),
        }
    }
    pub fn exists(&self) -> bool {
        self.path.exists()
    }
    fn load(&self) -> Result<File> {
        let file: File =
            toml::from_str(&std::fs::read_to_string(&self.path).context("no vault yet")?)?;
        if file.version != 1 {
            bail!("vault version {} is newer than this Lostra", file.version);
        }
        Ok(file)
    }
    fn save(&self, wrap: Vec<Wrap>) -> Result<()> {
        write_private(
            &self.path,
            toml::to_string(&File { version: 1, wrap })?.as_bytes(),
        )
    }

    /// Returns the master key and the recovery code, which is shown once and never stored.
    pub fn create(&self, passphrase: &str, cost: Cost) -> Result<(Key, String)> {
        if self.exists() {
            bail!("a vault already exists at {}", self.path.display());
        }
        if passphrase.chars().count() < 8 {
            bail!("use a passphrase of at least 8 characters");
        }
        let master = Key::random();
        let mut raw = [0u8; 16];
        rand::rng().fill_bytes(&mut raw);
        let hex: String = raw.iter().map(|b| format!("{b:02x}")).collect();
        let code = hex
            .as_bytes()
            .chunks(4)
            .map(|c| std::str::from_utf8(c).unwrap())
            .collect::<Vec<_>>()
            .join("-");
        self.save(vec![
            secret_wrap("passphrase", passphrase.as_bytes(), &master, cost)?,
            secret_wrap("recovery", hex.as_bytes(), &master, cost)?,
        ])?;
        Ok((master, code))
    }

    /// Accepts the passphrase or the recovery code.
    pub fn unlock(&self, secret: &str) -> Result<Key> {
        let code: String = secret
            .chars()
            .filter(char::is_ascii_hexdigit)
            .collect::<String>()
            .to_lowercase();
        for wrap in self.load()?.wrap {
            let secret = match wrap.kind.as_str() {
                "passphrase" => secret.as_bytes(),
                "recovery" if code.len() == 32 => code.as_bytes(),
                _ => continue,
            };
            let Ok(salt) = B64.decode(&wrap.salt) else {
                continue;
            };
            let Ok(kek) = kdf(
                secret,
                &salt,
                Cost {
                    m_kib: wrap.m_kib,
                    passes: wrap.passes,
                },
            ) else {
                continue;
            };
            if let Ok(key) = open(&kek, &wrap) {
                return Ok(key);
            }
        }
        bail!("wrong passphrase")
    }

    pub fn change_passphrase(&self, master: &Key, passphrase: &str, cost: Cost) -> Result<()> {
        if passphrase.chars().count() < 8 {
            bail!("use a passphrase of at least 8 characters");
        }
        let mut wraps = self.load()?.wrap;
        wraps.retain(|w| w.kind != "passphrase");
        wraps.insert(
            0,
            secret_wrap("passphrase", passphrase.as_bytes(), master, cost)?,
        );
        self.save(wraps)
    }

    pub fn add_keyring(&self, master: &Key) -> Result<()> {
        let kek = Key::random();
        let mut child = Command::new("secret-tool")
            .args([
                "store",
                "--label=Lostra vault",
                "service",
                "lostra",
                "vault",
            ])
            .arg(&self.path)
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .context("secret-tool is missing (install libsecret)")?;
        child
            .stdin
            .take()
            .context("no stdin")?
            .write_all(Zeroizing::new(B64.encode(kek.bytes())).as_bytes())?;
        if !child.wait()?.success() {
            bail!("the desktop keyring refused the key");
        }
        let (nonce, key) = seal(&kek, master, "keyring")?;
        let mut wraps = self.load()?.wrap;
        wraps.retain(|w| w.kind != "keyring");
        wraps.push(Wrap {
            kind: "keyring".into(),
            nonce,
            key,
            salt: String::new(),
            m_kib: 0,
            passes: 0,
        });
        self.save(wraps)
    }

    pub fn unlock_keyring(&self) -> Result<Key> {
        let wrap = self
            .load()?
            .wrap
            .into_iter()
            .find(|w| w.kind == "keyring")
            .context("no keyring wrapper")?;
        let out = Command::new("secret-tool")
            .args(["lookup", "service", "lostra", "vault"])
            .arg(&self.path)
            .stderr(Stdio::null())
            .output()?;
        if !out.status.success() {
            bail!("desktop keyring lookup failed");
        }
        let text = Zeroizing::new(String::from_utf8(out.stdout)?);
        let raw = Zeroizing::new(B64.decode(text.trim())?);
        open(
            &Key::new(raw.as_slice().try_into().context("damaged keyring entry")?),
            &wrap,
        )
    }
}

const CHUNK: usize = 64 * 1024;
const MAGIC: &[u8; 4] = b"LSB1";

pub fn keyed_id(key: &Key, parts: &[&[u8]]) -> String {
    let mut mac = <Hmac<Sha256> as hmac::KeyInit>::new_from_slice(key.bytes())
        .expect("HMAC takes any key length");
    for part in parts {
        mac.update(&(part.len() as u64).to_le_bytes());
        mac.update(part);
    }
    mac.finalize()
        .into_bytes()
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect()
}

// Nonce = 19 random bytes, a chunk counter and a last-chunk flag, so chunks cannot be reordered or cut off.
fn chunk_nonce(prefix: &[u8], index: u32, last: bool) -> [u8; 24] {
    let mut nonce = [0u8; 24];
    nonce[..19].copy_from_slice(prefix);
    nonce[19..23].copy_from_slice(&index.to_be_bytes());
    nonce[23] = last as u8;
    nonce
}

pub fn encrypt_blob(key: &Key, id: &str, data: &[u8]) -> Result<Vec<u8>> {
    let cipher = XChaCha20Poly1305::new(key.bytes().into());
    let mut prefix = [0u8; 19];
    rand::rng().fill_bytes(&mut prefix);
    let mut out = [MAGIC.as_slice(), &prefix].concat();
    let count = data.len().div_ceil(CHUNK).max(1);
    for i in 0..count {
        let msg = &data[i * CHUNK..data.len().min((i + 1) * CHUNK)];
        let nonce = chunk_nonce(&prefix, i as u32, i + 1 == count);
        out.extend(
            cipher
                .encrypt(
                    &nonce.into(),
                    Payload {
                        msg,
                        aad: id.as_bytes(),
                    },
                )
                .map_err(|_| anyhow!("encryption failed"))?,
        );
    }
    Ok(out)
}

pub fn decrypt_blob(key: &Key, id: &str, data: &[u8]) -> Result<Vec<u8>> {
    let cipher = XChaCha20Poly1305::new(key.bytes().into());
    let body = data
        .strip_prefix(MAGIC)
        .filter(|b| b.len() >= 19 + 16)
        .context("not a Lostra blob")?;
    let (prefix, body) = body.split_at(19);
    let mut out = Vec::with_capacity(body.len());
    let count = body.len().div_ceil(CHUNK + 16);
    for (i, msg) in body.chunks(CHUNK + 16).enumerate() {
        let nonce = chunk_nonce(prefix, i as u32, i + 1 == count);
        out.extend(
            cipher
                .decrypt(
                    &nonce.into(),
                    Payload {
                        msg,
                        aad: id.as_bytes(),
                    },
                )
                .map_err(|_| anyhow!("blob {id} is damaged"))?,
        );
    }
    Ok(out)
}

#[cfg(test)]
pub const FAST: Cost = Cost {
    m_kib: 64,
    passes: 1,
};

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn vault_opens_with_passphrase_and_recovery_only() {
        let dir = tempfile::tempdir().unwrap();
        let v = Vault::new(dir.path());
        assert!(v.create("short", FAST).is_err());
        let (mk, code) = v.create("correct horse", FAST).unwrap();
        assert_eq!(v.unlock("correct horse").unwrap().bytes(), mk.bytes());
        assert_eq!(v.unlock(&code.to_uppercase()).unwrap().bytes(), mk.bytes());
        assert!(v.unlock("wrong horse").is_err());
        assert!(
            v.create("another one", FAST).is_err(),
            "must never overwrite a vault"
        );
        v.change_passphrase(&mk, "new passphrase", FAST).unwrap();
        assert!(v.unlock("correct horse").is_err());
        assert_eq!(v.unlock("new passphrase").unwrap().bytes(), mk.bytes());
        assert_eq!(v.unlock(&code).unwrap().bytes(), mk.bytes());
    }

    #[test]
    fn blobs_round_trip_and_reject_tampering() {
        let key = Key::random();
        for len in [0, 1, CHUNK - 1, CHUNK, CHUNK + 1, 3 * CHUNK] {
            let data: Vec<u8> = (0..len).map(|i| i as u8).collect();
            let sealed = encrypt_blob(&key, "a", &data).unwrap();
            assert_eq!(decrypt_blob(&key, "a", &sealed).unwrap(), data);
            assert!(decrypt_blob(&key, "b", &sealed).is_err());
            let mut bad = sealed.clone();
            *bad.last_mut().unwrap() ^= 1;
            assert!(decrypt_blob(&key, "a", &bad).is_err());
        }
        let sealed = encrypt_blob(&key, "a", &vec![7; 3 * CHUNK]).unwrap();
        assert!(
            decrypt_blob(&key, "a", &sealed[..23 + 2 * (CHUNK + 16)]).is_err(),
            "truncation at a chunk edge"
        );
    }

    #[test]
    fn key_pages_isolated_and_recovery_survives_bad_wrap() {
        let live = Key::from_bytes([0x42; 32]);
        let temp = live.derive("ephemeral");
        assert_ne!(live.ptr, temp.ptr, "keys must occupy separate pages");
        drop(temp);
        assert_eq!(live.bytes(), &[0x42; 32]);

        let dir = tempfile::tempdir().unwrap();
        let v = Vault::new(dir.path());
        let (mk, code) = v.create("correct horse", FAST).unwrap();
        let mut f = v.load().unwrap();
        f.wrap[0].salt = "%%%not-base64%%%".into();
        v.save(f.wrap).unwrap();
        assert_eq!(v.unlock(&code).unwrap().bytes(), mk.bytes());
    }
}
