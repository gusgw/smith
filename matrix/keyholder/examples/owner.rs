//! A scripted owner, standing in for the owner's Element in trials on a real
//! homeserver. It keeps one device, with cross-signing, in a
//! store on disk, so that the same device is used from one run to the next.
//!
//!     cargo run --example owner -- HOMESERVER USER STORE PASSWORD_FILE
//!
//! PASSWORD_FILE has lines "LOCALPART PASSWORD"; the password is read from
//! it only for the first login, and is never printed. If the environment
//! names OWNER_RECOVERY_KEY_FILE, the owner keeps its recovery key there: a
//! new store with that file recovers the same identity, so a second device or
//! a lost store does not reset it. OWNER_DEVICE_NAME names a new device. Commands arrive on
//! standard input as JSON lines and every answer is a JSON line:
//!
//!     {"cmd":"dm","user":"@agent:server"}            -> {"room":"!r"}
//!     {"cmd":"room","invite":["@a:server","@b:server"]} -> {"room":"!r"}, an
//!                                    encrypted room for several agents
//!     {"cmd":"wait_joined","room":"!r","user":"@a"}   -> {"joined":true}
//!     {"cmd":"leave","room":"!r"}                     -> {"left":true}
//!     {"cmd":"verify","user":"@a"}   -> {"emoji":[...]}, then waits for
//!     {"cmd":"confirm"} or {"cmd":"cancel"}           -> {"verified":true}
//!     {"cmd":"send","room":"!r","text":"..."}         -> {"event":"$e"};
//!                                    with "mentions":["@a:server"], it
//!                                    mentions them as Element does
//!     {"cmd":"send_file","room":"!r","name":"a.txt","mime":"text/plain",
//!      "text":"..."} (or "path":"/a/file")            -> {"event":"$e"}
//!     {"cmd":"wait_message","room":"!r","from":"@a","timeout":120}
//!                                     -> {"event":"$e","body":"...","edits":"$x",
//!                                         "file":{"name","size","sha256","text"}}
//!     {"cmd":"wait_poll","room":"!r","from":"@a","timeout":120}
//!                                     -> {"event":"$p","question":"...",
//!                                         "answers":[{"id","text"}]}
//!     {"cmd":"vote","room":"!r","poll":"$p","answer":"ID"} -> {"event":"$e"}
//!     {"cmd":"wait_poll_end","poll":"$p","timeout":120} -> {"ended":true}
//!     {"cmd":"devices","user":"@a"}                   -> {"devices":[...]}
//!     {"cmd":"new_identity"}      -> {"new_identity":true}; the old one,
//!                                    and its recovery key, are gone
//!     {"cmd":"logout"}                                -> {"logged_out":true}
//!     {"cmd":"quit"}
//!
//! Errors are {"error":"..."}.

#![recursion_limit = "256"]

use std::{collections::VecDeque, path::PathBuf, sync::Arc, time::Duration};

use anyhow::{Context, Result, anyhow, bail};
use futures_util::StreamExt;
use matrix_sdk::{
    Client, Room,
    authentication::matrix::MatrixSession,
    config::SyncSettings,
    encryption::{
        EncryptionSettings,
        verification::{SasState, SasVerification, Verification, VerificationRequestState},
    },
    ruma::{
        OwnedRoomId, OwnedUserId,
        api::client::{room::create_room, uiaa},
        events::{
            InitialStateEvent, Mentions,
            poll::{
                unstable_end::OriginalSyncUnstablePollEndEvent,
                unstable_response::UnstablePollResponseEventContent,
                unstable_start::OriginalSyncUnstablePollStartEvent,
            },
            room::{
                encryption::RoomEncryptionEventContent,
                message::{
                    MessageType, OriginalSyncRoomMessageEvent, Relation, RoomMessageEventContent,
                },
            },
        },
    },
};
use serde_json::{Value, json};
use tokio::{
    io::{AsyncBufReadExt, BufReader},
    sync::Mutex,
};

const WAIT: Duration = Duration::from_secs(120);

/// Polls posted to the owner, oldest first, and the event ids of polls
/// ended.
#[derive(Clone, Default)]
struct Polls {
    started: Arc<Mutex<VecDeque<Value>>>,
    ended: Arc<Mutex<Vec<String>>>,
}

#[derive(Clone)]
struct Seen {
    room: String,
    sender: String,
    event: String,
    body: String,
    edits: Option<String>,
    /// A file the message brought, fetched and decrypted: its name, size
    /// and SHA-256, and its words if it is short text.
    file: Option<Value>,
}

#[tokio::main]
async fn main() -> Result<()> {
    let args: Vec<String> = std::env::args().collect();
    if args.len() != 5 {
        bail!("usage: owner HOMESERVER USER STORE PASSWORD_FILE");
    }
    let (homeserver, user, store, pwfile) = (&args[1], &args[2], PathBuf::from(&args[3]), &args[4]);
    let user: OwnedUserId = user.as_str().try_into()?;
    std::fs::create_dir_all(&store)?;
    let client = Client::builder()
        .homeserver_url(homeserver)
        .respect_login_well_known(false)
        .sqlite_store(store.join("sdk"), None)
        .with_encryption_settings(EncryptionSettings {
            auto_enable_cross_signing: true,
            ..Default::default()
        })
        .build()
        .await?;
    let session_file = store.join("session.json");
    let password = || -> Result<String> {
        let text = std::fs::read_to_string(pwfile)?;
        text.lines()
            .filter_map(|l| l.split_once(' '))
            .find(|(name, _)| *name == user.localpart())
            .map(|(_, pw)| pw.trim().to_string())
            .ok_or_else(|| anyhow!("no password for {} in the file", user.localpart()))
    };
    if let Ok(text) = std::fs::read_to_string(&session_file) {
        let session: MatrixSession = serde_json::from_str(&text)?;
        client.restore_session(session).await?;
    } else {
        client
            .matrix_auth()
            .login_username(user.localpart(), &password()?)
            .initial_device_display_name(
                &std::env::var("OWNER_DEVICE_NAME")
                    .unwrap_or_else(|_| "scripted owner for trials".into()),
            )
            .await?;
        let session = client
            .matrix_auth()
            .session()
            .ok_or_else(|| anyhow!("no session"))?;
        std::fs::write(&session_file, serde_json::to_string(&session)?)?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&session_file, std::fs::Permissions::from_mode(0o600))?;
        }
    }
    client
        .encryption()
        .wait_for_e2ee_initialization_tasks()
        .await;
    let complete = client
        .encryption()
        .cross_signing_status()
        .await
        .map(|s| s.is_complete())
        .unwrap_or(false);
    let key_file = std::env::var_os("OWNER_RECOVERY_KEY_FILE").map(PathBuf::from);
    let key = key_file
        .as_ref()
        .and_then(|f| std::fs::read_to_string(f).ok())
        .map(|k| k.trim().to_string())
        .filter(|k| !k.is_empty());
    if !complete && let Some(key) = &key {
        // The identity exists: take it on from secret storage, and sign this
        // device with it, as the key holder's recover does.
        client
            .encryption()
            .recovery()
            .recover(key)
            .await
            .context("recovering the owner's identity")?;
        if let Some(own) = client.encryption().get_own_device().await?
            && !own.is_cross_signed_by_owner()
        {
            own.verify().await.context("signing this device")?;
        }
    } else if !complete {
        // The server asked for the password to upload cross-signing keys.
        if let Err(e) = client.encryption().bootstrap_cross_signing(None).await {
            let Some(info) = e.as_uiaa_response() else {
                return Err(e.into());
            };
            let mut pw = uiaa::Password::new(uiaa::UserIdentifier::from(&user), password()?);
            pw.session = info.session.clone();
            client
                .encryption()
                .bootstrap_cross_signing(Some(uiaa::AuthData::Password(pw)))
                .await?;
        }
    }

    if let Some(f) = &key_file
        && key.is_none()
    {
        let key = client.encryption().recovery().enable().await?;
        std::fs::write(f, format!("{key}\n"))?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(f, std::fs::Permissions::from_mode(0o600))?;
        }
    }
    let seen: Arc<Mutex<VecDeque<Seen>>> = Arc::default();
    // Polls as Element shows them, and the polls ended.
    let polls = Polls::default();
    let p = polls.clone();
    client.add_event_handler(move |ev: OriginalSyncUnstablePollStartEvent, room: Room| {
        let p = p.clone();
        async move {
            let start = ev.content.poll_start();
            let answers: Vec<Value> = start
                .answers
                .iter()
                .map(|a| json!({"id": a.id, "text": a.text}))
                .collect();
            p.started
                .lock()
                .await
                .push_back(json!({"room": room.room_id(),
                    "sender": ev.sender, "event": ev.event_id,
                    "question": start.question.text, "answers": answers}));
        }
    });
    let p = polls.clone();
    client.add_event_handler(move |ev: OriginalSyncUnstablePollEndEvent| {
        let p = p.clone();
        async move {
            p.ended
                .lock()
                .await
                .push(ev.content.relates_to.event_id.to_string());
        }
    });
    let s = seen.clone();
    client.add_event_handler(
        move |ev: OriginalSyncRoomMessageEvent, room: Room, client: Client| {
            let s = s.clone();
            async move {
                // A file is fetched and decrypted as Element would, which also
                // checks it against its hash.
                let media = client.media();
                let fetched = match &ev.content.msgtype {
                    MessageType::File(c) => {
                        Some((c.filename().to_owned(), media.get_file(c, false).await))
                    }
                    MessageType::Image(c) => {
                        Some((c.filename().to_owned(), media.get_file(c, false).await))
                    }
                    MessageType::Audio(c) => {
                        Some((c.filename().to_owned(), media.get_file(c, false).await))
                    }
                    MessageType::Video(c) => {
                        Some((c.filename().to_owned(), media.get_file(c, false).await))
                    }
                    _ => None,
                };
                let file = fetched.map(|(name, data)| match data {
                    Ok(Some(d)) => {
                        use sha2::Digest;
                        let sum: String = sha2::Sha256::digest(&d)
                            .iter()
                            .map(|b| format!("{b:02x}"))
                            .collect();
                        let text = std::str::from_utf8(&d).ok().filter(|t| t.len() <= 2000);
                        json!({"name": name, "size": d.len(), "sha256": sum, "text": text})
                    }
                    Ok(None) => json!({"name": name, "error": "the message names no file"}),
                    Err(e) => json!({"name": name, "error": e.to_string()}),
                });
                let edits = match &ev.content.relates_to {
                    Some(Relation::Replacement(r)) => Some(r.event_id.to_string()),
                    _ => None,
                };
                let body = match &ev.content.relates_to {
                    Some(Relation::Replacement(r)) => r.new_content.msgtype.body().to_string(),
                    _ => ev.content.msgtype.body().to_string(),
                };
                s.lock().await.push_back(Seen {
                    room: room.room_id().to_string(),
                    sender: ev.sender.to_string(),
                    event: ev.event_id.to_string(),
                    body,
                    edits,
                    file,
                });
            }
        },
    );
    // The sync starts again after any failure, such as the homeserver
    // being unreachable for a while, so that the owner never goes deaf.
    let sync = client.clone();
    tokio::spawn(async move {
        loop {
            let _ = sync
                .sync(SyncSettings::default().timeout(Duration::from_secs(10)))
                .await;
            tokio::time::sleep(Duration::from_secs(5)).await;
        }
    });
    println!(
        "{}",
        json!({"ready": true, "user": user, "device": client.device_id().map(|d| d.to_string())})
    );

    let mut lines = BufReader::new(tokio::io::stdin()).lines();
    let mut pending: Option<SasVerification> = None;
    while let Some(line) = lines.next_line().await? {
        let cmd: Value = match serde_json::from_str(&line) {
            Ok(v) => v,
            Err(e) => {
                println!("{}", json!({"error": e.to_string()}));
                continue;
            }
        };
        let answer = handle(&client, &seen, &polls, &mut pending, &cmd).await;
        match answer {
            Ok(Some(v)) => println!("{v}"),
            Ok(None) => break,
            Err(e) => println!("{}", json!({"error": format!("{e:#}")})),
        }
    }
    Ok(())
}

fn field<'a>(cmd: &'a Value, name: &str) -> Result<&'a str> {
    cmd[name].as_str().ok_or_else(|| anyhow!("no {name}"))
}

async fn room(client: &Client, id: &str) -> Result<Room> {
    let id: OwnedRoomId = id.try_into()?;
    for _ in 0..600 {
        if let Some(r) = client.get_room(&id) {
            return Ok(r);
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    bail!("never saw {id}")
}

async fn handle(
    client: &Client,
    seen: &Arc<Mutex<VecDeque<Seen>>>,
    polls: &Polls,
    pending: &mut Option<SasVerification>,
    cmd: &Value,
) -> Result<Option<Value>> {
    let v = match field(cmd, "cmd")? {
        // As Element does, an existing direct chat with the user is used
        // again; verification requests go there too.
        "dm" => {
            let user: OwnedUserId = field(cmd, "user")?.try_into()?;
            let r = match client.get_dm_room(&user) {
                Some(r) => r,
                None => client.create_dm(&user).await?,
            };
            json!({"room": r.room_id()})
        }
        // A private, encrypted room with several accounts invited, as the
        // owner makes one in Element to share between agents.
        "room" => {
            let mut req = create_room::v3::Request::new();
            for user in cmd["invite"].as_array().into_iter().flatten() {
                let user: OwnedUserId = user
                    .as_str()
                    .ok_or_else(|| anyhow!("invite lists Matrix ids"))?
                    .try_into()?;
                req.invite.push(user);
            }
            req.initial_state = vec![
                InitialStateEvent::with_empty_state_key(
                    RoomEncryptionEventContent::with_recommended_defaults(),
                )
                .to_raw_any(),
            ];
            json!({"room": client.create_room(req).await?.room_id()})
        }
        "leave" => {
            room(client, field(cmd, "room")?).await?.leave().await?;
            json!({"left": true})
        }
        "wait_joined" => {
            let r = room(client, field(cmd, "room")?).await?;
            let user: OwnedUserId = field(cmd, "user")?.try_into()?;
            let mut joined = false;
            for _ in 0..1200 {
                if let Ok(Some(m)) = r.get_member_no_sync(&user).await
                    && m.membership()
                        == &matrix_sdk::ruma::events::room::member::MembershipState::Join
                {
                    joined = true;
                    break;
                }
                tokio::time::sleep(Duration::from_millis(100)).await;
            }
            json!({"joined": joined})
        }
        "verify" => {
            let user: OwnedUserId = field(cmd, "user")?.try_into()?;
            let identity = client
                .encryption()
                .request_user_identity(&user)
                .await?
                .ok_or_else(|| anyhow!("{user} has no identity"))?;
            // After the owner's own identity has changed, the user's counts
            // as changed too; asking to compare is the owner's answer to it.
            if identity.has_verification_violation() {
                identity.withdraw_verification().await?;
            }
            let request = identity.request_verification().await?;
            let mut changes = Box::pin(request.changes());
            let sas = loop {
                match request.state() {
                    VerificationRequestState::Transitioned {
                        verification: Verification::SasV1(sas),
                    } => break sas,
                    VerificationRequestState::Ready { .. } => {
                        if let Some(sas) = request.start_sas().await? {
                            break sas;
                        }
                    }
                    VerificationRequestState::Cancelled(info) => {
                        bail!("cancelled: {}", info.reason())
                    }
                    _ => {}
                }
                tokio::time::timeout(WAIT, changes.next())
                    .await?
                    .ok_or_else(|| anyhow!("the request ended"))?;
            };
            if !sas.we_started() {
                sas.accept().await?;
            }
            let mut sas_changes = Box::pin(sas.changes());
            while !matches!(sas.state(), SasState::KeysExchanged { .. }) {
                tokio::time::timeout(WAIT, sas_changes.next())
                    .await?
                    .ok_or_else(|| anyhow!("the comparison ended"))?;
            }
            let emoji: Vec<Value> = sas
                .emoji()
                .ok_or_else(|| anyhow!("no emoji"))?
                .iter()
                .map(|e| json!({"symbol": e.symbol, "description": e.description}))
                .collect();
            *pending = Some(sas);
            json!({"emoji": emoji})
        }
        "confirm" | "cancel" => {
            let sas = pending
                .take()
                .ok_or_else(|| anyhow!("no comparison under way"))?;
            if field(cmd, "cmd")? == "cancel" {
                sas.cancel().await?;
                return Ok(Some(json!({"cancelled": true})));
            }
            sas.confirm().await?;
            let mut changes = Box::pin(sas.changes());
            while !sas.is_done() {
                if sas.is_cancelled() {
                    bail!("the comparison was cancelled");
                }
                tokio::time::timeout(WAIT, changes.next())
                    .await?
                    .ok_or_else(|| anyhow!("the comparison ended"))?;
            }
            json!({"verified": true})
        }
        "send" => {
            let r = room(client, field(cmd, "room")?).await?;
            let mut content = RoomMessageEventContent::text_plain(field(cmd, "text")?);
            if let Some(mentions) = cmd["mentions"].as_array() {
                let users = mentions
                    .iter()
                    .map(|u| {
                        let id = u
                            .as_str()
                            .ok_or_else(|| anyhow!("mentions lists Matrix ids"))?;
                        Ok(OwnedUserId::try_from(id)?)
                    })
                    .collect::<Result<Vec<_>>>()?;
                content = content.add_mentions(Mentions::with_user_ids(users));
            }
            let resp = r.send(content).await?;
            json!({"event": resp.response.event_id})
        }
        // A file as Element sends one: encrypted, uploaded, and named in
        // an encrypted message. Its bytes are "text", or a file's at "path".
        "send_file" => {
            let r = room(client, field(cmd, "room")?).await?;
            let data = match cmd["path"].as_str() {
                Some(p) => std::fs::read(p)?,
                None => field(cmd, "text")?.as_bytes().to_vec(),
            };
            let mime = cmd["mime"].as_str().unwrap_or("application/octet-stream");
            let resp = r
                .send_attachment(
                    field(cmd, "name")?,
                    &mime.parse()?,
                    data,
                    matrix_sdk::attachment::AttachmentConfig::new(),
                )
                .await?;
            json!({"event": resp.event_id})
        }
        "wait_message" => {
            let room_id = field(cmd, "room")?.to_string();
            let from = field(cmd, "from")?.to_string();
            let secs = cmd["timeout"].as_u64().unwrap_or(120);
            let deadline = tokio::time::Instant::now() + Duration::from_secs(secs);
            loop {
                {
                    let mut q = seen.lock().await;
                    if let Some(i) = q.iter().position(|m| m.room == room_id && m.sender == from) {
                        let m = q.remove(i).unwrap();
                        break json!({"event": m.event, "body": m.body, "edits": m.edits, "file": m.file});
                    }
                }
                if tokio::time::Instant::now() > deadline {
                    break json!({"timeout": true});
                }
                tokio::time::sleep(Duration::from_millis(200)).await;
            }
        }
        "wait_poll" => {
            let room_id = field(cmd, "room")?.to_string();
            let from = field(cmd, "from")?.to_string();
            let secs = cmd["timeout"].as_u64().unwrap_or(120);
            let deadline = tokio::time::Instant::now() + Duration::from_secs(secs);
            loop {
                {
                    let mut q = polls.started.lock().await;
                    if let Some(i) = q
                        .iter()
                        .position(|p| p["room"] == room_id.as_str() && p["sender"] == from.as_str())
                    {
                        break q.remove(i).unwrap();
                    }
                }
                if tokio::time::Instant::now() > deadline {
                    break json!({"timeout": true});
                }
                tokio::time::sleep(Duration::from_millis(200)).await;
            }
        }
        // A vote as Element X casts one, through the same library.
        "vote" => {
            let r = room(client, field(cmd, "room")?).await?;
            let content = UnstablePollResponseEventContent::new(
                vec![field(cmd, "answer")?.to_string()],
                field(cmd, "poll")?.try_into()?,
            );
            json!({"event": r.send(content).await?.response.event_id})
        }
        "wait_poll_end" => {
            let poll = field(cmd, "poll")?.to_string();
            let secs = cmd["timeout"].as_u64().unwrap_or(120);
            let deadline = tokio::time::Instant::now() + Duration::from_secs(secs);
            loop {
                if polls.ended.lock().await.contains(&poll) {
                    break json!({"ended": true});
                }
                if tokio::time::Instant::now() > deadline {
                    break json!({"timeout": true});
                }
                tokio::time::sleep(Duration::from_millis(200)).await;
            }
        }
        "devices" => {
            let user: OwnedUserId = field(cmd, "user")?.try_into()?;
            let devices = client.encryption().get_user_devices(&user).await?;
            let list: Vec<Value> = devices
                .devices()
                .map(|d| {
                    json!({"id": d.device_id(), "name": d.display_name(),
                           "cross_signed": d.is_cross_signed_by_owner()})
                })
                .collect();
            json!({"devices": list})
        }
        "new_identity" => {
            let user = client.user_id().ok_or_else(|| anyhow!("no user"))?;
            let args: Vec<String> = std::env::args().collect();
            let text = std::fs::read_to_string(&args[4])?;
            let password = text
                .lines()
                .filter_map(|l| l.split_once(' '))
                .find(|(name, _)| *name == user.localpart())
                .map(|(_, pw)| pw.trim().to_string())
                .ok_or_else(|| anyhow!("no password for {}", user.localpart()))?;
            if let Some(handle) = client.encryption().recovery().reset_identity().await? {
                let mut auth =
                    uiaa::Password::new(uiaa::UserIdentifier::from(user.to_owned()), password);
                if let matrix_sdk::encryption::CrossSigningResetAuthType::Uiaa(info) =
                    handle.auth_type()
                {
                    auth.session = Some(info.session().to_owned());
                }
                handle.reset(uiaa::AuthData::Password(auth)).await?;
            }
            json!({"new_identity": true})
        }
        "logout" => {
            client.matrix_auth().logout().await?;
            json!({"logged_out": true})
        }
        "quit" => return Ok(None),
        other => bail!("unknown command {other}"),
    };
    Ok(Some(v))
}
