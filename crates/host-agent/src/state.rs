//! What the host agent keeps across a reboot: the file [`FILE`] in its state
//! directory.
//!
//! ```json
//! {"pending": {"digest": "sha256:…", "booted_digest": "sha256:…",
//!              "boot_id": "6c0b…"},
//!  "rolled_back": {"digest": "sha256:…", "reason": "health-check-failed",
//!                  "failed_checks": ["qm-not-running"]},
//!  "staged": {"digest": "sha256:…", "booted_digest": "sha256:…",
//!             "boot_id": "6c0b…"}}
//! ```
//!
//! `pending` is the image the host agent was about to boot when it last
//! asked for a reboot, with the digest of the image that was booted then and
//! the id of the host's boot then. It stays until a host agent that starts
//! has seen what is booted, or the update has ended: a reboot that could not
//! be asked for does not remove it. `rolled_back` is the image the host left again, with why. Each is `null`
//! when there is none. `staged` is the image the host agent queued for the
//! next boot and was not asked to boot, in the same form as `pending`: a
//! host that boots it all the same is checked as after an activation. The
//! key is left out when there is none. The file is written whole beside its place and then
//! renamed into it, so that a reboot finds the old file or the new one.

use std::fs::File;
use std::io::Write;
use std::path::Path;

use serde::{Deserialize, Serialize};
use serde_json::json;

/// The name of the file in the state directory.
pub const FILE: &str = "os-update.json";

/// The name the file is written under before it takes its place.
const NEW_FILE: &str = ".os-update.json.new";

/// What the file holds.
#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct Kept {
    /// The image the host agent was about to boot.
    #[serde(default)]
    pub pending: Option<Pending>,
    /// The image the host left again.
    #[serde(default)]
    pub rolled_back: Option<RolledBack>,
    /// The image the host agent queued for the next boot, staged or the
    /// rollback image, and was not asked to boot.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub staged: Option<Pending>,
}

/// The image the host agent was about to boot when it asked for a reboot,
/// or the one it queued for the next boot.
#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
pub struct Pending {
    /// The image's digest.
    pub digest: String,
    /// The digest of the image that was booted then, if that one had one.
    #[serde(default)]
    pub booted_digest: Option<String>,
    /// The id of the host's boot then, if it could be read: a host agent
    /// that starts in the same boot knows that the host did not reboot.
    #[serde(default)]
    pub boot_id: Option<String>,
}

/// The image the host left again for the one before it.
#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
pub struct RolledBack {
    /// The image's digest.
    pub digest: String,
    /// Why: [`hostlink::HEALTH_CHECK_FAILED`] or [`hostlink::BOOT_FAILED`].
    pub reason: String,
    /// The checks that failed, for an image that failed its check.
    #[serde(default)]
    pub failed_checks: Vec<String>,
}

/// Reads the file of the state directory `dir`. A directory without the
/// file holds nothing; a file that cannot be read holds nothing either,
/// which is logged.
pub fn load(dir: &Path) -> Kept {
    let file = dir.join(FILE);
    let read = match std::fs::read(&file) {
        Ok(text) => serde_json::from_slice(&text).map_err(|err| err.to_string()),
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Kept::default(),
        Err(err) => Err(err.to_string()),
    };
    read.unwrap_or_else(|why| {
        hostlink::log(
            "error",
            "state-not-read",
            json!({"file": file, "reason": why}),
        );
        Kept::default()
    })
}

/// Writes the file of the state directory `dir`, which is made when it is
/// not there, in one step: the file is on the disk under another name before
/// it takes its place.
pub fn save(dir: &Path, kept: &Kept) -> std::io::Result<()> {
    std::fs::create_dir_all(dir)?;
    let new = dir.join(NEW_FILE);
    let mut file = File::create(&new)?;
    file.write_all(json!(kept).to_string().as_bytes())?;
    file.sync_all()?;
    std::fs::rename(&new, dir.join(FILE))?;
    // The rename is on the disk once the directory is; a file system that
    // cannot say so has still renamed the file.
    if let Ok(dir) = File::open(dir) {
        let _ = dir.sync_all();
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn directory() -> std::path::PathBuf {
        static NEXT: std::sync::atomic::AtomicU32 = std::sync::atomic::AtomicU32::new(0);
        let next = NEXT.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
        let dir =
            std::env::temp_dir().join(format!("host-agent-state-{}-{next}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        dir
    }

    #[test]
    fn the_file_is_written_whole_and_read_as_it_was_written() {
        let dir = directory().join("made/when/written");
        assert_eq!(load(&dir), Kept::default());
        assert!(!dir.exists(), "reading made the directory");

        let kept = Kept {
            pending: Some(Pending {
                digest: "sha256:bb".into(),
                booted_digest: Some("sha256:aa".into()),
                boot_id: Some("6c0b".into()),
            }),
            rolled_back: Some(RolledBack {
                digest: "sha256:cc".into(),
                reason: "health-check-failed".into(),
                failed_checks: vec!["qm-not-running".into()],
            }),
            staged: None,
        };
        save(&dir, &kept).expect("the file is written");
        assert_eq!(load(&dir), kept);
        let text = std::fs::read_to_string(dir.join(FILE)).expect("the file");
        assert_eq!(
            serde_json::from_str::<serde_json::Value>(&text).expect("JSON"),
            json!({
                "pending": {
                    "digest": "sha256:bb",
                    "booted_digest": "sha256:aa",
                    "boot_id": "6c0b",
                },
                "rolled_back": {
                    "digest": "sha256:cc",
                    "reason": "health-check-failed",
                    "failed_checks": ["qm-not-running"],
                },
            })
        );

        // Nothing is left beside it, and what holds nothing says so.
        save(&dir, &Kept::default()).expect("the file is written");
        let names: Vec<_> = std::fs::read_dir(&dir)
            .expect("the directory")
            .map(|entry| entry.expect("an entry").file_name())
            .collect();
        assert_eq!(names, [FILE]);
        let text = std::fs::read_to_string(dir.join(FILE)).expect("the file");
        assert_eq!(
            serde_json::from_str::<serde_json::Value>(&text).expect("JSON"),
            json!({"pending": null, "rolled_back": null})
        );
    }

    #[test]
    fn a_file_that_is_not_the_agents_holds_nothing() {
        let dir = directory();
        std::fs::create_dir_all(&dir).expect("the directory");
        for text in ["", "x", "[]", r#"{"pending": "sha256:bb"}"#] {
            std::fs::write(dir.join(FILE), text).expect("the file");
            assert_eq!(load(&dir), Kept::default(), "{text:?}");
        }
        // A file of an agent that kept less is read.
        std::fs::write(dir.join(FILE), r#"{"pending": {"digest": "sha256:bb"}}"#)
            .expect("the file");
        assert_eq!(
            load(&dir).pending,
            Some(Pending {
                digest: "sha256:bb".into(),
                booted_digest: None,
                boot_id: None,
            })
        );
    }
}
