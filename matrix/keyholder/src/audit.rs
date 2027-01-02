//! The self-check. Now and then the key holder lists what
//! the homeserver holds in each granted room, newest first, back to the
//! agent's own join, independently of delivery, which reads forward from its
//! mark. A message from the owner after the last event delivery examined is
//! on its way, and stuck if it has waited longer than the limit. A message
//! from the owner before it that delivery never examined is missing: it is
//! held, so that delivery takes it up again, and the owner is told.
//!
//! The check runs in its own task, with its own connection to the store, so
//! that it goes on while delivery waits for the bridge. Each check is written
//! to audit.json beside the store, which the status command reads; a check that
//! stops being written counts as a failure there.

use std::path::Path;

use anyhow::Result;
use matrix_sdk::{
    Client, RoomState,
    ruma::{OwnedUserId, RoomId, UInt, api::client::message::get_message_events},
};
use serde::Serialize;
use serde_json::Value;

use keyholder::store::Store;

/// The reason a missing message is held under, which the bridge words for
/// the owner.
pub(crate) const MISSING: &str =
    "the self-check found that it had not been passed on; it is being passed on now";

/// One message the check found stuck or missing.
#[derive(Clone, Debug, Serialize)]
pub(crate) struct Found {
    pub room: String,
    pub event_id: String,
    pub waited_secs: i64,
}

/// What one check found; written to audit.json.
#[derive(Debug, Default, Serialize)]
pub(crate) struct Report {
    pub checked_at_ms: i64,
    pub every_secs: u64,
    pub stuck_after_secs: i64,
    pub rooms: usize,
    pub stuck: Vec<Found>,
    pub missing: Vec<Found>,
    /// Every missing message found since the record began.
    pub missing_total: u64,
    pub error: Option<String>,
}

pub(crate) struct Auditor {
    pub client: Client,
    /// Its own connection to the store; locked only between requests to the
    /// homeserver, never across one.
    pub store: std::sync::Mutex<Store>,
    pub owner: OwnedUserId,
    pub me: OwnedUserId,
    pub rooms_file: std::path::PathBuf,
    /// The rooms shared between agents, which are checked as the others
    /// are, for the owner's messages alone.
    pub shared_file: std::path::PathBuf,
    pub page: u32,
    pub pages: u32,
    pub every_secs: u64,
    pub stuck_after_secs: i64,
    /// Messages older than this, in milliseconds, are not checked: delivery
    /// began recording what it examined then, or the store was recovered.
    pub since_ms: i64,
}

impl Auditor {
    fn db(&self) -> std::sync::MutexGuard<'_, Store> {
        self.store.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// Runs one check. Errors are recorded in the report, not returned, so
    /// that a failing check is still written down.
    pub async fn check(&self) -> Report {
        let mut report = Report {
            checked_at_ms: now_ms(),
            every_secs: self.every_secs,
            stuck_after_secs: self.stuck_after_secs,
            ..Default::default()
        };
        let mut granted: Vec<String> = std::fs::read_to_string(&self.rooms_file)
            .unwrap_or_default()
            .lines()
            .map(|l| l.trim().to_string())
            .filter(|l| !l.is_empty() && !l.starts_with('#'))
            .collect();
        for room in crate::shared::Shared::read(&self.shared_file)
            .unwrap_or_default()
            .rooms()
        {
            if !granted.iter().any(|g| g == room.as_str()) {
                granted.push(room.to_string());
            }
        }
        for room in granted {
            let Ok(room_id) = RoomId::parse(&room) else {
                continue;
            };
            if self
                .client
                .get_room(&room_id)
                .is_none_or(|r| r.state() != RoomState::Joined)
            {
                continue;
            }
            report.rooms += 1;
            if let Err(e) = self.check_room(&room_id, &mut report).await {
                report.error = Some(format!("{room_id}: {e:#}"));
            }
        }
        report.missing_total = self
            .db()
            .get("audit missing total")
            .ok()
            .flatten()
            .and_then(|v| v.parse().ok())
            .unwrap_or(0);
        report
    }

    async fn check_room(&self, room_id: &RoomId, report: &mut Report) -> Result<()> {
        let boundary = self.db().get(&format!("last {room_id}"))?;
        let mut past = false;
        let mut from: Option<String> = None;
        let now = now_ms();
        'pages: for _ in 0..self.pages {
            let mut req = get_message_events::v3::Request::backward(room_id.to_owned());
            req.from = from.clone();
            req.limit = UInt::from(self.page);
            let resp = self.client.send(req).await?;
            for raw in &resp.chunk {
                let field = |name: &str| raw.get_field::<Value>(name).ok().flatten();
                let text = |name: &str| {
                    field(name)
                        .as_ref()
                        .and_then(Value::as_str)
                        .map(str::to_string)
                };
                let (Some(id), Some(kind)) = (text("event_id"), text("type")) else {
                    continue;
                };
                let ts = field("origin_server_ts")
                    .and_then(|v| v.as_i64())
                    .unwrap_or(0);
                let my_join = kind == "m.room.member"
                    && text("state_key").as_deref() == Some(self.me.as_str())
                    && field("content").is_some_and(|c| c["membership"] == "join");
                if my_join || ts < self.since_ms {
                    break 'pages;
                }
                if boundary.as_deref() == Some(id.as_str()) {
                    past = true;
                }
                let from_owner = text("sender").as_deref() == Some(self.owner.as_str())
                    && (kind == "m.room.encrypted" || kind == "m.room.message");
                if !from_owner {
                    continue;
                }
                let waited_secs = (now - ts) / 1000;
                let found = Found {
                    room: room_id.to_string(),
                    event_id: id.clone(),
                    waited_secs,
                };
                if !past {
                    if waited_secs > self.stuck_after_secs {
                        report.stuck.push(found);
                    }
                } else {
                    let db = self.db();
                    if db.outcome(&id)?.is_none() && !db.is_held(&id)? {
                        db.hold(room_id.as_str(), &id, MISSING, now / 1000)?;
                        let total: u64 = db
                            .get("audit missing total")?
                            .and_then(|v| v.parse().ok())
                            .unwrap_or(0);
                        db.set("audit missing total", &(total + 1).to_string())?;
                        report.missing.push(found);
                    }
                }
            }
            match resp.end {
                Some(end) if !resp.chunk.is_empty() => from = Some(end),
                _ => break,
            }
        }
        Ok(())
    }
}

/// Writes the report beside the store, whole or not at all.
pub(crate) fn write(dir: &Path, report: &Report) -> Result<()> {
    let tmp = dir.join("audit.json.new");
    std::fs::write(&tmp, serde_json::to_vec_pretty(report)?)?;
    std::fs::rename(tmp, dir.join("audit.json"))?;
    Ok(())
}

fn now_ms() -> i64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_millis() as i64)
        .unwrap_or(0)
}
