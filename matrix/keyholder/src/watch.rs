//! Unexpected changes to a granted room. The key holder keeps, for
//! each room, a baseline of the state that decides who can read the agent's
//! words and who can act in the room: its members, its join rule, its
//! history visibility, its guest access, whether it is encrypted, and its
//! power levels. When the room no longer matches its baseline, the key
//! holder holds the owner's messages there and refuses the agent's sends,
//! until the owner accepts the change at the terminal. Acceptance names a
//! digest of the state the owner was shown, so a further change made
//! meanwhile still stops the room.

use std::collections::BTreeMap;
use std::path::Path;

use anyhow::Result;
use matrix_sdk::{
    Client, RoomMemberships,
    ruma::{OwnedUserId, RoomId, UserId, api::client::state::get_state_events},
};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};

/// The room's state that matters, as JSON whose keys are sorted, so that
/// equal states have equal text. It is read whole from the homeserver,
/// because the client's own copy fills in only gradually after a join, and
/// a baseline taken from a partial copy would see the rest arrive as a
/// change. The members are also those in the client's copy, because the
/// client encrypts to them: a homeserver that names a member in one place
/// and not in the other would otherwise hide a reader from this check.
///
/// `expected` are the agents that share the room with this one, if it is a
/// room shared between agents, and is empty for every other room. They are
/// left out of the members as the agent itself is: the owner named them at
/// the terminal, and the key holder checks each one's identity by itself
/// before anything is sent where it could read.
pub(crate) async fn snapshot(
    client: &Client,
    room: &RoomId,
    me: &UserId,
    expected: &[OwnedUserId],
) -> Result<Value> {
    let counts = |who: &str| who != me.as_str() && !expected.iter().any(|e| e.as_str() == who);
    let resp = client
        .send(get_state_events::v3::Request::new(room.to_owned()))
        .await?;
    let mut members = Vec::new();
    let mut creators = Vec::new();
    let mut fields = serde_json::Map::new();
    let mut power = json!({});
    for raw in &resp.room_state {
        let ev: Value = raw.deserialize_as()?;
        let content = &ev["content"];
        match ev["type"].as_str().unwrap_or_default() {
            "m.room.member" => {
                let who = ev["state_key"].as_str().unwrap_or_default();
                let membership = content["membership"].as_str().unwrap_or_default();
                if counts(who) && (membership == "join" || membership == "invite") {
                    members.push(who.to_string());
                }
            }
            "m.room.join_rules" => {
                fields.insert("join_rule".into(), content["join_rule"].clone());
            }
            "m.room.history_visibility" => {
                fields.insert(
                    "history_visibility".into(),
                    content["history_visibility"].clone(),
                );
            }
            "m.room.guest_access" => {
                fields.insert("guest_access".into(), content["guest_access"].clone());
            }
            "m.room.encryption" => {
                fields.insert("encryption".into(), content["algorithm"].clone());
            }
            "m.room.power_levels" => power = content.clone(),
            // From room version 12 the creators, and in a direct chat those
            // invited with them, have power above any level.
            "m.room.create" => {
                if let Some(s) = ev["sender"].as_str() {
                    creators.push(s.to_string());
                }
                for c in content["additional_creators"]
                    .as_array()
                    .into_iter()
                    .flatten()
                {
                    if let Some(c) = c.as_str() {
                        creators.push(c.to_string());
                    }
                }
                fields.insert("room_version".into(), content["room_version"].clone());
            }
            _ => {}
        }
    }
    if let Some(r) = client.get_room(room) {
        for m in r.members(RoomMemberships::ACTIVE).await? {
            if counts(m.user_id().as_str()) {
                members.push(m.user_id().to_string());
            }
        }
    }
    members.sort();
    members.dedup();
    creators.sort();
    // The power levels, with the specification's defaults for what the
    // event leaves out.
    let level = |k: &str, d: i64| power[k].as_i64().unwrap_or(d);
    let users: BTreeMap<String, i64> = power["users"]
        .as_object()
        .into_iter()
        .flatten()
        .map(|(u, l)| (u.clone(), l.as_i64().unwrap_or(0)))
        .collect();
    let mut out = json!({
        "members": members,
        "creators": creators,
        "power": {
            "users": users,
            "users_default": level("users_default", 0),
            "events_default": level("events_default", 0),
            "state_default": level("state_default", 50),
            "invite": level("invite", 0),
            "kick": level("kick", 50),
            "ban": level("ban", 50),
            "redact": level("redact", 50),
        },
    });
    for key in [
        "join_rule",
        "history_visibility",
        "guest_access",
        "encryption",
        "room_version",
    ] {
        out[key] = fields.remove(key).unwrap_or(Value::Null);
    }
    Ok(out)
}

/// The digest the owner accepts: SHA-256 of the state's text, in hex.
pub(crate) fn digest(text: &str) -> String {
    Sha256::digest(text.as_bytes())
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect()
}

/// Says, in plain words, how the room's state changed.
pub(crate) fn describe(before: &Value, after: &Value) -> String {
    let mut out = Vec::new();
    let list = |v: &Value| -> Vec<String> {
        v.as_array()
            .map(|a| {
                a.iter()
                    .filter_map(|x| x.as_str().map(str::to_string))
                    .collect()
            })
            .unwrap_or_default()
    };
    let (was, now) = (list(&before["members"]), list(&after["members"]));
    let added: Vec<_> = now.iter().filter(|m| !was.contains(m)).cloned().collect();
    let gone: Vec<_> = was.iter().filter(|m| !now.contains(m)).cloned().collect();
    if !added.is_empty() {
        out.push(format!("new members {}", added.join(", ")));
    }
    if !gone.is_empty() {
        out.push(format!("members gone {}", gone.join(", ")));
    }
    if before["creators"] != after["creators"] {
        out.push(format!(
            "creators {} to {}",
            before["creators"], after["creators"]
        ));
    }
    for key in [
        "join_rule",
        "history_visibility",
        "guest_access",
        "encryption",
        "room_version",
    ] {
        if before[key] != after[key] {
            out.push(format!(
                "{} {} to {}",
                key.replace('_', " "),
                before[key],
                after[key]
            ));
        }
    }
    if before["power"] != after["power"] {
        let (pb, pa) = (&before["power"]["users"], &after["power"]["users"]);
        let mut users: Vec<String> = Vec::new();
        for (u, l) in pa.as_object().into_iter().flatten() {
            if pb.get(u) != Some(l) {
                users.push(format!("{u} {} to {l}", pb.get(u).unwrap_or(&json!(0))));
            }
        }
        for u in pb.as_object().into_iter().flatten().map(|(u, _)| u) {
            if pa.get(u).is_none() {
                users.push(format!("{u} {} to 0", pb[u]));
            }
        }
        if users.is_empty() {
            out.push("power levels changed".into());
        } else {
            out.push(format!("power levels {}", users.join(", ")));
        }
    }
    if out.is_empty() {
        "the room's state changed".into()
    } else {
        out.join("; ")
    }
}

/// The digests the owner has accepted for a room, from the list the root
/// service writes: one "ROOM DIGEST" per line.
pub(crate) fn accepted(file: &Path, room: &str) -> Vec<String> {
    std::fs::read_to_string(file)
        .unwrap_or_default()
        .lines()
        .filter_map(|l| l.split_once(' '))
        .filter(|(r, _)| *r == room)
        .map(|(_, d)| d.trim().to_string())
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn state(members: &[&str], power: &[(&str, i64)]) -> Value {
        let users: BTreeMap<String, i64> = power.iter().map(|(u, l)| (u.to_string(), *l)).collect();
        json!({"members": members, "join_rule": "invite", "history_visibility": "shared",
               "guest_access": "forbidden", "encryption": "m.megolm.v1.aes-sha2",
               "power": {"users": users, "users_default": 0}})
    }

    #[test]
    fn changes_are_described_in_plain_words() {
        let a = state(&["@o:x"], &[("@o:x", 100)]);
        let b = state(&["@o:x", "@s:x"], &[("@o:x", 100), ("@s:x", 50)]);
        let d = describe(&a, &b);
        assert!(d.contains("new members @s:x"), "{d}");
        assert!(d.contains("power levels @s:x 0 to 50"), "{d}");
        assert_eq!(
            describe(&b, &a),
            "members gone @s:x; power levels @s:x 50 to 0"
        );
    }

    #[test]
    fn equal_states_have_equal_digests() {
        let a = state(&["@o:x"], &[("@o:x", 100)]);
        let t = serde_json::to_string(&a).unwrap();
        assert_eq!(
            digest(&t),
            digest(&serde_json::to_string(&a.clone()).unwrap())
        );
        assert_eq!(digest(&t).len(), 64);
    }

    #[test]
    fn accepted_digests_are_read_by_room() {
        let dir = tempfile::tempdir().unwrap();
        let f = dir.path().join("accepted");
        std::fs::write(&f, "!a:x d1\n!b:x d2\n!a:x d3\n").unwrap();
        assert_eq!(accepted(&f, "!a:x"), vec!["d1", "d3"]);
        assert!(accepted(&dir.path().join("none"), "!a:x").is_empty());
    }
}
