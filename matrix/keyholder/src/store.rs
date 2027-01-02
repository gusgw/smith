//! The key holder's own records, kept beside the Matrix library's encrypted
//! store: the login session, the owner, each room's mark, messages held back,
//! the replay table and the record of sends.

use anyhow::Result;
use rusqlite::{Connection, OptionalExtension, params};
use std::path::Path;

pub struct Store {
    db: Connection,
}

/// A room's mark: the paging token of the chunk being delivered, and the
/// last event of that chunk already handled, if any.
#[derive(Clone, Debug, PartialEq)]
pub struct Mark {
    pub token: String,
    pub last: Option<String>,
}

/// A message held back because it cannot be decrypted yet, or because its
/// sender's device is not trusted yet.
#[derive(Clone, Debug)]
pub struct Held {
    pub room: String,
    pub event_id: String,
    pub reason: String,
    pub first_seen: i64,
    pub told: bool,
}

/// Something the owner is to be told of a message, until the bridge has
/// posted it: kind is "held", "lost" or "refused".
#[derive(Clone, Debug, PartialEq)]
pub struct Notice {
    pub kind: String,
    pub room: String,
    pub event_id: String,
    pub reason: String,
    /// Who sent the message, when it was another agent and not the owner.
    pub sender: Option<String>,
}

pub enum Replay {
    New,
    Same,
    Replayed { first_event: String },
}

impl Store {
    pub fn open(path: &Path) -> Result<Store> {
        let db = Connection::open(path)?;
        db.execute_batch(
            "PRAGMA journal_mode = WAL;
             PRAGMA synchronous = FULL;
             CREATE TABLE IF NOT EXISTS kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
             CREATE TABLE IF NOT EXISTS marks (room TEXT PRIMARY KEY, token TEXT NOT NULL, last TEXT);
             CREATE TABLE IF NOT EXISTS held (event_id TEXT PRIMARY KEY, room TEXT NOT NULL,
                 reason TEXT NOT NULL, first_seen INTEGER NOT NULL, told INTEGER NOT NULL DEFAULT 0);
             CREATE TABLE IF NOT EXISTS replay (session TEXT NOT NULL, idx INTEGER NOT NULL,
                 event_id TEXT NOT NULL, PRIMARY KEY (session, idx));
             CREATE TABLE IF NOT EXISTS sends (request TEXT PRIMARY KEY, room TEXT NOT NULL,
                 first_tried INTEGER NOT NULL, event_id TEXT);
             CREATE TABLE IF NOT EXISTS examined (event_id TEXT PRIMARY KEY, room TEXT NOT NULL,
                 outcome TEXT NOT NULL, at INTEGER NOT NULL);
             CREATE TABLE IF NOT EXISTS notices (kind TEXT NOT NULL, event_id TEXT NOT NULL,
                 room TEXT NOT NULL, reason TEXT NOT NULL, PRIMARY KEY (kind, event_id));",
        )?;
        // Notices say who sent a message that was not the owner's, since
        // there are rooms shared between agents. A store from before them
        // gets the column here, once.
        let has_sender = db
            .prepare("SELECT 1 FROM pragma_table_info('notices') WHERE name = 'sender'")?
            .exists([])?;
        if !has_sender {
            db.execute("ALTER TABLE notices ADD COLUMN sender TEXT", [])?;
        }
        Ok(Store { db })
    }

    pub fn get(&self, key: &str) -> Result<Option<String>> {
        Ok(self
            .db
            .query_row("SELECT value FROM kv WHERE key = ?1", [key], |r| r.get(0))
            .optional()?)
    }

    pub fn set(&self, key: &str, value: &str) -> Result<()> {
        self.db.execute(
            "INSERT INTO kv (key, value) VALUES (?1, ?2)
             ON CONFLICT (key) DO UPDATE SET value = excluded.value",
            [key, value],
        )?;
        Ok(())
    }

    pub fn remove(&self, key: &str) -> Result<()> {
        self.db.execute("DELETE FROM kv WHERE key = ?1", [key])?;
        Ok(())
    }

    /// Keeps a notice for the owner until notice_posted.
    pub fn add_notice(&self, n: &Notice) -> Result<()> {
        self.db.execute(
            "INSERT INTO notices (kind, event_id, room, reason, sender) VALUES (?1, ?2, ?3, ?4, ?5)
             ON CONFLICT (kind, event_id) DO UPDATE SET reason = excluded.reason,
                 sender = excluded.sender",
            params![n.kind, n.event_id, n.room, n.reason, n.sender],
        )?;
        Ok(())
    }

    /// The notices that the owner has not been given, oldest first.
    pub fn notices(&self) -> Result<Vec<Notice>> {
        let mut st = self
            .db
            .prepare("SELECT kind, room, event_id, reason, sender FROM notices ORDER BY rowid")?;
        let rows = st.query_map([], |r| {
            Ok(Notice {
                kind: r.get(0)?,
                room: r.get(1)?,
                event_id: r.get(2)?,
                reason: r.get(3)?,
                sender: r.get(4)?,
            })
        })?;
        Ok(rows.collect::<Result<Vec<_>, _>>()?)
    }

    /// Forgets a notice once it is posted. The bridge posts it under the
    /// request id KIND-EVENT (docs/protocol.md).
    pub fn notice_posted(&self, request: &str) -> Result<()> {
        self.db.execute(
            "DELETE FROM notices WHERE kind || '-' || event_id = ?1",
            [request],
        )?;
        Ok(())
    }

    pub fn mark(&self, room: &str) -> Result<Option<Mark>> {
        Ok(self
            .db
            .query_row(
                "SELECT token, last FROM marks WHERE room = ?1",
                [room],
                |r| {
                    Ok(Mark {
                        token: r.get(0)?,
                        last: r.get(1)?,
                    })
                },
            )
            .optional()?)
    }

    pub fn set_mark(&self, room: &str, mark: &Mark) -> Result<()> {
        self.db.execute(
            "INSERT INTO marks (room, token, last) VALUES (?1, ?2, ?3)
             ON CONFLICT (room) DO UPDATE SET token = excluded.token, last = excluded.last",
            params![room, mark.token, mark.last],
        )?;
        Ok(())
    }

    /// Records what became of a message from the owner that delivery
    /// examined, for the self-check.
    pub fn set_examined(&self, room: &str, event_id: &str, outcome: &str, now: i64) -> Result<()> {
        self.db.execute(
            "INSERT INTO examined (event_id, room, outcome, at) VALUES (?1, ?2, ?3, ?4)
             ON CONFLICT (event_id) DO UPDATE SET outcome = excluded.outcome, at = excluded.at",
            params![event_id, room, outcome, now],
        )?;
        Ok(())
    }

    /// What became of a message, if delivery examined it.
    pub fn outcome(&self, event_id: &str) -> Result<Option<String>> {
        Ok(self
            .db
            .query_row(
                "SELECT outcome FROM examined WHERE event_id = ?1",
                [event_id],
                |r| r.get(0),
            )
            .optional()?)
    }

    /// Whether a message is held.
    pub fn is_held(&self, event_id: &str) -> Result<bool> {
        Ok(self
            .db
            .query_row("SELECT 1 FROM held WHERE event_id = ?1", [event_id], |_| {
                Ok(())
            })
            .optional()?
            .is_some())
    }

    pub fn hold(&self, room: &str, event_id: &str, reason: &str, now: i64) -> Result<()> {
        self.db.execute(
            "INSERT INTO held (event_id, room, reason, first_seen) VALUES (?1, ?2, ?3, ?4)
             ON CONFLICT (event_id) DO UPDATE SET reason = excluded.reason",
            params![event_id, room, reason, now],
        )?;
        Ok(())
    }

    /// The held messages, in the order in which they were first held.
    pub fn held(&self) -> Result<Vec<Held>> {
        let mut st = self.db.prepare(
            "SELECT room, event_id, reason, first_seen, told FROM held ORDER BY first_seen, rowid",
        )?;
        let rows = st.query_map([], |r| {
            Ok(Held {
                room: r.get(0)?,
                event_id: r.get(1)?,
                reason: r.get(2)?,
                first_seen: r.get(3)?,
                told: r.get::<_, i64>(4)? != 0,
            })
        })?;
        Ok(rows.collect::<Result<Vec<_>, _>>()?)
    }

    pub fn set_told(&self, event_id: &str) -> Result<()> {
        self.db
            .execute("UPDATE held SET told = 1 WHERE event_id = ?1", [event_id])?;
        Ok(())
    }

    /// Ends the holding of a message. That it was held need not be told any
    /// more, if it has not been.
    pub fn release(&self, event_id: &str) -> Result<()> {
        self.db
            .execute("DELETE FROM held WHERE event_id = ?1", [event_id])?;
        self.notice_posted(&format!("held-{event_id}"))
    }

    /// Records that a room message used this session and index, and reports
    /// whether a different event used them first.
    pub fn check_replay(&self, session: &str, index: u32, event_id: &str) -> Result<Replay> {
        let first: Option<String> = self
            .db
            .query_row(
                "SELECT event_id FROM replay WHERE session = ?1 AND idx = ?2",
                params![session, index],
                |r| r.get(0),
            )
            .optional()?;
        match first {
            None => {
                self.db.execute(
                    "INSERT INTO replay (session, idx, event_id) VALUES (?1, ?2, ?3)",
                    params![session, index, event_id],
                )?;
                Ok(Replay::New)
            }
            Some(e) if e == event_id => Ok(Replay::Same),
            Some(e) => Ok(Replay::Replayed { first_event: e }),
        }
    }

    /// Records a send request the first time it is seen, and returns when it
    /// was first tried and the event it produced, if any.
    pub fn send_record(
        &self,
        request: &str,
        room: &str,
        now: i64,
    ) -> Result<(i64, Option<String>)> {
        self.db.execute(
            "INSERT INTO sends (request, room, first_tried) VALUES (?1, ?2, ?3)
             ON CONFLICT (request) DO NOTHING",
            params![request, room, now],
        )?;
        Ok(self.db.query_row(
            "SELECT first_tried, event_id FROM sends WHERE request = ?1",
            [request],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?)
    }

    pub fn send_done(&self, request: &str, event_id: &str) -> Result<()> {
        self.db.execute(
            "UPDATE sends SET event_id = ?2 WHERE request = ?1",
            [request, event_id],
        )?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn marks_held_replays_and_sends() {
        let dir = tempfile::tempdir().unwrap();
        let s = Store::open(&dir.path().join("s.db")).unwrap();
        assert_eq!(s.mark("!r").unwrap(), None);
        let m = Mark {
            token: "t1".into(),
            last: Some("$e".into()),
        };
        s.set_mark("!r", &m).unwrap();
        assert_eq!(s.mark("!r").unwrap(), Some(m));

        s.hold("!r", "$a", "no key", 10).unwrap();
        s.hold("!r", "$a", "untrusted device", 10).unwrap();
        let h = s.held().unwrap();
        assert_eq!(
            (h.len(), h[0].reason.as_str(), h[0].told),
            (1, "untrusted device", false)
        );
        s.set_told("$a").unwrap();
        assert!(s.held().unwrap()[0].told);
        s.release("$a").unwrap();
        assert!(s.held().unwrap().is_empty());

        // Held in the same second: in the order in which they came, also
        // when one is held again for another reason.
        for id in ["$z", "$m", "$c"] {
            s.hold("!r", id, "no key", 20).unwrap();
        }
        s.hold("!r", "$z", "untrusted device", 20).unwrap();
        let ids: Vec<String> = s.held().unwrap().into_iter().map(|h| h.event_id).collect();
        assert_eq!(ids, ["$z", "$m", "$c"]);
        for id in ids {
            s.release(&id).unwrap();
        }

        let n = |kind: &str| Notice {
            kind: kind.into(),
            room: "!r".into(),
            event_id: "$b".into(),
            reason: "why".into(),
            sender: None,
        };
        s.hold("!r", "$b", "no key", 10).unwrap();
        for kind in ["held", "refused", "refused"] {
            s.add_notice(&n(kind)).unwrap();
        }
        assert_eq!(s.notices().unwrap(), vec![n("held"), n("refused")]);
        s.release("$b").unwrap();
        assert_eq!(s.notices().unwrap(), vec![n("refused")]);
        s.notice_posted("refused-$other").unwrap();
        s.notice_posted("refused-$b").unwrap();
        assert!(s.notices().unwrap().is_empty());

        assert!(matches!(s.check_replay("S", 0, "$x").unwrap(), Replay::New));
        assert!(matches!(
            s.check_replay("S", 0, "$x").unwrap(),
            Replay::Same
        ));
        assert!(matches!(
            s.check_replay("S", 0, "$y").unwrap(),
            Replay::Replayed { .. }
        ));

        assert_eq!(s.send_record("r1", "!r", 5).unwrap(), (5, None));
        s.send_done("r1", "$sent").unwrap();
        assert_eq!(
            s.send_record("r1", "!r", 99).unwrap(),
            (5, Some("$sent".into()))
        );
    }
}
