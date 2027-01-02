//! The Matrix side of the key holder: paging through granted rooms from
//! their marks, deciding what to deliver, hold or refuse, and sending. It is
//! the backend of the protocol session (src/protocol.rs).

use crate::shared::{self, Peer, Shared};
use crate::{CONFIRMED, Config, audit, files, log, now, program_name, watch};
use anyhow::Result;
use keyholder::protocol::{
    Backend, Closed, FileRef, FromKeyholder, Identity, Message, SendFileRequest, SendOutcome,
    SendRequest, Session, StatusInfo,
};
use keyholder::store::{Held, Mark, Notice as StoredNotice, Replay, Store};
use matrix_sdk::{
    Client, Room, RoomMemberships, RoomState,
    attachment::AttachmentConfig,
    deserialized_responses::{
        AlgorithmInfo, DeviceLinkProblem, EncryptionInfo, TimelineEvent, TimelineEventKind,
        VerificationLevel, VerificationState,
    },
    encryption::identities::UserIdentity,
    ruma::{
        OwnedEventId, OwnedRoomId, OwnedTransactionId, OwnedUserId, RoomId, UInt, UserId,
        api::{
            client::{
                message::get_message_events, room::get_room_event, state::get_state_event_for_key,
            },
            error::ErrorKind,
        },
        events::{
            AnyTimelineEvent, StateEventType,
            poll::{
                unstable_end::UnstablePollEndEventContent,
                unstable_start::{
                    NewUnstablePollStartEventContent, UnstablePollAnswer, UnstablePollAnswers,
                    UnstablePollStartContentBlock,
                },
            },
            room::message::{
                ReplacementMetadata, RoomMessageEventContent, TextMessageEventContent,
            },
        },
        serde::Raw,
    },
};
use serde_json::{Value, json};
use std::collections::HashMap;
use tokio::io::AsyncWrite;

pub(crate) enum Verdict {
    Deliver {
        device: String,
        content: Value,
        ts: i64,
        /// The message's file, once fetched and checked.
        file: Option<FileRef>,
        /// The choices, when the message is a vote in a poll.
        vote: Option<Vec<String>>,
    },
    /// A message from another of the owner's agents, in a room shared
    /// between agents.
    DeliverPeer {
        peer: OwnedUserId,
        device: String,
        content: Value,
        ts: i64,
    },
    /// The owner is no longer a joined member of a room shared between
    /// agents.
    OwnerLeft,
    Hold(String),
    Refuse(String),
    Skip(String),
}

/// What a send finds when its checks pass: it was sent before, or the room
/// to send to.
enum Ready {
    Done(String),
    Room(Room),
}

/// What is delivered of a message, beyond the event itself.
struct Delivery {
    device: String,
    content: Value,
    ts: i64,
    waiting: u64,
    file: Option<FileRef>,
    vote: Option<Vec<String>>,
    /// The agent that sent it, if it is not the owner's.
    peer: Option<OwnedUserId>,
}

pub(crate) struct Holder {
    pub cfg: Config,
    pub client: Client,
    pub store: Store,
    pub owner: OwnedUserId,
    pub me: OwnedUserId,
    /// Whether the last request to the homeserver for new events succeeded.
    pub synced: bool,
    /// When the store was last recovered, in milliseconds; 0 if never.
    pub recovered_at_ms: i64,
    /// The encryption session of each held message, by event id, for
    /// earlier_first. A message whose file cannot be fetched is not here:
    /// it holds up no other. Nothing is kept on disk, since every held
    /// message is tried again when a bridge connects.
    pub held_in: HashMap<String, String>,
    /// When each agent's identity was last asked of the homeserver because
    /// it was not the one recorded, so that it is not asked at every turn.
    pub peers_asked: HashMap<String, i64>,
}

impl Backend for Holder {
    fn identity(&self) -> Identity {
        Identity {
            user_id: self.me.to_string(),
            device_id: self
                .client
                .device_id()
                .map(|d| d.to_string())
                .unwrap_or_default(),
            owner: self.owner.to_string(),
        }
    }

    async fn send(&mut self, r: SendRequest) -> SendOutcome {
        match self.try_send(&r).await {
            Ok(event_id) => SendOutcome::Sent { event_id },
            Err((reason, retry)) => {
                log(format!("send {} failed: {reason}", r.request));
                SendOutcome::Failed { reason, retry }
            }
        }
    }

    async fn send_file(&mut self, r: SendFileRequest) -> SendOutcome {
        match self.try_send_file(&r).await {
            Ok(event_id) => SendOutcome::Sent { event_id },
            Err((reason, retry)) => {
                log(format!("send_file {} failed: {reason}", r.request));
                SendOutcome::Failed { reason, retry }
            }
        }
    }

    async fn status(&mut self) -> StatusInfo {
        let joined: Vec<String> = self
            .granted()
            .into_iter()
            .filter(|r| {
                self.client
                    .get_room(r)
                    .is_some_and(|room| room.state() == RoomState::Joined)
            })
            .map(|r| r.to_string())
            .collect();
        StatusInfo {
            synced: self.synced,
            rooms: joined,
            held: self.store.held().map(|h| h.len() as u64).unwrap_or(0),
        }
    }
}

impl Holder {
    /// The granted rooms, from the lists only the root service writes: the
    /// agent's own rooms, none if their list cannot be read, and the rooms
    /// it shares with other agents, none if theirs cannot. Neither list's
    /// failure takes the other's rooms away.
    pub fn granted(&self) -> Vec<OwnedRoomId> {
        let mut rooms = self.own_rooms().unwrap_or_default();
        for room in self.shared().rooms() {
            if !rooms.contains(room) {
                rooms.push(room.clone());
            }
        }
        rooms
    }

    /// The agent's own rooms, with its owner.
    fn own_rooms(&self) -> std::io::Result<Vec<OwnedRoomId>> {
        Ok(std::fs::read_to_string(&self.cfg.rooms_file)?
            .lines()
            .map(str::trim)
            .filter(|l| !l.is_empty() && !l.starts_with('#'))
            .filter_map(|l| RoomId::parse(l).ok())
            .collect())
    }

    /// The granted rooms, or an error if either list cannot be read: a list
    /// that cannot be read says nothing of what was revoked.
    fn granted_list(&self) -> std::io::Result<Vec<OwnedRoomId>> {
        let mut rooms = self.own_rooms()?;
        for room in Shared::read(&self.cfg.shared_file)?.rooms() {
            if !rooms.contains(room) {
                rooms.push(room.clone());
            }
        }
        Ok(rooms)
    }

    /// The rooms shared between agents, from the list only the root service
    /// writes; none if it cannot be read.
    pub fn shared(&self) -> Shared {
        Shared::read(&self.cfg.shared_file).unwrap_or_default()
    }

    /// The agents that share a room with this one, if the room is shared.
    fn peers(&self, room: &RoomId) -> Option<Vec<Peer>> {
        self.shared().peers(room).map(<[Peer]>::to_vec)
    }

    /// Joins granted rooms the owner has invited the agent to, and no other
    ///.
    ///
    /// The owner's invitations to rooms that are not granted are written
    /// down for the terminal (invited.json), so that the owner can grant
    /// one there without looking for the room's id.
    pub async fn join_granted(&self) {
        let granted = self.granted();
        let mut waiting: Vec<Value> = Vec::new();
        for room in self.client.invited_rooms() {
            if !granted.iter().any(|g| g == room.room_id()) {
                if waiting.len() < MAX_INVITED
                    && let Ok(invite) = room.invite_details().await
                    && invite.inviter_id == self.owner
                {
                    let name: String = room.name().unwrap_or_default().chars().take(200).collect();
                    waiting.push(json!({"room": room.room_id(), "name": name}));
                }
                continue;
            }
            match room.invite_details().await {
                Ok(invite) if invite.inviter_id == self.owner => {
                    if let Err(e) = room.join().await {
                        log(format!("joining {}: {e}", room.room_id()));
                    }
                }
                Ok(invite) => log(format!(
                    "not joining {}: invited by {}, not the owner",
                    room.room_id(),
                    invite.inviter_id
                )),
                Err(e) => log(format!("reading the invitation to {}: {e}", room.room_id())),
            }
        }
        waiting.sort_by(|a, b| a["room"].as_str().cmp(&b["room"].as_str()));
        if let Err(e) = self.set_invited(&waiting) {
            log(format!("recording the owner's invitations: {e}"));
        }
    }

    /// Writes the owner's invitations that wait for a grant where the root
    /// service reads them, whole or not at all, and only when they change.
    fn set_invited(&self, waiting: &[Value]) -> Result<()> {
        let path = self.cfg.state_dir.join("invited.json");
        let text = serde_json::to_string_pretty(waiting)?;
        let old = std::fs::read_to_string(&path).ok();
        if old.as_deref() == Some(&text) || (old.is_none() && waiting.is_empty()) {
            return Ok(());
        }
        let tmp = path.with_extension("new");
        std::fs::write(&tmp, text)?;
        std::fs::rename(&tmp, &path)?;
        Ok(())
    }

    /// Delivers everything after the room's mark, page by page, moving the
    /// mark only after each event is handled.
    pub async fn catch_up<W: AsyncWrite + Unpin>(
        &mut self,
        room_id: &RoomId,
        session: &mut Session<W>,
    ) -> Result<()> {
        let Some(room) = self.client.get_room(room_id) else {
            return Ok(());
        };
        if room.state() != RoomState::Joined || self.not_for(room_id, session) {
            return Ok(());
        }
        // The room's baseline is taken at first sight; changes are found
        // when a message is delivered or sent.
        if self.store.get(&format!("baseline {room_id}"))?.is_none() {
            self.room_changed(&room).await?;
        }
        let mut old: Vec<String> = Vec::new();
        loop {
            let mark = match self.store.mark(room_id.as_str())? {
                Some(m) => m,
                None => {
                    let mark = self.first_mark(room_id).await?;
                    self.store.set_mark(room_id.as_str(), &mark)?;
                    continue;
                }
            };
            let mut req = get_message_events::v3::Request::forward(room_id.to_owned());
            req.from = Some(mark.token.clone());
            req.limit = UInt::from(self.cfg.page);
            let resp = self.client.send(req).await?;
            let ids: Vec<Option<OwnedEventId>> = resp
                .chunk
                .iter()
                .map(|r| r.get_field("event_id").ok().flatten())
                .collect();
            let mut skipping = match &mark.last {
                Some(last) => ids.iter().flatten().any(|i| i.as_str() == last),
                None => false,
            };
            let n = resp.chunk.len();
            // How many of the owner's messages in this page come after each
            // event, so that the bridge can tell a backlog from its first
            // message. It is counted before anything is decrypted, so an
            // edit counts as a message.
            let mut behind = vec![0u64; n];
            let mut count = 0;
            for (i, raw) in resp.chunk.iter().enumerate().rev() {
                behind[i] = count;
                let kind = raw.get_field::<String>("type").ok().flatten();
                if raw.get_field::<String>("sender").ok().flatten().as_deref()
                    == Some(self.owner.as_str())
                    && matches!(kind.as_deref(), Some("m.room.message" | "m.room.encrypted"))
                {
                    count += 1;
                }
            }
            // In a room shared between agents most of the owner's messages
            // are for another agent, so their number says nothing of a
            // backlog.
            if self.peers(room_id).is_some() {
                behind.fill(0);
            }
            for ((raw, id), waiting) in resp.chunk.into_iter().zip(ids).zip(behind) {
                let Some(id) = id else { continue };
                if skipping {
                    if Some(id.as_str()) == mark.last.as_deref() {
                        skipping = false;
                    }
                    continue;
                }
                // The homeserver may show an event again under its own id,
                // at any time and with any date. What has been dealt with
                // stays so: an old answer must not answer something new.
                if matches!(
                    self.store.outcome(id.as_str())?.as_deref(),
                    Some("delivered" | "refused" | "lost")
                ) {
                    log(format!("passed over {id}, which was dealt with before"));
                    self.store.set_mark(
                        room_id.as_str(),
                        &Mark {
                            token: mark.token.clone(),
                            last: Some(id.to_string()),
                        },
                    )?;
                    continue;
                }
                let outcome = match self.examine(&room, &raw, &id).await? {
                    Verdict::Deliver {
                        device,
                        content,
                        ts,
                        file,
                        vote,
                    } => {
                        let what = Delivery {
                            device,
                            content,
                            ts,
                            waiting,
                            file,
                            vote,
                            peer: None,
                        };
                        self.earlier_first(room_id, &raw, &id, session).await?;
                        self.deliver(&room, &raw, &id, what, session).await?;
                        "delivered"
                    }
                    Verdict::DeliverPeer {
                        peer,
                        device,
                        content,
                        ts,
                    } => {
                        let what = Delivery {
                            device,
                            content,
                            ts,
                            waiting: 0,
                            file: None,
                            vote: None,
                            peer: Some(peer),
                        };
                        self.earlier_first(room_id, &raw, &id, session).await?;
                        self.deliver(&room, &raw, &id, what, session).await?;
                        "delivered"
                    }
                    Verdict::OwnerLeft => {
                        log(format!(
                            "the owner is no longer a member of {room_id}, by {id}"
                        ));
                        session
                            .deliver_left(self, room_id.as_str(), id.as_str())
                            .await?;
                        "skipped"
                    }
                    Verdict::Hold(reason) => {
                        log(format!("holding {id}: {reason}"));
                        self.store
                            .hold(room_id.as_str(), id.as_str(), &reason, now())?;
                        self.note_held(&raw, &id, &reason);
                        "held"
                    }
                    Verdict::Refuse(reason) if reason == BEFORE_RECOVERY => {
                        // Often many at once: one notice for all, below.
                        log(format!("refused {id} in {room_id}: {reason}"));
                        self.remember(&raw, &id)?;
                        old.push(id.to_string());
                        "refused"
                    }
                    Verdict::Refuse(reason) => {
                        self.refuse(room_id, &raw, &id, &reason, session).await?;
                        "refused"
                    }
                    Verdict::Skip(reason) => {
                        log(format!("skipped {id}: {reason}"));
                        "skipped"
                    }
                };
                // The self-check's record (audit.rs): what became of each
                // message from the owner, as delivery saw it, and the last
                // event examined. An event that reached delivery as some
                // other type is not recorded, so the check finds it missing.
                let kind = raw.get_field::<String>("type").ok().flatten();
                if raw.get_field::<String>("sender").ok().flatten().as_deref()
                    == Some(self.owner.as_str())
                    && matches!(kind.as_deref(), Some("m.room.message" | "m.room.encrypted"))
                {
                    self.store
                        .set_examined(room_id.as_str(), id.as_str(), outcome, now())?;
                }
                self.store.set(&format!("last {room_id}"), id.as_str())?;
                self.store.set_mark(
                    room_id.as_str(),
                    &Mark {
                        token: mark.token.clone(),
                        last: Some(id.to_string()),
                    },
                )?;
            }
            match resp.end {
                Some(end) if n > 0 => self.store.set_mark(
                    room_id.as_str(),
                    &Mark {
                        token: end,
                        last: None,
                    },
                )?,
                _ => break,
            }
        }
        if let Some(newest) = old.last() {
            let reason = match old.len() {
                1 => BEFORE_RECOVERY.to_string(),
                n => format!("{BEFORE_RECOVERY}, as were the {} before it", n - 1),
            };
            self.tell("refused", room_id.as_str(), newest, &reason, None, session)
                .await?;
        }
        Ok(())
    }

    /// Whether a room is one that this bridge is given nothing of: a room
    /// shared between agents, when the bridge has not said that it handles
    /// such rooms. It would take every message there for one to its own
    /// agent from the owner. The room waits, with its mark where it is.
    fn not_for<W: AsyncWrite + Unpin>(&self, room: &RoomId, session: &Session<W>) -> bool {
        !session.shared() && self.peers(room).is_some()
    }

    /// Where delivery starts in a newly granted room: just after the agent's
    /// own join, so that nothing sent after the join is missed even if the
    /// key holder stops before it first records a mark. Paging back uses the
    /// same page size as paging forward, so the join is in the first forward
    /// page from the token returned.
    async fn first_mark(&self, room_id: &RoomId) -> Result<Mark> {
        let mut from: Option<String> = None;
        let mut now: Option<String> = None;
        for _ in 0..100 {
            let mut req = get_message_events::v3::Request::backward(room_id.to_owned());
            req.from = from.clone();
            req.limit = UInt::from(self.cfg.page);
            let resp = self.client.send(req).await?;
            now.get_or_insert_with(|| resp.start.clone());
            for raw in &resp.chunk {
                let field = |name: &str| raw.get_field::<Value>(name).ok().flatten();
                let joined = field("type").as_ref().and_then(Value::as_str)
                    == Some("m.room.member")
                    && field("state_key").as_ref().and_then(Value::as_str)
                        == Some(self.me.as_str())
                    && field("content").is_some_and(|c| c["membership"] == "join");
                if joined
                    && let (Some(end), Some(id)) = (&resp.end, raw.get_field::<String>("event_id")?)
                {
                    return Ok(Mark {
                        token: end.clone(),
                        last: Some(id),
                    });
                }
            }
            match resp.end {
                Some(end) if !resp.chunk.is_empty() => from = Some(end),
                _ => break,
            }
        }
        log(format!("no join found in {room_id}; delivering from now"));
        Ok(Mark {
            token: now.unwrap_or_default(),
            last: None,
        })
    }

    /// Decides what to do with one event from the room's history. Reasons
    /// are logged; message text never is.
    ///
    /// Another agent's message is looked at only in a room that the root
    /// service lists as shared between agents, and then only from an agent
    /// it lists for that room. Everywhere else, and for the owner's own
    /// messages in every room, all is as it was before there were such
    /// rooms.
    async fn examine(
        &self,
        room: &Room,
        raw: &Raw<AnyTimelineEvent>,
        id: &OwnedEventId,
    ) -> Result<Verdict> {
        let sender: Option<OwnedUserId> = raw.get_field("sender")?;
        let kind: Option<String> = raw.get_field("type")?;
        let is_message = matches!(kind.as_deref(), Some("m.room.message" | "m.room.encrypted"));
        let peers = self.peers(room.room_id());
        // Whoever made the change, and whatever else it says: the owner has
        // left, was removed, or was never more than invited.
        if peers.is_some()
            && kind.as_deref() == Some("m.room.member")
            && raw.get_field::<String>("state_key")?.as_deref() == Some(self.owner.as_str())
            && raw
                .get_field::<Value>("content")?
                .is_none_or(|c| c["membership"] != "join")
        {
            return Ok(Verdict::OwnerLeft);
        }
        if sender.as_ref() == Some(&self.me) {
            return Ok(if is_message {
                Verdict::Skip("the agent's own message".into())
            } else {
                Verdict::Skip(String::new())
            });
        }
        // The owner is the owner, whatever the list says of that account.
        if let (Some(peers), Some(sender)) = (&peers, &sender)
            && sender != &self.owner
            && let Some(peer) = shared::find(peers, sender)
        {
            return self.examine_peer(room, raw, kind.as_deref(), peer).await;
        }
        if sender.as_ref() != Some(&self.owner) {
            return Ok(if is_message {
                Verdict::Skip(format!(
                    "from {}, not the owner",
                    sender.map(|s| s.to_string()).unwrap_or_default()
                ))
            } else {
                Verdict::Skip(String::new())
            });
        }
        match kind.as_deref() {
            Some("m.room.encrypted") => {}
            Some("m.room.message") => {
                // Element sends its request to verify unencrypted; it carries
                // no instruction, and the verify command handles it.
                let msgtype: Option<String> = raw
                    .get_field::<Value>("content")?
                    .and_then(|c| c["msgtype"].as_str().map(str::to_string));
                if msgtype.as_deref() == Some("m.key.verification.request") {
                    return Ok(Verdict::Skip(
                        "a verification request, handled by the verify command".into(),
                    ));
                }
                return Ok(Verdict::Refuse("the message was not encrypted".into()));
            }
            _ => return Ok(Verdict::Skip(String::new())),
        }
        // What was sent before a recovery may have been carried out before
        // the store was lost, and nothing here remembers. So it is refused,
        // whichever way its key has come, and without waiting for the key:
        // the old keys come from the backup one after another, and each
        // message would be refused by itself, with a notice of its own.
        let sent: i64 = raw.get_field("origin_server_ts")?.unwrap_or(0);
        if sent < self.recovered_at_ms {
            return Ok(Verdict::Refuse(BEFORE_RECOVERY.into()));
        }
        let ev: TimelineEvent = room.decrypt_event(raw.cast_ref_unchecked(), None).await?;
        let verdict = self.judge(&ev, id).await;
        if matches!(verdict, Verdict::Deliver { .. })
            && let Some(changes) = self.room_changed(room).await?
        {
            return Ok(Verdict::Hold(changed_reason(&changes)));
        }
        // A message that would be delivered and carries a file: the file is
        // fetched and checked first, and the message waits or is refused
        // with it.
        let Verdict::Deliver {
            device,
            mut content,
            ts,
            vote,
            ..
        } = verdict
        else {
            return Ok(verdict);
        };
        if vote.is_some() {
            return Ok(Verdict::Deliver {
                device,
                content,
                ts,
                file: None,
                vote,
            });
        }
        Ok(
            match files::fetch(&self.cfg, &self.client, &mut content, id.as_str()).await? {
                files::Fetched::Hold(reason) => Verdict::Hold(reason),
                files::Fetched::Refuse(reason) => Verdict::Refuse(reason),
                files::Fetched::None => Verdict::Deliver {
                    device,
                    content,
                    ts,
                    file: None,
                    vote: None,
                },
                files::Fetched::File(file) => Verdict::Deliver {
                    device,
                    content,
                    ts,
                    file: Some(file),
                    vote: None,
                },
            },
        )
    }

    /// Decides what to do with a message from another of the owner's
    /// agents, in a room shared between agents. It is passed on only if it
    /// is encrypted, comes from a device that the agent's recorded identity
    /// has signed, and the owner is a joined member of the room as it
    /// stands; a file, a vote and every other kind of event are passed
    /// over. Nothing is said in the room of what is passed over.
    async fn examine_peer(
        &self,
        room: &Room,
        raw: &Raw<AnyTimelineEvent>,
        kind: Option<&str>,
        peer: &Peer,
    ) -> Result<Verdict> {
        match kind {
            Some("m.room.encrypted") => {}
            Some("m.room.message") => {
                return Ok(Verdict::Refuse(format!(
                    "the message, in the name of the agent {}, was not encrypted",
                    peer.user
                )));
            }
            _ => return Ok(Verdict::Skip(String::new())),
        }
        let sent: i64 = raw.get_field("origin_server_ts")?.unwrap_or(0);
        if sent < self.recovered_at_ms {
            return Ok(Verdict::Skip(format!(
                "from the agent {}, before this agent was recovered or made again",
                peer.user
            )));
        }
        let ev: TimelineEvent = room.decrypt_event(raw.cast_ref_unchecked(), None).await?;
        let verdict = self.judge_peer(&ev, peer).await;
        if !matches!(verdict, Verdict::DeliverPeer { .. }) {
            return Ok(verdict);
        }
        if let Some(changes) = self.room_changed(room).await? {
            return Ok(Verdict::Hold(changed_reason(&changes)));
        }
        if !self.owner_joined(room.room_id()).await? {
            return Ok(Verdict::Hold(OWNER_AWAY.into()));
        }
        Ok(verdict)
    }

    /// Whether the owner is a joined member of a room as the homeserver has
    /// it now. An owner who is only invited, or has left, is not.
    async fn owner_joined(&self, room: &RoomId) -> Result<bool> {
        let req = get_state_event_for_key::v3::Request::new(
            room.to_owned(),
            StateEventType::RoomMember,
            self.owner.to_string(),
        );
        match self.client.send(req).await {
            Ok(resp) => {
                let content: Value = serde_json::from_str(resp.event_or_content.get())?;
                Ok(content["membership"] == "join")
            }
            Err(e) if e.client_api_error_kind() == Some(&ErrorKind::NotFound) => Ok(false),
            Err(e) => Err(e.into()),
        }
    }

    /// Whether an agent's identity, as the homeserver shows it, is the one
    /// the root service recorded for it and this agent has signed.
    async fn peer_identity(&self, peer: &Peer) -> Result<bool> {
        let identity = self
            .client
            .encryption()
            .get_user_identity(&peer.user)
            .await?;
        Ok(identity.is_some_and(|i| i.is_verified() && master(&i).as_deref() == Some(&peer.key)))
    }

    /// Takes the identity of each agent that shares a room with this one,
    /// as the root service recorded it on this machine: the identity that
    /// the homeserver shows is signed if it has that very key, and is
    /// otherwise left unsigned, so that nothing of that agent's is passed on
    /// and nothing is sent where it could read. It is the way the owner's
    /// identity is taken from another agent (settle_identity).
    pub async fn settle_peers(&mut self) -> Result<()> {
        let encryption = self.client.encryption();
        for peer in self.shared().all_peers() {
            let mut identity = encryption.get_user_identity(&peer.user).await?;
            let right = |i: &Option<UserIdentity>| {
                i.as_ref()
                    .is_some_and(|i| master(i).as_deref() == Some(&peer.key))
            };
            if !right(&identity) {
                // Once signed, an account whose identity is then replaced
                // has every send refused by the library, in every room that
                // the account is in, this agent's own rooms among them. The
                // mark is taken back, as if this agent had never signed it:
                // the shared rooms are guarded by the listed key (ready).
                if let Some(i) = &identity
                    && i.has_verification_violation()
                {
                    i.withdraw_verification().await?;
                }
                // The copy here may be an old one. The homeserver is asked,
                // but not at every turn.
                let asked = self.peers_asked.get(peer.user.as_str()).copied();
                if asked.is_some_and(|t| now() - t < 60) {
                    continue;
                }
                self.peers_asked.insert(peer.user.to_string(), now());
                identity = encryption.request_user_identity(&peer.user).await?;
                if !right(&identity) {
                    log(format!(
                        "the identity of the agent {} is not the one recorded on this machine; \
                         nothing of its is passed on",
                        peer.user
                    ));
                    continue;
                }
            }
            let Some(mut identity) = identity else {
                continue;
            };
            if identity.is_verified() {
                continue;
            }
            if identity.has_verification_violation() {
                identity.withdraw_verification().await?;
            }
            identity.verify().await?;
            // The signature counts once the homeserver shows it.
            for _ in 0..20 {
                if let Some(now) = encryption.request_user_identity(&peer.user).await? {
                    identity = now;
                }
                if identity.is_verified() {
                    log(format!(
                        "took the identity of the agent {}, which is recorded on this machine",
                        peer.user
                    ));
                    break;
                }
                tokio::time::sleep(std::time::Duration::from_millis(500)).await;
            }
        }
        Ok(())
    }

    /// Compares a room with its baseline (watch.rs). The first sight of a
    /// room sets its baseline; a change the owner accepted replaces it.
    /// Returns how the room changed, if it did and the change is not
    /// accepted.
    ///
    /// In a room shared between agents, the agents that the root service
    /// lists for it are expected there, and are not counted among its
    /// members: the owner named them at the terminal. Anyone else is, and
    /// the first sight of such a room takes as its baseline the room with
    /// the owner alone, so that whoever else is there already counts as a
    /// change for the owner to accept.
    pub async fn room_changed(&self, room: &Room) -> Result<Option<String>> {
        let peers = self.peers(room.room_id());
        let expected: Vec<OwnedUserId> = peers.iter().flatten().map(|p| p.user.clone()).collect();
        let snap = watch::snapshot(&self.client, room.room_id(), &self.me, &expected).await?;
        let text = serde_json::to_string(&snap)?;
        let key = format!("baseline {}", room.room_id());
        let Some(base) = self.store.get(&key)? else {
            if peers.is_none() {
                self.store.set(&key, &text)?;
                return Ok(None);
            }
            let mut alone = snap.clone();
            alone["members"] = json!([self.owner.as_str()]);
            let alone = serde_json::to_string(&alone)?;
            self.store.set(&key, &alone)?;
            if alone == text {
                return Ok(None);
            }
            let digest = watch::digest(&text);
            let changes = watch::describe(&serde_json::from_str(&alone)?, &snap);
            self.set_suspended(room.room_id(), Some((&changes, &digest)))?;
            return Ok(Some(changes));
        };
        // An agent that is listed now may be in a baseline from before, as
        // when the owner accepted it there first and shared the room with it
        // later. Nobody has come or gone.
        let mut old: Value = serde_json::from_str(&base)?;
        if let Some(members) = old["members"].as_array_mut() {
            members.retain(|m| !expected.iter().any(|e| m == e.as_str()));
        }
        if old == snap {
            self.set_suspended(room.room_id(), None)?;
            return Ok(None);
        }
        // A baseline written before the creators were recorded is replaced
        // once, quietly; it was taken from the same room.
        if old.get("creators").is_none() {
            self.store.set(&key, &text)?;
            log(format!(
                "brought the baseline of {} up to date",
                room.room_id()
            ));
            return Ok(None);
        }
        let digest = watch::digest(&text);
        if watch::accepted(&self.cfg.accepted_file, room.room_id().as_str()).contains(&digest) {
            self.store.set(&key, &text)?;
            log(format!(
                "the owner accepted the change to {}",
                room.room_id()
            ));
            self.set_suspended(room.room_id(), None)?;
            return Ok(None);
        }
        let changes = watch::describe(&old, &snap);
        self.set_suspended(room.room_id(), Some((&changes, &digest)))?;
        Ok(Some(changes))
    }

    /// Leaves a file for the root service while the owner's identity is not
    /// the one confirmed: nothing can be said of it in the room, since what
    /// is said there could be read by whoever made the new one.
    fn mark_identity(&self, changed: bool) {
        let path = self.cfg.state_dir.join("identity-changed");
        if changed == path.exists() {
            return;
        }
        let r = if changed {
            log("the owner's identity is not the one confirmed by emoji; sending nothing");
            std::fs::write(&path, "")
        } else {
            std::fs::remove_file(&path)
        };
        if let Err(e) = r {
            log(format!("{}: {e}", path.display()));
        }
    }

    /// Notices whether the owner's identity is the one confirmed, and takes
    /// a new one that another agent on this machine has confirmed. The owner
    /// compared emoji with that agent, and the root service brought its
    /// public key here, where nothing in a box can write. So the identity
    /// that the homeserver shows is accepted if it has that very key, and
    /// otherwise waits for a comparison of its own.
    pub async fn settle_identity(&self) -> Result<()> {
        let encryption = self.client.encryption();
        let Some(mut identity) = encryption.get_user_identity(&self.owner).await? else {
            return Ok(());
        };
        let given = std::fs::read_to_string(&self.cfg.identity_file).unwrap_or_default();
        if !identity.is_verified() && master(&identity).is_some_and(|m| m == given.trim()) {
            if identity.has_verification_violation() {
                identity.withdraw_verification().await?;
            }
            identity.verify().await?;
            // The signature counts once the homeserver shows it.
            for _ in 0..20 {
                if let Some(now) = encryption.request_user_identity(&self.owner).await? {
                    identity = now;
                }
                if identity.is_verified() {
                    log("took the owner's new identity, which another agent here has confirmed");
                    break;
                }
                tokio::time::sleep(std::time::Duration::from_millis(500)).await;
            }
        }
        let verified = identity.is_verified();
        self.mark_identity(!verified);
        if verified {
            confirmed(&self.store, &identity)?;
        }
        Ok(())
    }

    /// Records, in a file the root service reads, the rooms the key holder
    /// has stopped acting on, with how each changed and the digest the
    /// owner may accept.
    fn set_suspended(&self, room: &RoomId, entry: Option<(&str, &str)>) -> Result<()> {
        let path = self.cfg.state_dir.join("suspended.json");
        let mut all: serde_json::Map<String, Value> = std::fs::read_to_string(&path)
            .ok()
            .and_then(|t| serde_json::from_str(&t).ok())
            .unwrap_or_default();
        let new = entry.map(|(c, d)| json!({"changes": c, "digest": d}));
        if all.get(room.as_str()) == new.as_ref() {
            return Ok(());
        }
        match new {
            Some(v) => {
                log(format!(
                    "stopped acting on {room}: {}",
                    v["changes"].as_str().unwrap_or_default()
                ));
                all.insert(room.to_string(), v);
            }
            None => {
                all.remove(room.as_str());
            }
        }
        let tmp = path.with_extension("new");
        std::fs::write(&tmp, serde_json::to_string_pretty(&all)?)?;
        std::fs::rename(&tmp, &path)?;
        Ok(())
    }

    async fn judge(&self, ev: &TimelineEvent, _id: &OwnedEventId) -> Verdict {
        let info = match &ev.kind {
            TimelineEventKind::UnableToDecrypt { utd_info, .. } => {
                return Verdict::Hold(format!("cannot decrypt yet: {:?}", utd_info.reason));
            }
            TimelineEventKind::PlainText { .. } => {
                return Verdict::Refuse("the message was not encrypted".into());
            }
            TimelineEventKind::Decrypted(d) => d.encryption_info.clone(),
        };
        if info.sender != self.owner {
            return Verdict::Refuse("the decrypted sender is not the owner".into());
        }
        let raw = ev.raw();
        // The type, like the content, is inside the encryption. Of a vote,
        // only the link to its poll is outside, and it is never read: the
        // choice's id says which request it answers.
        let kind = raw.get_field::<String>("type").ok().flatten();
        let vote = match kind.as_deref() {
            Some("m.room.message") => None,
            Some(t @ ("org.matrix.msc3381.poll.response" | "m.poll.response")) => {
                let content = raw
                    .get_field::<Value>("content")
                    .ok()
                    .flatten()
                    .unwrap_or(Value::Null);
                match choices(t, &content) {
                    Some(v) if !v.is_empty() => Some(v),
                    _ => return Verdict::Skip("a vote with no choice".into()),
                }
            }
            _ => {
                return Verdict::Skip(format!(
                    "an event of type {}, which is not handled",
                    kind.unwrap_or_default()
                ));
            }
        };
        let msgtype = raw
            .get_field::<Value>("content")
            .ok()
            .flatten()
            .and_then(|c| c["msgtype"].as_str().map(str::to_string));
        if msgtype.as_deref() == Some("m.key.verification.request") {
            return Verdict::Skip("a verification request, handled by the verify command".into());
        }
        let ts: i64 = raw
            .get_field("origin_server_ts")
            .ok()
            .flatten()
            .unwrap_or(0);
        let deliver = || Verdict::Deliver {
            device: info
                .sender_device
                .as_ref()
                .map(|d| d.to_string())
                .unwrap_or_default(),
            content: raw
                .get_field("content")
                .ok()
                .flatten()
                .unwrap_or(Value::Null),
            ts,
            file: None,
            vote: vote.clone(),
        };
        // The library fixes how far it trusts a sender when the room key
        // arrives, and never lowers it: after the owner resets their
        // identity, a device trusted before keeps its old room keys. So trust
        // is checked again with what is known now.
        let changed = "the owner's identity has changed since this device was trusted; \
                       the owner must compare emoji with the agent again";
        match &info.verification_state {
            VerificationState::Verified if self.trusted_now(&info).await => deliver(),
            VerificationState::Verified => Verdict::Hold(changed.into()),
            VerificationState::Unverified(level) => match level {
                VerificationLevel::UnsignedDevice => {
                    Verdict::Hold("the owner's device is not cross-signed yet".into())
                }
                // A room key that came from key backup, or was forwarded,
                // cannot show who sent the message: anyone holding the
                // backup's public key can add keys to it. Such a message is
                // never obeyed. It waits, because the owner's
                // device sends the key itself once it notices the new device.
                VerificationLevel::None(DeviceLinkProblem::InsecureSource) => Verdict::Hold(
                    "its room key has come only from key backup so far; waiting for \
                     the owner's device to send it"
                        .into(),
                ),
                VerificationLevel::None(problem) => {
                    Verdict::Hold(format!("the sending device is not known yet: {problem:?}"))
                }
                // The library records how far it trusts a sender when the
                // room key arrives, and never raises this level later; so a
                // key received before the owner was verified would hold the
                // owner's messages for ever. Check again with what is known
                // now.
                VerificationLevel::UnverifiedIdentity if self.trusted_now(&info).await => deliver(),
                VerificationLevel::UnverifiedIdentity => {
                    Verdict::Hold("the owner's identity is not verified".into())
                }
                VerificationLevel::VerificationViolation if self.trusted_now(&info).await => {
                    deliver()
                }
                VerificationLevel::VerificationViolation => Verdict::Hold(changed.into()),
                VerificationLevel::MismatchedSender => {
                    Verdict::Refuse("the sender does not match".into())
                }
            },
        }
    }

    /// Decides whether a decrypted message is another agent's own. It must
    /// be an ordinary text message: an agent's file, vote or anything else
    /// is passed over, so that nothing of an agent's can ever be taken for
    /// an answer to a request.
    async fn judge_peer(&self, ev: &TimelineEvent, peer: &Peer) -> Verdict {
        let info = match &ev.kind {
            TimelineEventKind::UnableToDecrypt { utd_info, .. } => {
                return Verdict::Hold(format!("cannot decrypt yet: {:?}", utd_info.reason));
            }
            TimelineEventKind::PlainText { .. } => {
                return Verdict::Refuse(format!(
                    "the message, in the name of the agent {}, was not encrypted",
                    peer.user
                ));
            }
            TimelineEventKind::Decrypted(d) => d.encryption_info.clone(),
        };
        if info.sender != peer.user {
            return Verdict::Refuse(format!(
                "the decrypted sender is not the agent {}",
                peer.user
            ));
        }
        let raw = ev.raw();
        let kind = raw.get_field::<String>("type").ok().flatten();
        if kind.as_deref() != Some("m.room.message") {
            return Verdict::Skip(format!(
                "an event of type {} from the agent {}, which is not passed on",
                kind.unwrap_or_default(),
                peer.user
            ));
        }
        let content: Value = raw
            .get_field("content")
            .ok()
            .flatten()
            .unwrap_or(Value::Null);
        if !matches!(content["msgtype"].as_str(), Some("m.text" | "m.notice")) {
            return Verdict::Skip(format!(
                "a message of type {} from the agent {}, which is not passed on",
                content["msgtype"].as_str().unwrap_or_default(),
                peer.user
            ));
        }
        let ts: i64 = raw
            .get_field("origin_server_ts")
            .ok()
            .flatten()
            .unwrap_or(0);
        let not_recorded = || {
            Verdict::Hold(format!(
                "the device that sent it is not one that the identity recorded on this machine \
                 for the agent {} has signed",
                peer.user
            ))
        };
        match &info.verification_state {
            VerificationState::Unverified(VerificationLevel::MismatchedSender) => {
                Verdict::Refuse("the sender does not match".into())
            }
            VerificationState::Unverified(VerificationLevel::UnsignedDevice) => Verdict::Hold(
                format!("the device of the agent {} is not cross-signed", peer.user),
            ),
            // As for the owner: a room key from key backup cannot show who
            // sent the message.
            VerificationState::Unverified(VerificationLevel::None(
                DeviceLinkProblem::InsecureSource,
            )) => Verdict::Hold(format!(
                "its room key has come only from key backup so far; waiting for the device \
                 of the agent {} to send it",
                peer.user
            )),
            VerificationState::Unverified(VerificationLevel::None(problem)) => {
                // Two agents made a moment ago may not know each other's
                // devices yet: the homeserver is asked, and the message tried
                // again when the answer comes.
                if let Err(e) = self
                    .client
                    .encryption()
                    .request_user_identity(&peer.user)
                    .await
                {
                    log(format!("asking for the keys of {}: {e}", peer.user));
                }
                Verdict::Hold(format!(
                    "the device of the agent {} that sent it is not known yet: {problem:?}",
                    peer.user
                ))
            }
            _ if self.peer_trusted_now(&info, peer).await => Verdict::DeliverPeer {
                peer: peer.user.clone(),
                device: info
                    .sender_device
                    .as_ref()
                    .map(|d| d.to_string())
                    .unwrap_or_default(),
                content,
                ts,
            },
            _ => not_recorded(),
        }
    }

    /// Whether the device that sent a message is one that the agent's
    /// identity has signed, that identity is the one the root service
    /// recorded and this agent signed, and the device holds the key that
    /// encrypted the message. The library answers the first two from one
    /// view of its records; the recorded key is compared again besides.
    async fn peer_trusted_now(&self, info: &EncryptionInfo, peer: &Peer) -> bool {
        let Some(device_id) = &info.sender_device else {
            return false;
        };
        let AlgorithmInfo::MegolmV1AesSha2 { curve25519_key, .. } = &info.algorithm_info else {
            return false;
        };
        let Ok(Some(device)) = self
            .client
            .encryption()
            .get_device(&peer.user, device_id)
            .await
        else {
            return false;
        };
        device.is_verified_with_cross_signing()
            && device.curve25519_key().map(|k| k.to_base64()).as_deref()
                == Some(curve25519_key.as_str())
            && self.peer_identity(peer).await.unwrap_or(false)
    }

    /// Whether the device that sent a message is now cross-signed by the
    /// owner, whose identity the agent has verified, and holds the key that
    /// encrypted the message.
    async fn trusted_now(&self, info: &EncryptionInfo) -> bool {
        let Some(device_id) = &info.sender_device else {
            return false;
        };
        let AlgorithmInfo::MegolmV1AesSha2 { curve25519_key, .. } = &info.algorithm_info else {
            return false;
        };
        let Ok(Some(device)) = self
            .client
            .encryption()
            .get_device(&self.owner, device_id)
            .await
        else {
            return false;
        };
        device.is_verified_with_cross_signing()
            && device.curve25519_key().map(|k| k.to_base64()).as_deref()
                == Some(curve25519_key.as_str())
    }

    async fn deliver<W: AsyncWrite + Unpin>(
        &mut self,
        room: &Room,
        raw: &Raw<AnyTimelineEvent>,
        id: &OwnedEventId,
        what: Delivery,
        session: &mut Session<W>,
    ) -> Result<()> {
        // The replay table: a room message is identified by its
        // encryption session and its index in that session, which a hostile
        // server cannot change without breaking decryption.
        let place = place_in_session(raw);
        // A message refused here leaves no file behind: a homeserver that
        // replays a file's message many times must not fill the disk.
        let discard = |file: &Option<FileRef>| {
            if let Some(f) = file {
                let _ = std::fs::remove_file(&f.path);
            }
        };
        let Some((megolm, index)) = place else {
            discard(&what.file);
            return self
                .refuse(
                    room.room_id(),
                    raw,
                    id,
                    "the message has no readable session",
                    session,
                )
                .await;
        };
        if let Replay::Replayed { first_event } =
            self.store.check_replay(&megolm, index, id.as_str())?
        {
            discard(&what.file);
            return self
                .refuse(
                    room.room_id(),
                    raw,
                    id,
                    &format!("replay of {first_event}"),
                    session,
                )
                .await;
        }
        // What another agent's bridge wrote of the exchange is inside the
        // encryption, as the mentions are.
        let exchange = match &what.peer {
            Some(_) => what.content[exchange_key()].as_str().map(str::to_string),
            None => None,
        };
        let msg = Message {
            room: room.room_id().to_string(),
            event_id: id.to_string(),
            sender: match &what.peer {
                Some(peer) => peer.to_string(),
                None => self.owner.to_string(),
            },
            device: what.device,
            trust: "verified".into(),
            ts: what.ts,
            content: what.content,
            waiting: what.waiting,
            file: what.file,
            vote: what.vote,
            peer: what.peer.is_some(),
            shared: self.peers(room.room_id()).is_some(),
            exchange,
        };
        session.deliver(self, msg).await?;
        Ok(())
    }

    async fn refuse<W: AsyncWrite + Unpin>(
        &mut self,
        room: &RoomId,
        raw: &Raw<AnyTimelineEvent>,
        id: &OwnedEventId,
        reason: &str,
        session: &mut Session<W>,
    ) -> Result<()> {
        log(format!("refused {id} in {room}: {reason}"));
        self.remember(raw, id)?;
        let sender = self.not_the_owner(raw);
        self.tell(
            "refused",
            room.as_str(),
            id.as_str(),
            reason,
            sender,
            session,
        )
        .await
    }

    /// Who sent an event, if it was not the owner: another agent, in a room
    /// shared between agents.
    fn not_the_owner(&self, raw: &Raw<AnyTimelineEvent>) -> Option<String> {
        raw.get_field::<String>("sender")
            .ok()
            .flatten()
            .filter(|s| s != self.owner.as_str())
    }

    /// Records a message that will not be delivered in the replay table, as
    /// a delivered one is, so that it is not delivered either when the
    /// homeserver shows it again as another event: the owner has been told
    /// that it was not passed on, and may have sent it again.
    fn remember(&self, raw: &Raw<AnyTimelineEvent>, id: &OwnedEventId) -> Result<()> {
        if let Some((megolm, index)) = place_in_session(raw) {
            self.store.check_replay(&megolm, index, id.as_str())?;
        }
        Ok(())
    }

    /// Tells the owner something of a message, through the bridge. The
    /// notice is kept until the bridge has posted it, and given again at
    /// each connection until then (tell_again).
    async fn tell<W: AsyncWrite + Unpin>(
        &mut self,
        kind: &str,
        room: &str,
        event_id: &str,
        reason: &str,
        sender: Option<String>,
        session: &mut Session<W>,
    ) -> Result<()> {
        let n = StoredNotice {
            kind: kind.into(),
            room: room.into(),
            event_id: event_id.into(),
            reason: reason.into(),
            sender,
        };
        self.store.add_notice(&n)?;
        session.notify(&report(n)).await?;
        Ok(())
    }

    /// Gives the bridge again those of these notices that still hold and
    /// that it has not posted.
    pub async fn tell_again<W: AsyncWrite + Unpin>(
        &mut self,
        untold: Vec<StoredNotice>,
        session: &mut Session<W>,
    ) -> Result<()> {
        let still = self.store.notices()?;
        for n in untold.into_iter().filter(|n| still.contains(n)) {
            session.notify(&report(n)).await?;
        }
        Ok(())
    }

    /// What every send checks first: the request id, that the room is
    /// granted, whether this request was already sent or is too old to send
    /// again safely, and who could read it. That last must be known to be
    /// right, not only not known to be wrong: a check that cannot be made
    /// stops the send, to be tried again.
    async fn ready(&mut self, request: &str, room: &str) -> Result<Ready, (String, bool)> {
        let fail = |reason: &str, retry: bool| Err((reason.to_string(), retry));
        if request.is_empty() || request.len() > 200 {
            return fail("the request id must be 1 to 200 characters", false);
        }
        let Ok(room_id) = RoomId::parse(room) else {
            return fail("not a room id", false);
        };
        if !self.granted().contains(&room_id) {
            return fail("the room is not granted", false);
        }
        let (first_tried, done) = self
            .store
            .send_record(request, room, now())
            .map_err(|e| (format!("the key holder's records: {e}"), true))?;
        if let Some(event_id) = done {
            self.store
                .notice_posted(request)
                .map_err(|e| (format!("the key holder's records: {e}"), true))?;
            return Ok(Ready::Done(event_id));
        }
        if !resend_allowed(first_tried, now(), self.cfg.send_window) {
            return fail("too old to resend safely", false);
        }
        let Some(room) = self.client.get_room(&room_id) else {
            return fail("the agent is not in the room", false);
        };
        match self.room_changed(&room).await {
            Ok(None) => {}
            Ok(Some(changes)) => return fail(&changed_reason(&changes), false),
            Err(e) => return fail(&format!("the room could not be checked: {e}"), true),
        }
        // The library sends in the clear to a room that is not encrypted,
        // and believes the homeserver about that.
        match room.latest_encryption_state().await {
            Ok(state) if state.is_encrypted() => {}
            Ok(_) => {
                return fail(
                    "the room is not encrypted, and nothing is sent in the clear",
                    false,
                );
            }
            Err(e) => {
                return fail(
                    &format!("whether the room is encrypted could not be checked: {e}"),
                    true,
                );
            }
        }
        // The owner's identity as the owner confirmed it by emoji. After a
        // comparison that failed, or was broken off, the library would
        // encrypt to an identity that nobody has confirmed.
        match self
            .client
            .encryption()
            .get_user_identity(&self.owner)
            .await
        {
            Ok(Some(identity)) if identity.is_verified() => self.mark_identity(false),
            Ok(_) => {
                self.mark_identity(true);
                return fail(
                    "the owner's identity is not the one confirmed by emoji; the owner must compare emoji with the agent again",
                    false,
                );
            }
            Err(e) => {
                return fail(
                    &format!("the owner's identity could not be checked: {e}"),
                    true,
                );
            }
        }
        // In a room shared between agents, nothing is said without the
        // owner there to read it, nor where an account that is not the
        // agent the root service recorded could read it.
        if let Some(peers) = self.peers(&room_id) {
            match self.owner_joined(&room_id).await {
                Ok(true) => {}
                Ok(false) => return fail(OWNER_AWAY, false),
                Err(e) => {
                    return fail(
                        &format!("whether the owner is in the room could not be checked: {e}"),
                        true,
                    );
                }
            }
            let members = match room.members(RoomMemberships::ACTIVE).await {
                Ok(m) => m,
                Err(e) => {
                    return fail(
                        &format!("the room's members could not be checked: {e}"),
                        true,
                    );
                }
            };
            for peer in peers
                .iter()
                .filter(|p| members.iter().any(|m| m.user_id() == p.user))
            {
                // The list may have named this agent a moment ago.
                if !self.peer_identity(peer).await.unwrap_or(false)
                    && let Err(e) = self.settle_peers().await
                {
                    log(format!("looking at the other agents' identities: {e}"));
                }
                match self.peer_identity(peer).await {
                    Ok(true) => {}
                    Ok(false) => {
                        return fail(
                            &format!(
                                "the identity of the agent {} is not the one recorded on this \
                                 machine, and nothing is sent where it could read",
                                peer.user
                            ),
                            true,
                        );
                    }
                    Err(e) => {
                        return fail(
                            &format!(
                                "the identity of the agent {} could not be checked: {e}",
                                peer.user
                            ),
                            true,
                        );
                    }
                }
            }
        }
        Ok(Ready::Room(room))
    }

    /// Posts a file the bridge has left in the key holder's folder for
    /// files to send: encrypted and uploaded as the room requires, once for
    /// a request, and only to a granted room. The file is named by one
    /// name in that folder, never by a path, and is removed once sent.
    async fn try_send_file(&mut self, r: &SendFileRequest) -> Result<String, (String, bool)> {
        let fail = |reason: &str, retry: bool| Err((reason.to_string(), retry));
        let room = match self.ready(&r.request, &r.room).await? {
            Ready::Done(event_id) => return Ok(event_id),
            Ready::Room(room) => room,
        };
        let Some(dir) = &self.cfg.send_dir else {
            return fail("this key holder sends no files", false);
        };
        if r.file.is_empty() || r.file.starts_with('.') || r.file.contains(['/', '\\', '\0']) {
            return fail("the file is not named by one plain name", false);
        }
        let path = dir.join(&r.file);
        let regular = std::fs::symlink_metadata(&path).is_ok_and(|m| m.is_file());
        if !regular {
            return fail("there is no such file to send", false);
        }
        let data = match std::fs::read(&path) {
            Ok(d) if d.len() as u64 > self.cfg.max_file => {
                return fail("the file is larger than the limit", false);
            }
            Ok(d) => d,
            Err(e) => return fail(&format!("reading the file: {e}"), true),
        };
        let mime = match r.mimetype.as_deref().map(str::parse) {
            Some(Ok(m)) => m,
            _ => "application/octet-stream"
                .parse()
                .expect("a well-formed type"),
        };
        let mut config =
            AttachmentConfig::new().txn_id(OwnedTransactionId::from(r.request.as_str()));
        if let Some(caption) = r.caption.as_deref().filter(|c| !c.trim().is_empty()) {
            config = config.caption(Some(TextMessageEventContent::plain(caption)));
        }
        match room.send_attachment(&r.name, &mime, data, config).await {
            Ok(resp) => {
                let event_id = resp.event_id.to_string();
                self.store
                    .send_done(&r.request, &event_id)
                    .map_err(|e| (format!("the key holder's records: {e}"), true))?;
                let _ = std::fs::remove_file(&path);
                Ok(event_id)
            }
            Err(e) => fail(&format!("the homeserver did not take it: {e}"), true),
        }
    }

    /// Sends a message, a poll or a poll's end. The request id becomes the
    /// transaction id, so a retried send posts once; a request older than
    /// the homeserver keeps transaction ids is never resent.
    async fn try_send(&mut self, r: &SendRequest) -> Result<String, (String, bool)> {
        let fail = |reason: &str, retry: bool| Err((reason.to_string(), retry));
        let room = match self.ready(&r.request, &r.room).await? {
            Ready::Done(event_id) => return Ok(event_id),
            Ready::Room(room) => room,
        };
        let txn = OwnedTransactionId::from(r.request.as_str());
        let sent = if let Some((question, answers)) = &r.poll {
            let answers: Vec<UnstablePollAnswer> = answers
                .iter()
                .map(|a| UnstablePollAnswer::new(&a.id, &a.text))
                .collect();
            let mut ids: Vec<&str> = answers.iter().map(|a| a.id.as_str()).collect();
            ids.sort_unstable();
            ids.dedup();
            if question.trim().is_empty()
                || ids.len() != answers.len()
                || ids.iter().any(|id| id.is_empty())
            {
                return fail(
                    "a poll needs a question and choices with different ids",
                    false,
                );
            }
            let Ok(answers) = UnstablePollAnswers::try_from(answers) else {
                return fail("a poll has 1 to 20 choices", false);
            };
            let content = NewUnstablePollStartEventContent::plain_text(
                &r.body,
                UnstablePollStartContentBlock::new(question, answers),
            );
            room.send(content).with_transaction_id(txn).await
        } else if let Some(poll) = &r.ends {
            let Ok(poll) = OwnedEventId::try_from(poll.as_str()) else {
                return fail("poll is not an event id", false);
            };
            room.send(UnstablePollEndEventContent::new(&r.body, poll))
                .with_transaction_id(txn)
                .await
        } else if !r.mentions.is_empty() || r.exchange.is_some() {
            // A message to other agents, in a room shared between agents.
            // The mentions are the bridge's, never read from the text, and
            // each must name an agent that shares the room.
            let Some(peers) = self.peers(room.room_id()) else {
                return fail(
                    "the room is not one shared between agents, so no agent is addressed there",
                    false,
                );
            };
            if r.html.is_some() || r.replaces.is_some() {
                return fail(
                    "a message to another agent is plain text, and not an edit",
                    false,
                );
            }
            let mut to: Vec<OwnedUserId> = Vec::new();
            for m in &r.mentions {
                match UserId::parse(m.as_str()) {
                    Ok(user) if shared::find(&peers, &user).is_some() => to.push(user),
                    _ => {
                        return fail(&format!("{m} is not an agent that shares this room"), false);
                    }
                }
            }
            // An agent reads from its own joining on, so a message sent before
            // that would never reach it.
            let joined = match room.members(RoomMemberships::JOIN).await {
                Ok(m) => m,
                Err(e) => {
                    return fail(
                        &format!("the room's members could not be checked: {e}"),
                        true,
                    );
                }
            };
            if let Some(away) = to
                .iter()
                .find(|u| !joined.iter().any(|m| m.user_id() == *u))
            {
                return fail(
                    &format!(
                        "the agent {away} has not joined the room yet, and would never read it; \
                         an agent that runs joins within a minute"
                    ),
                    false,
                );
            }
            let mut content =
                match serde_json::to_value(RoomMessageEventContent::text_plain(&r.body)) {
                    Ok(c) => c,
                    Err(e) => return fail(&format!("writing the message: {e}"), false),
                };
            content["m.mentions"] = json!({ "user_ids": to });
            if let Some(exchange) = &r.exchange {
                content[exchange_key()] = json!(exchange);
            }
            room.send_raw("m.room.message", content)
                .with_transaction_id(&txn)
                .await
        } else {
            let mut content = match &r.html {
                Some(html) => RoomMessageEventContent::text_html(&r.body, html),
                None => RoomMessageEventContent::text_plain(&r.body),
            };
            if let Some(original) = &r.replaces {
                let Ok(original) = OwnedEventId::try_from(original.as_str()) else {
                    return fail("replaces is not an event id", false);
                };
                content = content.make_replacement(ReplacementMetadata::new(original, None));
            }
            room.send(content).with_transaction_id(txn).await
        };
        match sent {
            Ok(resp) => {
                let event_id = resp.response.event_id.to_string();
                self.store
                    .send_done(&r.request, &event_id)
                    .and_then(|()| self.store.notice_posted(&r.request))
                    .map_err(|e| (format!("the key holder's records: {e}"), true))?;
                Ok(event_id)
            }
            Err(e) => fail(&format!("the homeserver did not take it: {e}"), true),
        }
    }

    /// Tries again every message held back, and reports those held too long.
    pub async fn retry_held<W: AsyncWrite + Unpin>(
        &mut self,
        session: &mut Session<W>,
    ) -> Result<()> {
        for h in self.store.held()? {
            // The self-check, in a task of its own, has just found this one.
            if h.reason == audit::MISSING {
                self.tell_missing(&h.room, &h.event_id, session).await?;
            }
            self.retry_one(h, session).await?;
        }
        Ok(())
    }

    /// Before a message is delivered, tries again those held earlier in the
    /// same room and encryption session. One key opens them all, and it may
    /// have come since they were last tried; the owner's messages reach the
    /// agent in the order in which they were sent.
    async fn earlier_first<W: AsyncWrite + Unpin>(
        &mut self,
        room: &RoomId,
        raw: &Raw<AnyTimelineEvent>,
        id: &OwnedEventId,
        session: &mut Session<W>,
    ) -> Result<()> {
        let Some((megolm, _)) = place_in_session(raw) else {
            return Ok(());
        };
        let held = self.store.held()?;
        for h in held.into_iter().take_while(|h| h.event_id != id.as_str()) {
            if h.room == room.as_str() && self.held_in.get(&h.event_id) == Some(&megolm) {
                Box::pin(self.retry_one(h, session)).await?;
            }
        }
        Ok(())
    }

    fn note_held(&mut self, raw: &Raw<AnyTimelineEvent>, id: &OwnedEventId, reason: &str) {
        match place_in_session(raw) {
            Some((megolm, _)) if !reason.starts_with(files::LATER) => {
                self.held_in.insert(id.to_string(), megolm);
            }
            _ => {
                self.held_in.remove(id.as_str());
            }
        }
    }

    /// Ends the holding of a message.
    fn let_go(&mut self, event_id: &str) -> Result<()> {
        self.held_in.remove(event_id);
        self.store.release(event_id)
    }

    /// Tells the owner, once, of a message that the self-check found missing,
    /// before it is passed on.
    pub async fn tell_missing<W: AsyncWrite + Unpin>(
        &self,
        room: &str,
        event_id: &str,
        session: &mut Session<W>,
    ) -> Result<()> {
        let key = format!("audit told missing {event_id}");
        if self.store.get(&key)?.is_some() {
            return Ok(());
        }
        session
            .notify(&FromKeyholder::Held {
                room: room.to_string(),
                event_id: event_id.to_string(),
                reason: audit::MISSING.to_string(),
                sender: None,
            })
            .await?;
        self.store.set(&key, "1")
    }

    async fn retry_one<W: AsyncWrite + Unpin>(
        &mut self,
        h: Held,
        session: &mut Session<W>,
    ) -> Result<()> {
        let (Ok(room_id), Ok(id)) = (
            RoomId::parse(&h.room),
            OwnedEventId::try_from(h.event_id.as_str()),
        ) else {
            return self.let_go(&h.event_id);
        };
        // A room that the owner has revoked gives the agent nothing more.
        // Not when the list cannot be read, which is not a revoke.
        if self.granted_list().is_ok_and(|g| !g.contains(&room_id)) {
            log(format!("let go of {id}: {room_id} is no longer granted"));
            self.store
                .set_examined(&h.room, &h.event_id, "skipped", now())?;
            return self.let_go(&h.event_id);
        }
        let Some(room) = self.client.get_room(&room_id) else {
            return Ok(());
        };
        if self.not_for(&room_id, session) {
            return Ok(());
        }
        let raw = match self
            .client
            .send(get_room_event::v3::Request::new(
                room_id.clone(),
                id.clone(),
            ))
            .await
        {
            Ok(resp) => resp.event,
            Err(e) => {
                log(format!("fetching held {id}: {e}"));
                return Ok(());
            }
        };
        let sender = self.not_the_owner(&raw);
        match self.examine(&room, &raw, &id).await? {
            Verdict::Deliver {
                device,
                content,
                ts,
                file,
                vote,
            } => {
                let what = Delivery {
                    device,
                    content,
                    ts,
                    waiting: 0,
                    file,
                    vote,
                    peer: None,
                };
                self.earlier_first(&room_id, &raw, &id, session).await?;
                self.deliver(&room, &raw, &id, what, session).await?;
                self.store
                    .set_examined(&h.room, &h.event_id, "delivered", now())?;
                self.let_go(&h.event_id)
            }
            Verdict::DeliverPeer {
                peer,
                device,
                content,
                ts,
            } => {
                let what = Delivery {
                    device,
                    content,
                    ts,
                    waiting: 0,
                    file: None,
                    vote: None,
                    peer: Some(peer),
                };
                self.earlier_first(&room_id, &raw, &id, session).await?;
                self.deliver(&room, &raw, &id, what, session).await?;
                self.let_go(&h.event_id)
            }
            // A held event is a message, and never a change of membership.
            Verdict::OwnerLeft => self.let_go(&h.event_id),
            Verdict::Refuse(reason) => {
                self.refuse(&room_id, &raw, &id, &reason, session).await?;
                if sender.is_none() {
                    self.store
                        .set_examined(&h.room, &h.event_id, "refused", now())?;
                }
                self.let_go(&h.event_id)
            }
            Verdict::Skip(reason) => {
                log(format!("skipped {id}: {reason}"));
                if sender.is_none() {
                    self.store
                        .set_examined(&h.room, &h.event_id, "skipped", now())?;
                }
                self.let_go(&h.event_id)
            }
            Verdict::Hold(reason) => {
                let age = now() - h.first_seen;
                if age > self.cfg.give_up {
                    log(format!("lost {id}: {reason}"));
                    self.remember(&raw, &id)?;
                    if sender.is_none() {
                        self.store
                            .set_examined(&h.room, &h.event_id, "lost", now())?;
                    }
                    self.let_go(&h.event_id)?;
                    return self
                        .tell("lost", &h.room, &h.event_id, &reason, sender, session)
                        .await;
                }
                if reason != h.reason {
                    log(format!("{id} still held: {reason}"));
                }
                self.store
                    .hold(&h.room, &h.event_id, &reason, h.first_seen)?;
                self.note_held(&raw, &id, &reason);
                if age >= self.cfg.hold_alert && !h.told {
                    self.store.set_told(&h.event_id)?;
                    return self
                        .tell("held", &h.room, &h.event_id, &reason, sender, session)
                        .await;
                }
                Ok(())
            }
        }
    }
}

/// The public master key of an identity.
pub(crate) fn master(identity: &UserIdentity) -> Option<String> {
    identity.master_key().get_first_key().map(|k| k.to_base64())
}

/// Keeps the public key of the owner's identity, now that it is confirmed.
pub(crate) fn confirmed(store: &Store, identity: &UserIdentity) -> Result<()> {
    let now = master(identity);
    if let Some(m) = &now
        && store.get(CONFIRMED)?.as_ref() != now.as_ref()
    {
        store.set(CONFIRMED, m)?;
    }
    Ok(())
}

/// Why a message from before a recovery is not obeyed.
const BEFORE_RECOVERY: &str = "it was sent before the agent was recovered or made again, and may \
                               have been dealt with already; the owner can send it again";

/// Where a room message stands in its encryption session: the session and
/// the index, which a hostile server cannot change without breaking the
/// decryption, and which can be read without the key.
fn place_in_session(raw: &Raw<AnyTimelineEvent>) -> Option<(String, u32)> {
    let enc: Value = raw.get_field("content").ok().flatten()?;
    let session = enc["session_id"].as_str().filter(|s| !s.is_empty())?;
    let index = vodozemac::megolm::MegolmMessage::from_base64(enc["ciphertext"].as_str()?)
        .ok()?
        .message_index();
    Some((session.to_string(), index))
}

/// A notice as the bridge is given it.
fn report(n: StoredNotice) -> FromKeyholder {
    let (room, event_id, reason, sender) = (n.room, n.event_id, n.reason, n.sender);
    match n.kind.as_str() {
        "held" => FromKeyholder::Held {
            room,
            event_id,
            reason,
            sender,
        },
        "lost" => FromKeyholder::Lost {
            room,
            event_id,
            reason,
            sender,
        },
        _ => FromKeyholder::Refused {
            room,
            event_id,
            reason,
            sender,
        },
    }
}

/// The most invitations that are written down for the terminal.
const MAX_INVITED: usize = 50;

/// Why nothing passes in a room that has changed.
fn changed_reason(changes: &str) -> String {
    format!("the room has changed ({changes}); the owner must accept the change at the terminal")
}

/// Why nothing passes between agents, and nothing is said, in a room shared
/// between agents that the owner is not in.
const OWNER_AWAY: &str = "the owner is not a member of the room, and agents say nothing to each \
                          other without the owner there";

/// Where a message to other agents names the owner's message that opened
/// its exchange, inside the encryption. Every key holder on a machine has
/// the same name, which the service unit gives it.
fn exchange_key() -> String {
    format!("{}.exchange", program_name())
}

/// Whether a send first tried at `first_tried` may be sent now: the
/// homeserver keeps transaction ids for a limited time, so an older request
/// might post twice.
pub(crate) fn resend_allowed(first_tried: i64, now: i64, window: i64) -> bool {
    now - first_tried <= window
}

/// Whether an error means the bridge's connection has gone.
pub(crate) fn is_closed(e: &anyhow::Error) -> bool {
    e.downcast_ref::<Closed>().is_some()
}

/// The ids of the choices in a vote's content: Element's form, which keeps
/// the unstable name, or the stable one. None if they are not all text.
fn choices(kind: &str, content: &Value) -> Option<Vec<String>> {
    let list = if kind == "m.poll.response" {
        &content["m.selections"]
    } else {
        &content["org.matrix.msc3381.poll.response"]["answers"]
    };
    list.as_array()?
        .iter()
        .map(|v| v.as_str().map(str::to_string))
        .collect()
}

#[cfg(test)]
mod tests {
    use super::resend_allowed;

    #[test]
    fn sends_older_than_the_window_are_not_resent() {
        assert!(resend_allowed(1000, 1000, 86_400));
        assert!(resend_allowed(1000, 1000 + 86_400, 86_400));
        assert!(!resend_allowed(1000, 1001 + 86_400, 86_400));
    }
}
