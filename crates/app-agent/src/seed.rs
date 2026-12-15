//! The seed: what a device is given for its first boot, three files in one
//! directory. `endpoint` holds the fleet service's address, `ca.crt` the one
//! CA the device trusts it by, and `token` the enrollment token.

use std::path::Path;

/// The files of a seed, in the order a missing one is reported.
const FILES: [&str; 3] = ["endpoint", "ca.crt", "token"];

/// A seed that holds its three files.
#[derive(Debug, PartialEq, Eq)]
pub struct Seed {
    /// The fleet service's address, without a slash at its end.
    pub endpoint: String,
    /// The CA certificates the fleet service is trusted by, as PEM.
    pub ca: String,
    /// The enrollment token.
    pub token: String,
}

/// Why a directory gives no seed.
#[derive(Debug, PartialEq, Eq)]
pub enum Missing {
    /// The directory is not there, or holds none of the three files.
    NoSeed,
    /// The directory holds some of the files and not this one.
    File(&'static str),
}

/// Reads the seed of `dir`. A file that cannot be read, or holds nothing
/// but white space, counts as missing.
///
/// # Errors
///
/// [`Missing`] when the directory does not hold the three files.
pub fn read(dir: &Path) -> Result<Seed, Missing> {
    let [endpoint, ca, token] = FILES.map(|name| {
        std::fs::read_to_string(dir.join(name))
            .ok()
            .map(|text| text.trim().to_string())
            .filter(|text| !text.is_empty())
    });
    match (endpoint, ca, token) {
        (None, None, None) => Err(Missing::NoSeed),
        (Some(endpoint), Some(ca), Some(token)) => Ok(Seed {
            endpoint: endpoint.trim_end_matches('/').to_string(),
            ca,
            token,
        }),
        (None, _, _) => Err(Missing::File(FILES[0])),
        (_, None, _) => Err(Missing::File(FILES[1])),
        (_, _, None) => Err(Missing::File(FILES[2])),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn dir_with(files: &[(&str, &str)]) -> tempfile::TempDir {
        let dir = tempfile::tempdir().expect("a directory");
        for (name, content) in files {
            std::fs::write(dir.path().join(name), content).expect("a file");
        }
        dir
    }

    #[test]
    fn reads_the_three_files_without_the_white_space_around_them() {
        let dir = dir_with(&[
            ("endpoint", "https://10.0.2.2:8443/\n"),
            ("ca.crt", "-----BEGIN CERTIFICATE-----\nAA==\n"),
            ("token", "  a-token\n"),
        ]);
        assert_eq!(
            read(dir.path()),
            Ok(Seed {
                endpoint: "https://10.0.2.2:8443".into(),
                ca: "-----BEGIN CERTIFICATE-----\nAA==".into(),
                token: "a-token".into(),
            })
        );
    }

    #[test]
    fn tells_no_seed_from_a_seed_that_misses_a_file() {
        let nowhere = dir_with(&[]).path().join("none");
        assert_eq!(read(&nowhere), Err(Missing::NoSeed));
        assert_eq!(read(dir_with(&[]).path()), Err(Missing::NoSeed));
        assert_eq!(
            read(dir_with(&[("notes", "x")]).path()),
            Err(Missing::NoSeed)
        );

        let all = [("endpoint", "https://h"), ("ca.crt", "c"), ("token", "t")];
        for (index, missing) in FILES.into_iter().enumerate() {
            let mut files = all.to_vec();
            files.remove(index);
            assert_eq!(read(dir_with(&files).path()), Err(Missing::File(missing)));

            // An empty file is no file.
            let mut files = all.to_vec();
            files[index].1 = " \n";
            assert_eq!(read(dir_with(&files).path()), Err(Missing::File(missing)));
        }
    }
}
