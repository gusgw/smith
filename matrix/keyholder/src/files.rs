//! Files the owner sends. A file's bytes are on the homeserver, encrypted;
//! its key and the hash of those bytes are in the owner's encrypted message.
//! The key holder fetches the bytes with a limit on size and time, checks
//! them against the hash, decrypts them, and leaves the file where the
//! bridge alone can take it. The bridge gets a file, never its key.

use crate::{Config, log};
use anyhow::{Context, Result};
use keyholder::protocol::FileRef;
use matrix_sdk::Client;
use matrix_sdk_base::crypto::{AttachmentDecryptor, MediaEncryptionInfo};
use serde_json::Value;
use sha2::{Digest, Sha256};
use std::io::Write;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::time::Duration;

/// The message types that carry a file.
pub(crate) const FILE_TYPES: [&str; 4] = ["m.file", "m.image", "m.audio", "m.video"];

/// How the reason begins when a message waits for its file.
pub(crate) const LATER: &str = "its file cannot be fetched yet";

/// What became of a message's file.
pub(crate) enum Fetched {
    /// The message carries no file, or this installation takes none.
    None,
    File(FileRef),
    /// Not now, for a reason that may pass; the message is held and tried
    /// again.
    Hold(String),
    /// Never; the message is refused.
    Refuse(String),
}

/// Fetches, checks and decrypts the file of a file message, and takes the
/// file's key and address out of the content that goes on to the bridge.
pub(crate) async fn fetch(
    cfg: &Config,
    client: &Client,
    content: &mut Value,
    id: &str,
) -> Result<Fetched> {
    let Some(dir) = &cfg.files_dir else {
        return Ok(Fetched::None);
    };
    if !content["msgtype"]
        .as_str()
        .is_some_and(|t| FILE_TYPES.contains(&t))
    {
        return Ok(Fetched::None);
    }
    let refuse = |why: &str| Ok(Fetched::Refuse(why.to_string()));
    let file = content["file"].clone();
    if !file.is_object() {
        return refuse(if content["url"].is_string() {
            "its file was not encrypted"
        } else {
            "it names no file"
        });
    }
    let Ok(info) = serde_json::from_value::<MediaEncryptionInfo>(file.clone()) else {
        return refuse("its file's key or hash cannot be read");
    };
    let Some((server, media)) = file["url"].as_str().and_then(parse_mxc) else {
        return refuse("its file's address cannot be read");
    };
    let limit = cfg.max_file;
    let too_large = format!(
        "its file is larger than the limit of {} MB",
        limit.div_ceil(1 << 20)
    );
    if content["info"]["size"].as_u64().is_some_and(|s| s > limit) {
        return Ok(Fetched::Refuse(too_large));
    }
    std::fs::create_dir_all(dir).with_context(|| format!("making {}", dir.display()))?;
    let name = hex(&Sha256::digest(id.as_bytes())[..16]);
    let enc = dir.join(format!("tmp-{name}.enc"));
    let dec = dir.join(format!("tmp-{name}.dec"));
    let done = dir.join(&name);
    let got = tokio::time::timeout(
        cfg.file_timeout,
        download(client, &server, &media, &enc, limit),
    )
    .await
    .unwrap_or_else(|_| {
        Download::Later(format!(
            "it took longer than {} seconds",
            cfg.file_timeout.as_secs()
        ))
    });
    let outcome = match got {
        Download::Done => {
            let (from, to) = (enc.clone(), dec.clone());
            match tokio::task::spawn_blocking(move || decrypt(&from, &to, info)).await? {
                Ok(size) => {
                    std::fs::set_permissions(&dec, std::fs::Permissions::from_mode(0o640))?;
                    std::fs::rename(&dec, &done)?;
                    Fetched::File(FileRef {
                        path: done.to_string_lossy().into_owned(),
                        size,
                    })
                }
                Err(e) if e.to_string().contains("Hash mismatch") => Fetched::Refuse(
                    "its file does not match the hash in the owner's message".into(),
                ),
                Err(e) => Fetched::Refuse(format!("its file could not be decrypted: {e}")),
            }
        }
        Download::TooLarge => Fetched::Refuse(too_large),
        Download::Never(why) => Fetched::Refuse(format!("its file could not be fetched: {why}")),
        Download::Later(why) => Fetched::Hold(format!("{LATER}: {why}")),
    };
    let _ = std::fs::remove_file(&enc);
    let _ = std::fs::remove_file(&dec);
    if matches!(outcome, Fetched::File(_))
        && let Some(c) = content.as_object_mut()
    {
        // The bridge has the file; it needs neither the key nor the address.
        c.remove("file");
        if let Some(i) = c.get_mut("info").and_then(Value::as_object_mut) {
            i.remove("thumbnail_file");
            i.remove("thumbnail_url");
        }
    }
    Ok(outcome)
}

enum Download {
    Done,
    TooLarge,
    Never(String),
    Later(String),
}

/// Splits mxc://SERVER/MEDIA, accepting only the characters a server name
/// and a media id may have, so that neither can change the request's path.
fn parse_mxc(uri: &str) -> Option<(String, String)> {
    let (server, media) = uri.strip_prefix("mxc://")?.split_once('/')?;
    let server_ok = !server.is_empty()
        && server
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || ".-:[]".contains(c));
    let media_ok = !media.is_empty()
        && media
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || "_-".contains(c));
    (server_ok && media_ok).then(|| (server.to_string(), media.to_string()))
}

/// Downloads the encrypted bytes to a file, stopping as soon as they pass
/// the limit, so that a homeserver cannot fill the memory or the disk. It
/// asks as the agent, as homeservers now require, and falls back to the
/// older address on a homeserver that does not know the newer one.
async fn download(client: &Client, server: &str, media: &str, to: &Path, limit: u64) -> Download {
    let base = client.homeserver();
    let base = base.as_str().trim_end_matches('/');
    let token = client.access_token().unwrap_or_default();
    let mut resp = None;
    for path in [
        "_matrix/client/v1/media/download",
        "_matrix/media/v3/download",
    ] {
        let url = format!("{base}/{path}/{server}/{media}");
        let r = match client
            .http_client()
            .raw()
            .get(&url)
            .bearer_auth(&token)
            .send()
            .await
        {
            Ok(r) => r,
            Err(e) => return Download::Later(e.to_string()),
        };
        let status = r.status().as_u16();
        match status {
            200 => {
                resp = Some(r);
                break;
            }
            // An older homeserver does not know the first address.
            404 | 405 if path.contains("/v1/") => {
                let body = r.text().await.unwrap_or_default();
                if body.contains("M_UNRECOGNIZED") {
                    continue;
                }
                return Download::Never("the homeserver does not have it".into());
            }
            404 => return Download::Never("the homeserver does not have it".into()),
            429 | 500..=599 => return Download::Later(format!("the homeserver answered {status}")),
            _ => return Download::Never(format!("the homeserver answered {status}")),
        }
    }
    let Some(mut resp) = resp else {
        return Download::Never("the homeserver does not offer files".into());
    };
    let mut out = match std::fs::File::create(to) {
        Ok(f) => f,
        Err(e) => return Download::Later(format!("writing it: {e}")),
    };
    let mut size = 0u64;
    loop {
        match resp.chunk().await {
            Ok(Some(chunk)) => {
                size += chunk.len() as u64;
                if size > limit {
                    return Download::TooLarge;
                }
                if let Err(e) = out.write_all(&chunk) {
                    return Download::Later(format!("writing it: {e}"));
                }
            }
            Ok(None) => return Download::Done,
            Err(e) => return Download::Later(e.to_string()),
        }
    }
}

/// Decrypts from one file to another, and returns the size. The decryptor
/// checks the hash of the encrypted bytes as it reads, and fails at the end
/// if it is not the one in the owner's message.
fn decrypt(from: &Path, to: &Path, info: MediaEncryptionInfo) -> std::io::Result<u64> {
    let mut input = std::io::BufReader::new(std::fs::File::open(from)?);
    let mut reader = AttachmentDecryptor::new(&mut input, info).map_err(std::io::Error::other)?;
    let mut out = std::fs::File::create(to)?;
    let size = std::io::copy(&mut reader, &mut out)?;
    out.sync_all()?;
    Ok(size)
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}

/// Removes files left here for more than a day: the bridge takes each file
/// as its message is delivered, so one still here was never taken.
pub(crate) fn sweep(dir: &Path) {
    let Ok(entries) = std::fs::read_dir(dir) else {
        return;
    };
    let limit = Duration::from_secs(24 * 3600);
    for e in entries.flatten() {
        let old = e
            .metadata()
            .and_then(|m| m.modified())
            .ok()
            .and_then(|t| t.elapsed().ok())
            .is_some_and(|age| age > limit);
        if old && std::fs::remove_file(e.path()).is_ok() {
            log(format!(
                "removed a file never taken: {}",
                e.path().display()
            ));
        }
    }
}

/// Where the key holder leaves files for the bridge, if it takes any.
pub(crate) fn dir_from_env() -> Option<PathBuf> {
    std::env::var("KEYHOLDER_FILES_DIR").ok().map(PathBuf::from)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn mxc_addresses_cannot_change_the_path() {
        assert_eq!(
            parse_mxc("mxc://example.org:8448/AbC_-123"),
            Some(("example.org:8448".into(), "AbC_-123".into()))
        );
        for bad in [
            "https://example.org/x",
            "mxc://example.org",
            "mxc://example.org/",
            "mxc://example.org/a/b",
            "mxc://example.org/../x",
            "mxc://exa mple.org/x",
            "mxc:///x",
            "mxc://example.org/a?b",
        ] {
            assert_eq!(parse_mxc(bad), None, "{bad}");
        }
    }

    #[test]
    fn old_files_are_swept() {
        let tmp = tempfile::tempdir().unwrap();
        let dir = tmp.path();
        let (old, new) = (dir.join("old"), dir.join("new"));
        std::fs::write(&old, b"x").unwrap();
        std::fs::write(&new, b"x").unwrap();
        let two_days = std::time::SystemTime::now() - Duration::from_secs(48 * 3600);
        std::fs::File::options()
            .write(true)
            .open(&old)
            .unwrap()
            .set_modified(two_days)
            .unwrap();
        sweep(dir);
        assert!(!old.exists() && new.exists());
    }
}
