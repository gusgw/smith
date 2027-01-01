//! What an agent's move to another machine asks of its key holder, beside
//! the recovery of its identity there: a seal for the archive that the
//! agent moves in, and the state of its rooms as the owner accepted it.
//!
//! The archive may lie for days where anyone could change it. The seal is a
//! digest of the archive keyed with the private half of the agent's
//! identity in Matrix, its cross-signing master key. The key holder that
//! wrote it has that key in its store, and the one that takes the agent
//! over has it once the owner has given the recovery key; nobody else has
//! it, the agent and the homeserver among them. So the two can tell each
//! other that an archive is the one that was made, without a new secret and
//! without the owner's comparing anything.

use anyhow::{Context, Result, anyhow, bail};
use hmac::{Hmac, KeyInit, Mac};
use matrix_sdk::encryption::export_secrets_bundle_from_store;
use serde_json::{Map, Value, json};
use sha2::Sha256;

use crate::{Config, open_store, read_stdin_line};

/// What the identity's key is used for here, so that a seal is no use for
/// anything else that the same key makes.
const PURPOSE: &[u8] = b"the seal of an agent's archive, form 1";

/// The seal of a digest under a key: HMAC-SHA256, with a key drawn from the
/// identity's for this purpose alone.
fn seal_of(identity: &[u8], digest: &str) -> Result<String> {
    let mac = |key: &[u8], text: &[u8]| -> Result<Vec<u8>> {
        let mut mac = Hmac::<Sha256>::new_from_slice(key).map_err(|e| anyhow!("{e}"))?;
        mac.update(text);
        Ok(mac.finalize().into_bytes().to_vec())
    };
    let seal = mac(&mac(identity, PURPOSE)?, digest.as_bytes())?;
    Ok(seal.iter().map(|b| format!("{b:02x}")).collect())
}

/// Prints the seal of an archive, named by its SHA-256. It reads the store
/// alone, and never reaches the homeserver.
pub(crate) async fn seal(cfg: &Config, digest: &str) -> Result<()> {
    if digest.len() != 64
        || !digest
            .bytes()
            .all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
    {
        bail!("an archive is named by its SHA-256, in 64 hexadecimal digits");
    }
    let found = export_secrets_bundle_from_store(cfg.state_dir.join("sdk"), Some(&cfg.passphrase))
        .await
        .context("reading the agent's identity from the store")?;
    let Some((_, secrets)) = found else {
        bail!("not logged in");
    };
    let identity = vodozemac::base64_decode(&secrets.cross_signing.master_key)
        .map_err(|e| anyhow!("the agent's identity in the store: {e}"))?;
    println!("{}", json!({"seal": seal_of(&identity, digest)?}));
    Ok(())
}

fn granted(cfg: &Config) -> Vec<String> {
    std::fs::read_to_string(&cfg.rooms_file)
        .unwrap_or_default()
        .split_whitespace()
        .map(str::to_string)
        .collect()
}

fn baseline(room: &str) -> String {
    format!("baseline {room}")
}

/// Prints, for each granted room, the state that the owner accepted
/// (watch.rs): who is in it, and who may do what there. For a room that the
/// agent has stopped acting on, that is the state before it changed.
pub(crate) fn rooms(cfg: &Config) -> Result<()> {
    let store = open_store(cfg)?;
    let mut rooms = Map::new();
    for room in granted(cfg) {
        if let Some(text) = store.get(&baseline(&room))? {
            rooms.insert(room, serde_json::from_str(&text)?);
        }
    }
    println!("{}", json!({"rooms": rooms}));
    Ok(())
}

/// Takes over those states, from standard input, in a store that has seen
/// none of the rooms yet. Without them the new key holder would accept each
/// room as it finds it, and with it a stranger who joined before the move
/// or while the agent was on its way.
pub(crate) fn adopt(cfg: &Config) -> Result<()> {
    let told: Value = serde_json::from_str(&read_stdin_line()?)
        .context("the rooms' states, on standard input, are not JSON")?;
    let store = open_store(cfg)?;
    let mut adopted = Vec::new();
    for room in granted(cfg) {
        let state = &told["rooms"][&room];
        if state.is_null() || store.get(&baseline(&room))?.is_some() {
            continue;
        }
        if !state["members"].is_array() || !state["creators"].is_array() {
            bail!("the state given for {room} is not a room's");
        }
        store.set(&baseline(&room), &serde_json::to_string(state)?)?;
        adopted.push(room);
    }
    println!("{}", json!({"adopted": adopted}));
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::seal_of;

    /// A seal depends on the whole of the digest and of the key, and is the
    /// same wherever it is made. The value is written down, so that a later
    /// release that made another could not read the archives of this one
    /// without this test's failing. (Checked against Python's hmac module.)
    #[test]
    fn a_seal_is_the_same_wherever_it_is_made() {
        let digest = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08";
        let seal = seal_of(&[7; 32], digest).unwrap();
        assert_eq!(
            seal,
            "6e6d8eba1dc14f70de1dbb1d9471390bd58ee8d36cbc00c3569cef36c6b23864"
        );
        assert_ne!(seal, seal_of(&[8; 32], digest).unwrap());
        assert_ne!(seal, seal_of(&[7; 32], &digest.replace('8', "9")).unwrap());
    }
}
