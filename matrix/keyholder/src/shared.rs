//! Rooms shared between agents. In such a room the owner and several of the
//! owner's agents on this machine are members, and an agent is passed what
//! another of them says there, under the bridge's rules.
//!
//! A Matrix id does not show that a message comes from one of the owner's
//! agents: whoever has an account's password can log in as it, and the
//! homeserver can add a device to any account. So the root service, which
//! made every agent on this machine, records for each shared room the other
//! agents that share it, each with the public master key of its Matrix
//! identity, in a list that only it writes. The key holder signs such an
//! identity with its own, exactly as it takes the owner's identity from
//! another agent here (Holder::settle_identity), and passes on a message
//! only from a device that the recorded identity has signed. Nothing of this
//! reaches a room that is not in the list.

use matrix_sdk::ruma::{OwnedRoomId, OwnedUserId, RoomId, UserId};
use std::collections::BTreeMap;
use std::path::Path;

/// Another of the owner's agents on this machine, as the root service
/// recorded it: its account, and the public master key of its identity.
#[derive(Clone, Debug, PartialEq)]
pub(crate) struct Peer {
    pub user: OwnedUserId,
    pub key: String,
}

/// The shared rooms, and for each the agents that this one shares it with.
#[derive(Clone, Debug, Default, PartialEq)]
pub(crate) struct Shared(BTreeMap<OwnedRoomId, Vec<Peer>>);

impl Shared {
    /// Reads the list that the root service writes. Without the file there
    /// are no shared rooms, as before there were any; a file that cannot be
    /// read is an error, and not a revoke.
    pub fn read(path: &Path) -> std::io::Result<Shared> {
        match std::fs::read_to_string(path) {
            Ok(text) => Ok(Shared::parse(&text)),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(Shared::default()),
            Err(e) => Err(e),
        }
    }

    /// A line `ROOM` names a shared room, and a line `ROOM USER KEY` one
    /// agent that shares it. An agent whose line is not well formed is left
    /// out, and so is one that the list gives two keys: it is then a
    /// stranger in the room, which stops the room.
    pub fn parse(text: &str) -> Shared {
        let mut rooms: BTreeMap<OwnedRoomId, Vec<Peer>> = BTreeMap::new();
        for line in text.lines() {
            let mut words = line.split_whitespace();
            let Some(room) = words.next().filter(|w| !w.starts_with('#')) else {
                continue;
            };
            let Ok(room) = RoomId::parse(room) else {
                continue;
            };
            let peers = rooms.entry(room).or_default();
            let (Some(user), Some(key), None) = (words.next(), words.next(), words.next()) else {
                continue;
            };
            let Ok(user) = UserId::parse(user) else {
                continue;
            };
            if !is_master_key(key) {
                continue;
            }
            peers.push(Peer {
                user,
                key: key.to_string(),
            });
        }
        let all: Vec<Peer> = rooms.values().flatten().cloned().collect();
        for peers in rooms.values_mut() {
            peers.retain(|p| all.iter().all(|q| q.user != p.user || q.key == p.key));
            peers.dedup();
        }
        Shared(rooms)
    }

    pub fn rooms(&self) -> impl Iterator<Item = &OwnedRoomId> {
        self.0.keys()
    }

    /// The agents that share a room with this one, if the room is shared.
    pub fn peers(&self, room: &RoomId) -> Option<&[Peer]> {
        self.0.get(room).map(Vec::as_slice)
    }

    /// Every agent in the list, once.
    pub fn all_peers(&self) -> Vec<Peer> {
        let mut out: Vec<Peer> = Vec::new();
        for p in self.0.values().flatten() {
            if !out.contains(p) {
                out.push(p.clone());
            }
        }
        out
    }
}

/// Whether a word is a public master key as Matrix writes it: 32 bytes in
/// unpadded base64.
fn is_master_key(word: &str) -> bool {
    word.len() == 43
        && word
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'+' || b == b'/')
}

/// Whether one of these agents has this account.
pub(crate) fn find<'a>(peers: &'a [Peer], user: &UserId) -> Option<&'a Peer> {
    peers.iter().find(|p| p.user == user)
}

#[cfg(test)]
mod tests {
    use super::*;

    const KEY: &str = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA";
    const OTHER: &str = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB";

    /// A room with no agent listed is still a shared room, and a line that is
    /// not well formed names no agent.
    #[test]
    fn the_list_names_rooms_and_their_agents() {
        let s = Shared::parse(&format!(
            "# written by the root service\n!a:x\n!a:x @b:x {KEY}\n!c:x\n!a:x @d:x short\n!a:x nobody {KEY}\n!a:x @e:x {KEY} more\n"
        ));
        let a = RoomId::parse("!a:x").unwrap();
        let peers = s.peers(&a).unwrap();
        assert_eq!(peers.len(), 1);
        assert_eq!(peers[0].user.as_str(), "@b:x");
        assert_eq!(peers[0].key, KEY);
        assert_eq!(s.peers(&RoomId::parse("!c:x").unwrap()), Some(&[][..]));
        assert_eq!(s.peers(&RoomId::parse("!other:x").unwrap()), None);
        assert_eq!(s.rooms().count(), 2);
    }

    /// An agent that the list gives two identities is in no room: whichever
    /// is wrong, neither is believed.
    #[test]
    fn an_agent_with_two_keys_is_left_out() {
        let s = Shared::parse(&format!(
            "!a:x @b:x {KEY}\n!c:x @b:x {OTHER}\n!c:x @d:x {KEY}\n"
        ));
        assert!(s.peers(&RoomId::parse("!a:x").unwrap()).unwrap().is_empty());
        let c = s.peers(&RoomId::parse("!c:x").unwrap()).unwrap();
        assert_eq!(c.len(), 1);
        assert_eq!(c[0].user.as_str(), "@d:x");
        assert_eq!(s.all_peers().len(), 1);
    }

    /// No file means no shared rooms, which is how every agent begins.
    #[test]
    fn without_the_list_no_room_is_shared() {
        let dir = tempfile::tempdir().unwrap();
        assert_eq!(
            Shared::read(&dir.path().join("none")).unwrap(),
            Shared::default()
        );
    }
}
