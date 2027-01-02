//! Setting up an agent's first room with its owner, for the `new` command:
//! listing invitations, and the emoji comparison in which owner and agent
//! confirm the same short row of pictures.

use crate::{Config, holder, log, open_store, restore, serve};
use anyhow::{Result, anyhow, bail};
use futures_util::StreamExt;
use matrix_sdk::{
    Client, RoomState,
    config::SyncSettings,
    encryption::verification::{SasState, Verification, VerificationRequestState},
    ruma::{
        OwnedUserId, RoomId, UserId,
        events::{
            key::verification::request::ToDeviceKeyVerificationRequestEvent,
            room::{
                encryption::RoomEncryptionEventContent,
                join_rules::RoomJoinRulesEventContent,
                message::{MessageType, OriginalSyncRoomMessageEvent},
            },
        },
    },
};
use serde_json::json;
use std::time::Duration;
use tokio::sync::mpsc;

/// Prints the agent's pending invitations as JSON lines: the room, who
/// invited it, and whether the room is encrypted.
pub(crate) async fn invites(cfg: &Config, owner: &str) -> Result<()> {
    let store = open_store(cfg)?;
    let client = restore(cfg, &store).await?;
    let owner = UserId::parse(owner)?;
    client
        .sync_once(SyncSettings::default().timeout(Duration::ZERO))
        .await?;
    for room in client.invited_rooms() {
        let inviter = room
            .invite_details()
            .await
            .map(|i| i.inviter_id.to_string())
            .unwrap_or_default();
        // Before joining, only the few settings that come with the
        // invitation are known. If it brings some and not this one, the
        // room is not encrypted; a homeserver need not send any. The check
        // that matters is made before every send (Holder::ready).
        let shown = room
            .get_state_events_static::<RoomEncryptionEventContent>()
            .await
            .is_ok_and(|e| !e.is_empty());
        let others = room
            .get_state_events_static::<RoomJoinRulesEventContent>()
            .await
            .is_ok_and(|e| !e.is_empty());
        let encrypted = if shown || room.encryption_state().is_encrypted() {
            "yes"
        } else if others {
            "no"
        } else {
            "unknown"
        };
        println!(
            "{}",
            json!({
                "room": room.room_id(), "name": room.name(), "inviter": inviter,
                "from_owner": inviter == owner.as_str(), "encrypted": encrypted,
            })
        );
    }
    // A room the account has joined already, as when the agent was made
    // before, is offered too if the owner is in it: it needs only granting.
    for room in client.joined_rooms() {
        let owner_in = room
            .get_member_no_sync(&owner)
            .await
            .ok()
            .flatten()
            .is_some_and(|m| {
                *m.membership() == matrix_sdk::ruma::events::room::member::MembershipState::Join
            });
        if !owner_in {
            continue;
        }
        let encrypted = if room.encryption_state().is_encrypted() {
            "yes"
        } else {
            "no"
        };
        println!(
            "{}",
            json!({
                "room": room.room_id(), "name": room.name(), "inviter": "",
                "from_owner": true, "encrypted": encrypted, "joined": true,
            })
        );
    }
    Ok(())
}

/// Joins granted rooms the owner invited the agent to, then answers the
/// owner's verification request: it prints the emoji, waits for the owner's
/// "yes" on standard input, and confirms. On success the owner is recorded,
/// and the agent's keys sign the owner's identity.
pub(crate) async fn verify(cfg: &Config, owner: &str) -> Result<()> {
    // The agent's service must not use the same keys meanwhile.
    let _lock = serve::lock(cfg)?;
    let store = open_store(cfg)?;
    let client = restore(cfg, &store).await?;
    let owner: OwnedUserId = UserId::parse(owner)?;
    let me = client
        .user_id()
        .ok_or_else(|| anyhow!("no user"))?
        .to_owned();

    // An owner who reset their identity is in "verification violation": the
    // library will not encrypt to them, so not even the comparison could
    // start. Running this command is the owner's acknowledgement; the new
    // identity is verified below, and until then the agent trusts no
    // message from it.
    if let Some(identity) = client.encryption().request_user_identity(&owner).await?
        && identity.has_verification_violation()
    {
        log("the owner's identity has changed since it was verified; comparing emoji again");
        identity.withdraw_verification().await?;
    }

    // Requests arrive in a room (from Element) or device to device.
    let (tx, mut rx) = mpsc::unbounded_channel::<(OwnedUserId, String)>();
    let t = tx.clone();
    client.add_event_handler(move |ev: OriginalSyncRoomMessageEvent| {
        let t = t.clone();
        async move {
            if let MessageType::VerificationRequest(_) = ev.content.msgtype {
                let _ = t.send((ev.sender.clone(), ev.event_id.to_string()));
            }
        }
    });
    client.add_event_handler(move |ev: ToDeviceKeyVerificationRequestEvent| {
        let t = tx.clone();
        async move {
            let _ = t.send((ev.sender.clone(), ev.content.transaction_id.to_string()));
        }
    });
    let syncing = client.clone();
    tokio::spawn(async move {
        loop {
            if let Err(e) = syncing
                .sync_once(SyncSettings::default().timeout(Duration::from_secs(10)))
                .await
            {
                log(format!("sync: {e}"));
                tokio::time::sleep(Duration::from_secs(2)).await;
            }
        }
    });

    println!(
        "{}",
        json!({"type": "waiting", "message": format!("In Element, open your direct chat with {me} and click its name at the top; in the panel that opens, choose People if it is shown, then {me}; then choose Verify User, Start Verification and Verify by emoji. Each step must be answered within a minute.")})
    );
    // What is typed, line by line. Its end means that nobody is there any
    // more, and a comparison that nobody will answer must not stay open.
    // A thread of its own reads, since the program could not end while one of
    // the library's waited for another line.
    let (typed_tx, mut typed) = mpsc::unbounded_channel::<String>();
    std::thread::spawn(move || {
        for line in std::io::stdin().lines() {
            let Ok(line) = line else { break };
            if typed_tx.send(line).is_err() {
                break;
            }
        }
    });
    let mut joined = false;
    let request = loop {
        tokio::select! {
            got = rx.recv() => {
                let (sender, flow) = got.ok_or_else(|| anyhow!("the sync stopped"))?;
                if sender != owner {
                    log(format!("ignored a verification request from {sender}, not the owner"));
                    continue;
                }
                if let Some(r) = client.encryption().get_verification_request(&sender, &flow).await {
                    break r;
                }
            }
            line = typed.recv() => {
                // An answer given before there is a question counts for nothing.
                if line.is_none() {
                    bail!("the terminal went away before the comparison began");
                }
            }
            _ = tokio::time::sleep(Duration::from_millis(500)) => {
                if !joined {
                    joined = join_owner_rooms(&client, cfg, &owner).await;
                }
            }
        }
    };
    request.accept().await?;
    // As in Element, whoever asked starts the comparison once the other
    // side is ready; the agent starts it only if the owner's client has not
    // within ten seconds, so that the two never start at once.
    let mut changes = Box::pin(request.changes());
    let ready_at = tokio::time::Instant::now();
    let sas = loop {
        match request.state() {
            VerificationRequestState::Transitioned {
                verification: Verification::SasV1(sas),
            } => break sas,
            VerificationRequestState::Ready { .. }
                if ready_at.elapsed() > Duration::from_secs(10) =>
            {
                if let Some(sas) = request.start_sas().await? {
                    break sas;
                }
            }
            VerificationRequestState::Cancelled(info) => bail!("cancelled: {}", info.reason()),
            _ => {}
        }
        let _ = tokio::time::timeout(Duration::from_secs(1), changes.next()).await;
    };
    // Whoever did not start the comparison accepts it.
    if !sas.we_started() {
        sas.accept().await?;
    }
    log(format!(
        "comparing emoji with {} (we started it: {})",
        sas.other_user_id(),
        sas.we_started()
    ));
    let mut sas_changes = Box::pin(sas.changes());
    loop {
        log(format!(
            "comparison state: {:?}",
            std::mem::discriminant(&sas.state())
        ));
        match sas.state() {
            SasState::KeysExchanged { .. } => break,
            SasState::Cancelled(info) => bail!(broken_off(info.reason())),
            _ => {}
        }
        if sas_changes.next().await.is_none() {
            bail!("the verification ended");
        }
    }
    let emoji: Vec<_> = sas
        .emoji()
        .ok_or_else(|| anyhow!("the owner's client offers no emoji"))?
        .iter()
        .map(|e| json!({"symbol": e.symbol, "description": e.description}))
        .collect();
    while typed.try_recv().is_ok() {}
    println!("{}", json!({"type": "emoji", "emoji": emoji}));
    // The time may run out, or the owner may refuse in Element, while the
    // question stands: then there is nothing left to answer.
    let answer = loop {
        tokio::select! {
            line = typed.recv() => break line.unwrap_or_default(),
            _ = tokio::time::sleep(Duration::from_millis(500)) => {
                if let SasState::Cancelled(info) = sas.state() {
                    bail!(broken_off(info.reason()));
                }
            }
        }
    };
    if answer.trim() != "yes" {
        sas.mismatch().await?;
        bail!("the emoji did not match; nothing was verified");
    }
    sas.confirm().await?;
    loop {
        if sas.is_done() {
            break;
        }
        if let SasState::Cancelled(info) = sas.state() {
            bail!(broken_off(info.reason()));
        }
        if sas_changes.next().await.is_none() {
            break;
        }
    }
    if !sas.is_done() {
        bail!("the verification did not finish");
    }
    // The signature on the owner's identity goes out with the client's
    // queued requests during a sync; keep syncing until the server shows it.
    let mut verified = false;
    for _ in 0..40 {
        client
            .sync_once(SyncSettings::default().timeout(Duration::ZERO))
            .await?;
        if let Some(identity) = client.encryption().request_user_identity(&owner).await?
            && identity.is_verified()
        {
            holder::confirmed(&store, &identity)?;
            verified = true;
            break;
        }
        tokio::time::sleep(Duration::from_millis(500)).await;
    }
    if !verified {
        bail!("the owner's identity was not recorded as verified");
    }
    store.set("owner", owner.as_str())?;
    // The status says at once that the agent trusts its owner again.
    let _ = std::fs::remove_file(cfg.state_dir.join("identity-changed"));
    println!("{}", json!({"type": "verified", "owner": owner}));
    Ok(())
}

/// Why a comparison that had begun came to nothing.
fn broken_off(reason: &str) -> String {
    format!(
        "the comparison was broken off ({reason}); each step must be answered within a minute, here and in Element"
    )
}

/// Joins granted rooms the owner has invited the agent to; reports whether
/// any room is joined.
async fn join_owner_rooms(client: &Client, cfg: &Config, owner: &UserId) -> bool {
    let granted: Vec<String> = std::fs::read_to_string(&cfg.rooms_file)
        .unwrap_or_default()
        .lines()
        .map(|l| l.trim().to_string())
        .collect();
    for room in client.invited_rooms() {
        if !granted
            .iter()
            .any(|g| RoomId::parse(g).ok().as_deref() == Some(room.room_id()))
        {
            continue;
        }
        let Ok(invite) = room.invite_details().await else {
            continue;
        };
        if invite.inviter_id != owner {
            continue;
        }
        if let Err(e) = room.join().await {
            log(format!("joining {}: {e}", room.room_id()));
            continue;
        }
        // Refuse a room that is not encrypted.
        let encrypted = room
            .latest_encryption_state()
            .await
            .map(|s| s.is_encrypted())
            .unwrap_or(false);
        if !encrypted {
            println!(
                "{}",
                json!({"type": "refused", "room": room.room_id(), "reason": "the room is not encrypted; make an encrypted room and invite the agent again"})
            );
            let _ = room.leave().await;
            continue;
        }
        // The agent's power in the room, so that the command line can warn
        // when it could remove people or change the room's settings.
        // It is read from the homeserver: just after joining, the client's
        // own copy of the room's settings may not have arrived (found on
        // the real homeserver).
        if let Some(me) = client.user_id()
            && let Ok(state) = crate::watch::snapshot(client, room.room_id(), me, &[]).await
        {
            let power = &state["power"];
            let creator = state["creators"]
                .as_array()
                .is_some_and(|c| c.iter().any(|u| u.as_str() == Some(me.as_str())));
            let level = if creator {
                json!("creator")
            } else {
                json!(
                    power["users"]
                        .get(me.as_str())
                        .and_then(|l| l.as_i64())
                        .unwrap_or_else(|| power["users_default"].as_i64().unwrap_or(0))
                )
            };
            println!(
                "{}",
                json!({"type": "power", "room": room.room_id(), "level": level})
            );
        }
    }
    client
        .joined_rooms()
        .iter()
        .any(|r| r.state() == RoomState::Joined)
}
