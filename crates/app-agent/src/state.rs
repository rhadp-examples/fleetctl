//! The app agent's state directory: the device's key and the certificate
//! request for it, and once the device is enrolled its certificate, the CA
//! certificates the fleet service trusts and the broker's address, with the
//! SHA-256 of the enrollment token they were made with, or of the one the
//! fleet service refused, and the desired state the device last took in.
//! While the device replaces its certificate, the new key, certificate and
//! CA certificates stand beside the ones it has, under names of their own,
//! until it is connected with them: see [`crate::renewal`]. Every file is
//! readable by its owner alone.

use std::fs::{DirBuilder, OpenOptions};
use std::io::Write;
use std::os::unix::fs::{DirBuilderExt, OpenOptionsExt};
use std::path::{Path, PathBuf};

use crate::desired::DESIRED;
use base64::Engine;
use rcgen::{
    CertificateParams, DistinguishedName, DnType, KeyPair, SigningKey, PKCS_ECDSA_P256_SHA256,
};

/// The device's ECDSA P-256 key as PEM, PKCS#8.
pub const KEY: &str = "device.key";

/// The device's certificate as PEM.
pub const CERTIFICATE: &str = "device.crt";

/// The CA certificates the fleet service trusts, as PEM.
pub const CA: &str = "ca.crt";

/// The broker's address as the fleet service gave it, on one line.
pub const BROKER: &str = "broker";

/// The SHA-256 of the enrollment token last sent in a request the fleet
/// service took, as 64 hexadecimal characters on one line.
pub const TOKEN_HASH: &str = "token.sha256";

/// The certificate request for the device's key as PEM, as it is sent to
/// the fleet service: written with the key, before anything is sent.
pub const REQUEST: &str = "device.csr";

/// The SHA-256 of the enrollment token the certificate request is sent
/// with, written after the key and the request: with it the two are whole.
pub const REQUEST_TOKEN_HASH: &str = "request.sha256";

/// The SHA-256 of the enrollment token the fleet service refused.
pub const REFUSED_TOKEN_HASH: &str = "refused.sha256";

/// A certificate the fleet service issued for [`NEXT_KEY`], which the device
/// is not connected with yet: written after the key and the CA certificates,
/// so with it the three are whole.
pub const NEXT_CERTIFICATE: &str = "device.crt.next";

/// The key of [`NEXT_CERTIFICATE`].
pub const NEXT_KEY: &str = "device.key.next";

/// The CA certificates the fleet service answered with [`NEXT_CERTIFICATE`].
pub const NEXT_CA: &str = "ca.crt.next";

/// Every file of the state directory, in the order they are discarded:
/// what says that others are whole goes first.
const FILES: [&str; 12] = [
    REQUEST_TOKEN_HASH,
    TOKEN_HASH,
    REFUSED_TOKEN_HASH,
    NEXT_CERTIFICATE,
    NEXT_KEY,
    NEXT_CA,
    CERTIFICATE,
    CA,
    BROKER,
    REQUEST,
    KEY,
    DESIRED,
];

/// The state directory.
pub struct State {
    dir: PathBuf,
}

impl State {
    /// The state kept in `dir`, which is made when the first file is
    /// written.
    pub fn new(dir: &Path) -> State {
        State { dir: dir.into() }
    }

    /// The content of a file, without the white space around it; `None`
    /// when the file is missing, unreadable or empty.
    pub fn read(&self, name: &str) -> Option<String> {
        std::fs::read_to_string(self.dir.join(name))
            .ok()
            .map(|text| text.trim().to_string())
            .filter(|text| !text.is_empty())
    }

    /// Whether the directory holds the file.
    pub fn holds(&self, name: &str) -> bool {
        self.dir.join(name).exists()
    }

    /// Writes a file with the mode 0600, one line feed after `content`. The
    /// file appears under its name only when it is whole.
    ///
    /// # Errors
    ///
    /// The file's path and why it could not be written.
    pub fn write(&self, name: &str, content: &str) -> Result<(), String> {
        let content = format!("{}\n", content.trim_end());
        write_whole(&self.dir.join(name), content.as_bytes(), 0o600, 0o700)
    }

    /// Removes a file, if it is there.
    pub fn remove(&self, name: &str) {
        let _ = std::fs::remove_file(self.dir.join(name));
    }

    /// Gives the file `from` the name `to`, in place of the file that has it,
    /// in one step: under `to` there is the old content or the new.
    ///
    /// # Errors
    ///
    /// The file's path and why it could not be renamed.
    pub fn rename(&self, from: &str, to: &str) -> Result<(), String> {
        let from = self.dir.join(from);
        std::fs::rename(&from, self.dir.join(to))
            .map_err(|err| format!("{}: {err}", from.display()))
    }

    /// Where the file `name` is.
    pub fn path(&self, name: &str) -> PathBuf {
        self.dir.join(name)
    }

    /// Removes every file: the key, what an enrollment with it left or a
    /// refusal of its token, and the desired state of the device it was.
    pub fn discard(&self) {
        for name in FILES {
            self.remove(name);
        }
    }
}

/// Writes a file with the mode `mode` that appears at `path` only when it is
/// whole, and replaces the one there in one step: a reader has the old
/// content or the new. The directories above it that are missing are made
/// with the mode `dir_mode`.
///
/// # Errors
///
/// The file's path and why it could not be written.
pub fn write_whole(path: &Path, content: &[u8], mode: u32, dir_mode: u32) -> Result<(), String> {
    let failed = |err: std::io::Error| format!("{}: {err}", path.display());
    let (Some(dir), Some(name)) = (path.parent(), path.file_name()) else {
        return Err(format!("{}: not the path of a file", path.display()));
    };
    DirBuilder::new()
        .recursive(true)
        .mode(dir_mode)
        .create(dir)
        .map_err(failed)?;
    let unfinished = dir.join(format!(".{}.new", name.to_string_lossy()));
    // One that an earlier, interrupted write left.
    let _ = std::fs::remove_file(&unfinished);
    let mut file = OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(mode)
        .open(&unfinished)
        .map_err(failed)?;
    let written = file
        .write_all(content)
        .and_then(|()| file.sync_all())
        .and_then(|()| std::fs::rename(&unfinished, path));
    if written.is_err() {
        // What was written of it stays nowhere.
        let _ = std::fs::remove_file(&unfinished);
    }
    written.map_err(failed)
}

/// The device's key pair.
pub struct Key(KeyPair);

impl Key {
    /// A new ECDSA P-256 key pair.
    ///
    /// # Errors
    ///
    /// Why no key could be made.
    pub fn generate() -> Result<Key, String> {
        // The library's own default is P-384, which the fleet service does
        // not take.
        KeyPair::generate_for(&PKCS_ECDSA_P256_SHA256)
            .map(Key)
            .map_err(|e| e.to_string())
    }

    /// The key pair of a PEM private key, as [`Key::pem`] writes it.
    ///
    /// # Errors
    ///
    /// Why the text is no key this agent made.
    pub fn from_pem(pem: &str) -> Result<Key, String> {
        KeyPair::from_pem_and_sign_algo(pem, &PKCS_ECDSA_P256_SHA256)
            .map(Key)
            .map_err(|e| e.to_string())
    }

    /// The private key as PEM, PKCS#8.
    pub fn pem(&self) -> String {
        self.0.serialize_pem()
    }

    /// A PKCS#10 certificate request for this key as PEM, with `did` as its
    /// common name and nothing else.
    ///
    /// # Errors
    ///
    /// Why the request could not be made.
    pub fn certificate_request(&self, did: &str) -> Result<String, String> {
        let mut params = CertificateParams::default();
        params.distinguished_name = DistinguishedName::new();
        params.distinguished_name.push(DnType::CommonName, did);
        params
            .serialize_request(&self.0)
            .and_then(|request| request.pem())
            .map_err(|e| e.to_string())
    }

    /// The public key as a certificate for it holds it: the uncompressed
    /// point, a byte and two coordinates of 32.
    pub fn public_key(&self) -> &[u8] {
        self.0.public_key_raw()
    }

    /// The base64 of the ASN.1 ECDSA signature over the SHA-256 of
    /// `message`.
    ///
    /// # Errors
    ///
    /// Why the message could not be signed.
    pub fn sign(&self, message: &str) -> Result<String, String> {
        self.0
            .sign(message.as_bytes())
            .map(|signature| base64::engine::general_purpose::STANDARD.encode(signature))
            .map_err(|e| e.to_string())
    }
}

/// The SHA-256 of `text` as 64 lowercase hexadecimal characters.
pub fn sha256_hex(text: &str) -> String {
    use std::fmt::Write;
    ring::digest::digest(&ring::digest::SHA256, text.as_bytes())
        .as_ref()
        .iter()
        .fold(String::with_capacity(64), |mut hex, byte| {
            let _ = write!(hex, "{byte:02x}");
            hex
        })
}

#[cfg(test)]
mod tests {
    use std::os::unix::fs::PermissionsExt;

    use super::*;

    #[test]
    fn a_file_that_cannot_be_put_in_its_place_leaves_nothing_of_its_content_behind() {
        let dir = tempfile::tempdir().expect("a directory");
        // A directory that is not empty is where the file should go.
        let path = dir.path().join("auth.json");
        std::fs::create_dir(&path).expect("a directory");
        std::fs::write(path.join("in-the-way"), "").expect("a file");

        assert!(write_whole(&path, b"secret", 0o600, 0o700).is_err());

        let left: Vec<_> = std::fs::read_dir(dir.path())
            .expect("the directory")
            .map(|entry| entry.expect("an entry").file_name())
            .collect();
        assert_eq!(left, ["auth.json"]);
    }

    #[test]
    fn writes_each_file_whole_for_its_owner_alone_and_reads_it_back() {
        let parent = tempfile::tempdir().expect("a directory");
        let dir = parent.path().join("state");
        let state = State::new(&dir);
        assert_eq!(state.read(BROKER), None);
        assert!(!state.holds(BROKER));

        state.write(BROKER, "tls://10.0.2.2:8883").expect("written");
        state
            .write(BROKER, "tls://broker:8883\n")
            .expect("replaced");
        assert_eq!(
            std::fs::read_to_string(dir.join(BROKER)).expect("the file"),
            "tls://broker:8883\n"
        );
        assert_eq!(state.read(BROKER).as_deref(), Some("tls://broker:8883"));
        let mode = |path: &Path| {
            std::fs::metadata(path)
                .expect("metadata")
                .permissions()
                .mode()
                & 0o777
        };
        assert_eq!(mode(&dir.join(BROKER)), 0o600);
        assert_eq!(mode(&dir), 0o700);
        let names: Vec<_> = std::fs::read_dir(&dir)
            .expect("the directory")
            .map(|e| e.expect("an entry").file_name())
            .collect();
        assert_eq!(names, [BROKER], "an unfinished file was left");

        state.write(KEY, "k").expect("written");
        for name in [NEXT_KEY, NEXT_CERTIFICATE, NEXT_CA] {
            state.write(name, "n").expect("written");
        }
        state.rename(NEXT_KEY, KEY).expect("renamed");
        assert_eq!(state.read(KEY).as_deref(), Some("n"));
        assert!(!state.holds(NEXT_KEY));
        assert!(state.rename(NEXT_KEY, KEY).is_err(), "renamed no file");
        state.discard();
        let left: Vec<_> = std::fs::read_dir(&dir)
            .expect("the directory")
            .map(|e| e.expect("an entry").file_name())
            .collect();
        assert!(left.is_empty(), "discard left {left:?}");
    }

    #[test]
    fn a_stored_key_is_the_key_that_was_made() {
        let key = Key::generate().expect("a key");
        let pem = key.pem();
        assert!(pem.starts_with("-----BEGIN PRIVATE KEY-----"), "{pem}");
        let again = Key::from_pem(&pem).expect("the key again");
        assert_eq!(again.0.public_key_raw(), key.0.public_key_raw());
        assert!(Key::from_pem("no key").is_err());
        // An uncompressed point of P-256: a byte and two coordinates of 32.
        assert_eq!(key.0.public_key_raw().len(), 65);
        let other = KeyPair::generate_for(&rcgen::PKCS_ECDSA_P384_SHA384).expect("a P-384 key");
        assert!(Key::from_pem(&other.serialize_pem()).is_err());

        let request = key
            .certificate_request("0123456789abcdef0123456789abcdef")
            .expect("a request");
        assert!(
            request.starts_with("-----BEGIN CERTIFICATE REQUEST-----"),
            "{request}"
        );
    }

    #[test]
    fn hashes_a_token_as_sha_256_in_hexadecimal() {
        assert_eq!(
            sha256_hex("abc"),
            "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
        );
    }
}
