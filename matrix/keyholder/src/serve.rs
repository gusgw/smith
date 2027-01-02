//! The key holder as a service: one lock per identity, checks at start, the
//! socket the bridge connects to, and the loop that ties the Matrix side to
//! the bridge's session.

use crate::audit;
use crate::holder::{Holder, is_closed};
use crate::{Config, Exit, log, open_store, restore};
use anyhow::{Result, anyhow};
use futures_util::StreamExt;
use keyholder::protocol::{FromKeyholder, Session};
use matrix_sdk::{
    Client,
    config::SyncSettings,
    ruma::{OwnedRoomId, UserId, api::error::ErrorKind},
};
use std::fs::File;
use std::os::fd::FromRawFd;
use std::os::unix::fs::PermissionsExt;
use std::time::Duration;
use tokio::net::{UnixListener, UnixStream, unix::OwnedWriteHalf};
use tokio::signal::unix::{SignalKind, signal};
use tokio::sync::mpsc;

enum Notice {
    Rooms(Vec<OwnedRoomId>),
    Keys,
    Tick,
    Synced(bool),
    Revoked,
    Audit(Box<audit::Report>),
}

/// Takes the lock that lets only one copy hold this identity. The
/// lock lasts as long as the returned file is open.
pub(crate) fn lock(cfg: &Config) -> Result<File> {
    std::fs::create_dir_all(&cfg.state_dir)?;
    let file = File::create(cfg.state_dir.join("lock"))?;
    match file.try_lock() {
        Ok(()) => Ok(file),
        Err(std::fs::TryLockError::WouldBlock) => Err(Exit::error(
            Exit::LOCKED,
            "another copy of the key holder is running for this identity",
        )),
        Err(std::fs::TryLockError::Error(e)) => Err(e.into()),
    }
}

/// The socket the bridge connects to: the one systemd passes, or a path,
/// readable and writable only by this account.
fn listener(cfg: &Config) -> Result<UnixListener> {
    let passed = std::env::var("LISTEN_PID").ok() == Some(std::process::id().to_string())
        && std::env::var("LISTEN_FDS").ok().as_deref() == Some("1");
    if passed {
        // SAFETY: systemd passes the listening socket as descriptor 3.
        let std_listener = unsafe { std::os::unix::net::UnixListener::from_raw_fd(3) };
        std_listener.set_nonblocking(true)?;
        return Ok(UnixListener::from_std(std_listener)?);
    }
    let path = cfg.socket.clone().ok_or_else(|| {
        Exit::error(
            Exit::CONFIG,
            "set KEYHOLDER_SOCKET, or start the key holder with systemd's socket",
        )
    })?;
    let _ = std::fs::remove_file(&path);
    let l = UnixListener::bind(&path)?;
    std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o600))?;
    Ok(l)
}

/// Only the agent's bridge, or this account itself, may connect.
fn allowed(cfg: &Config, stream: &UnixStream) -> bool {
    let Ok(cred) = stream.peer_cred() else {
        return false;
    };
    let me = own_uid();
    cred.uid() == me || Some(cred.uid()) == cfg.bridge_uid
}

fn own_uid() -> u32 {
    // The effective user id of this process, read from /proc to avoid an
    // unsafe call.
    std::fs::metadata("/proc/self")
        .map(|m| std::os::unix::fs::MetadataExt::uid(&m))
        .unwrap_or(u32::MAX)
}

/// Checks that the device can still act for the account: cross-signing set
/// up, and this device signed by it.
async fn check_device(client: &Client) -> Result<()> {
    let complete = client
        .encryption()
        .cross_signing_status()
        .await
        .is_some_and(|s| s.is_complete());
    let signed = client
        .encryption()
        .get_own_device()
        .await?
        .is_some_and(|d| d.is_cross_signed_by_owner());
    if !complete || !signed {
        return Err(Exit::error(
            Exit::DEVICE,
            "this device is not cross-signed; set the agent up again",
        ));
    }
    Ok(())
}

fn revoked(e: &matrix_sdk::Error) -> bool {
    matches!(
        e.client_api_error_kind(),
        Some(ErrorKind::UnknownToken { .. })
    )
}

async fn sync_loop(client: Client, tx: mpsc::UnboundedSender<Notice>) {
    let mut delay = Duration::from_secs(1);
    loop {
        match client
            .sync_once(SyncSettings::default().timeout(Duration::from_secs(30)))
            .await
        {
            Ok(resp) => {
                delay = Duration::from_secs(1);
                let _ = tx.send(Notice::Synced(true));
                let mut rooms: Vec<OwnedRoomId> = resp.rooms.joined.keys().cloned().collect();
                rooms.extend(resp.rooms.invited.keys().cloned());
                if !resp.to_device.is_empty() {
                    let _ = tx.send(Notice::Keys);
                }
                if !rooms.is_empty() && tx.send(Notice::Rooms(rooms)).is_err() {
                    return;
                }
            }
            Err(e) => {
                if revoked(&e) {
                    let _ = tx.send(Notice::Revoked);
                    return;
                }
                log(format!("sync: {e}"));
                let _ = tx.send(Notice::Synced(false));
                tokio::time::sleep(delay).await;
                delay = (delay * 2).min(Duration::from_secs(30));
            }
        }
    }
}

fn watch<S: futures_util::Stream + Send + 'static>(stream: S, tx: mpsc::UnboundedSender<Notice>) {
    tokio::spawn(async move {
        let mut stream = Box::pin(stream);
        while stream.next().await.is_some() {
            let _ = tx.send(Notice::Keys);
        }
    });
}

type Bridge = Session<OwnedWriteHalf>;

/// Handles one notice for a connected bridge. An error that means the
/// bridge has gone ends the session; any other is logged.
async fn on_notice(holder: &mut Holder, bridge: &mut Option<Bridge>, notice: Notice) {
    let Some(session) = bridge.as_mut() else {
        return; // nothing is delivered without a bridge; marks stay put
    };
    let result = match notice {
        Notice::Rooms(rooms) => {
            holder.join_granted().await;
            let granted = holder.granted();
            let mut r = Ok(());
            for room in rooms.iter().filter(|room| granted.contains(room)) {
                r = holder.catch_up(room, session).await;
                if r.is_err() {
                    break;
                }
            }
            r
        }
        Notice::Keys => {
            settle(holder).await;
            holder.retry_held(session).await
        }
        Notice::Tick => catch_up_all(holder, session).await,
        Notice::Audit(report) => tell_audit(holder, session, &report).await,
        Notice::Synced(_) | Notice::Revoked => Ok(()),
    };
    if let Err(e) = result {
        if is_closed(&e) {
            log("the bridge disconnected");
            *bridge = None;
        } else {
            log(format!("{e:#}"));
        }
    }
}

/// Tells the owner, once for each message, what the self-check found; the
/// missing ones are already held, so the next retry passes them on.
async fn tell_audit(
    holder: &mut Holder,
    session: &mut Bridge,
    report: &audit::Report,
) -> Result<()> {
    // A missing message is told of here or as it is tried again, whichever
    // comes first (Holder::retry_held).
    for f in &report.missing {
        holder.tell_missing(&f.room, &f.event_id, session).await?;
    }
    for f in &report.stuck {
        let key = format!("audit told stuck {}", f.event_id);
        // It may have been delivered since the check, while this loop was
        // waiting for the bridge.
        if holder.store.get(&key)?.is_some() || holder.store.outcome(&f.event_id)?.is_some() {
            continue;
        }
        session
            .notify(&FromKeyholder::Held {
                room: f.room.clone(),
                event_id: f.event_id.clone(),
                reason: format!(
                    "it has waited {} minutes to reach the agent",
                    f.waited_secs / 60
                ),
                sender: None,
            })
            .await?;
        holder.store.set(&key, "1")?;
    }
    Ok(())
}

/// Looks at the owner's identity, and at those of the agents that share a
/// room with this one. A failure is tried again within a minute.
async fn settle(holder: &mut Holder) {
    if let Err(e) = holder.settle_identity().await {
        log(format!("looking at the owner's identity: {e}"));
    }
    if let Err(e) = holder.settle_peers().await {
        log(format!("looking at the other agents' identities: {e}"));
    }
}

/// Held messages first, as they are older than anything still to come; then
/// every granted room from its mark.
async fn catch_up_all(holder: &mut Holder, session: &mut Bridge) -> Result<()> {
    settle(holder).await;
    holder.join_granted().await;
    holder.retry_held(session).await?;
    for room in holder.granted() {
        holder.catch_up(&room, session).await?;
    }
    Ok(())
}

fn holder_recovered_at(cfg: &Config) -> Result<i64> {
    Ok(open_store(cfg)?
        .get("recovered_at_ms")?
        .and_then(|v| v.parse().ok())
        .unwrap_or(0))
}

pub(crate) async fn run(cfg: Config) -> Result<()> {
    let _lock = lock(&cfg)?;
    for dir in [&cfg.files_dir, &cfg.send_dir].into_iter().flatten() {
        crate::files::sweep(dir);
    }
    let store = open_store(&cfg)?;
    let client = restore(&cfg, &store).await?;
    let owner = UserId::parse(
        store
            .get("owner")?
            .ok_or_else(|| Exit::error(Exit::CONFIG, "no owner yet; run trust first"))?,
    )?;
    let me = client
        .user_id()
        .ok_or_else(|| anyhow!("no user"))?
        .to_owned();

    // Fresh keys for the owner before any room key is processed, so that the
    // library records the owner as verified (see holder.rs, trusted_now).
    if let Err(e) = client.encryption().request_user_identity(&owner).await {
        log(format!("refreshing the owner's keys: {e}"));
    }
    // One sync to learn of invitations and keys. A failure here is not fatal,
    // because delivery pages through history; a revoked device is.
    let first = tokio::time::timeout(
        Duration::from_secs(20),
        client.sync_once(SyncSettings::default().timeout(Duration::ZERO)),
    )
    .await;
    match &first {
        Ok(Err(e)) if revoked(e) => {
            return Err(Exit::error(
                Exit::DEVICE,
                "the homeserver no longer accepts this device's login",
            ));
        }
        Ok(Ok(_)) => {}
        _ => log("the first sync failed; carrying on"),
    }
    check_device(&client).await?;
    if let Err(e) = crate::record_own_identity(&client, &store).await {
        log(format!("recording the agent's own identity: {e}"));
    }
    let synced = matches!(first, Ok(Ok(_)));

    let listener = listener(&cfg)?;
    let mut holder = Holder {
        cfg: cfg.clone(),
        client: client.clone(),
        store,
        owner,
        me,
        synced,
        recovered_at_ms: holder_recovered_at(&cfg)?,
        held_in: Default::default(),
        peers_asked: Default::default(),
    };
    settle(&mut holder).await;
    holder.join_granted().await;
    // The self-check considers only messages since delivery began recording
    // what it examined, or since the store was recovered (audit.rs).
    let since_ms = match holder.store.get("audit since ms")? {
        Some(v) => v.parse().unwrap_or(0),
        None => {
            let t = crate::now() * 1000;
            holder.store.set("audit since ms", &t.to_string())?;
            t
        }
    }
    .max(holder.recovered_at_ms);
    let auditor = audit::Auditor {
        client: client.clone(),
        store: std::sync::Mutex::new(open_store(&cfg)?),
        owner: holder.owner.clone(),
        me: holder.me.clone(),
        rooms_file: cfg.rooms_file.clone(),
        shared_file: cfg.shared_file.clone(),
        page: cfg.page,
        pages: cfg.audit_pages,
        every_secs: cfg.audit_every.as_secs(),
        stuck_after_secs: cfg.stuck_after,
        since_ms,
    };

    let (tx, mut rx) = mpsc::unbounded_channel();
    tokio::spawn(sync_loop(client.clone(), tx.clone()));
    if let Some(s) = client.encryption().room_keys_received_stream().await {
        watch(s, tx.clone());
    }
    if let Ok(s) = client.encryption().devices_stream().await {
        watch(s, tx.clone());
    }
    if let Ok(s) = client.encryption().user_identities_stream().await {
        watch(s, tx.clone());
    }
    {
        let tx = tx.clone();
        let every = cfg.retry;
        tokio::spawn(async move {
            let mut tick = tokio::time::interval(every);
            tick.tick().await;
            loop {
                tick.tick().await;
                if tx.send(Notice::Tick).is_err() {
                    return;
                }
            }
        });
    }
    {
        // Its own task, so that it goes on while delivery waits for the bridge.
        let tx = tx.clone();
        let every = cfg.audit_every;
        let dir = cfg.state_dir.clone();
        tokio::spawn(async move {
            let first = tokio::time::Instant::now() + every.min(Duration::from_secs(30));
            let mut tick = tokio::time::interval_at(first, every);
            loop {
                tick.tick().await;
                let report = auditor.check().await;
                if let Err(e) = audit::write(&dir, &report) {
                    log(format!("writing the self-check's report: {e}"));
                }
                if !report.missing.is_empty() || !report.stuck.is_empty() {
                    log(format!(
                        "the self-check found {} missing and {} stuck",
                        report.missing.len(),
                        report.stuck.len()
                    ));
                }
                if tx.send(Notice::Audit(Box::new(report))).is_err() {
                    return;
                }
            }
        });
    }
    let mut term = signal(SignalKind::terminate())?;
    let mut int = signal(SignalKind::interrupt())?;
    log(format!(
        "ready for the bridge, as {} on device {}",
        holder.me,
        client
            .device_id()
            .map(|d| d.to_string())
            .unwrap_or_default()
    ));

    enum Next {
        Notice(Option<Notice>),
        Conn(std::io::Result<UnixStream>),
        Request(std::result::Result<keyholder::protocol::Incoming, keyholder::protocol::Closed>),
        Stop,
    }
    let mut bridge: Option<Bridge> = None;
    loop {
        let next = tokio::select! {
            n = rx.recv() => Next::Notice(n),
            c = listener.accept() => Next::Conn(c.map(|(s, _)| s)),
            r = async {
                match bridge.as_mut() {
                    Some(s) => s.next_request().await,
                    None => std::future::pending().await,
                }
            } => Next::Request(r),
            _ = term.recv() => Next::Stop,
            _ = int.recv() => Next::Stop,
        };
        match next {
            Next::Stop => break,
            Next::Notice(None) => return Err(anyhow!("the sync loop stopped")),
            Next::Notice(Some(Notice::Revoked)) => {
                return Err(Exit::error(
                    Exit::DEVICE,
                    "the homeserver no longer accepts this device's login",
                ));
            }
            Next::Notice(Some(Notice::Synced(ok))) => holder.synced = ok,
            Next::Notice(Some(n)) => on_notice(&mut holder, &mut bridge, n).await,
            Next::Conn(Err(e)) => log(format!("accepting a connection: {e}")),
            Next::Conn(Ok(stream)) => {
                if !allowed(&cfg, &stream) {
                    log("refused a connection from another account");
                    continue;
                }
                let (read, mut write) = stream.into_split();
                if bridge.is_some() {
                    let busy = serde_json::to_vec(&FromKeyholder::Error {
                        code: "busy".into(),
                        message: "another bridge is connected".into(),
                        request: None,
                    })?;
                    let _ = tokio::io::AsyncWriteExt::write_all(
                        &mut write,
                        &[busy, b"\n".to_vec()].concat(),
                    )
                    .await;
                    continue;
                }
                match tokio::time::timeout(
                    Duration::from_secs(10),
                    Session::accept(read, write, &holder),
                )
                .await
                {
                    Ok(Ok(mut session)) => {
                        log("the bridge connected");
                        let caught_up = async {
                            // What can be delivered now needs no notice.
                            let untold = holder.store.notices()?;
                            catch_up_all(&mut holder, &mut session).await?;
                            holder.tell_again(untold, &mut session).await
                        };
                        match caught_up.await {
                            Ok(()) => bridge = Some(session),
                            Err(e) if is_closed(&e) => log("the bridge disconnected"),
                            Err(e) => {
                                log(format!("{e:#}"));
                                bridge = Some(session);
                            }
                        }
                    }
                    Ok(Err(e)) => log(format!("a bridge was refused: {e}")),
                    Err(_) => log("a bridge did not say hello in time"),
                }
            }
            Next::Request(Ok(incoming)) => {
                let session = bridge.as_mut().expect("a request needs a bridge");
                if let Err(e) = session.handle(incoming, &mut holder).await {
                    log(format!("the bridge disconnected: {e}"));
                    bridge = None;
                }
            }
            Next::Request(Err(e)) => {
                log(format!("the bridge disconnected: {e}"));
                bridge = None;
            }
        }
    }

    // Before stopping, upload any room keys not yet in key backup.
    log("stopping: uploading room keys to key backup");
    let _ = tokio::time::timeout(
        Duration::from_secs(30),
        client.encryption().backups().wait_for_steady_state(),
    )
    .await;
    Ok(())
}
