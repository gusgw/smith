//! The key holder: holds one agent's Matrix identity and keys, outside the
//! agent's box, and serves the bridge over a local socket with the protocol
//! in docs/protocol.md.
//!
//! The program's name is never written here; it comes from the environment
//! variable `KEYHOLDER_PROGRAM_NAME`, which the service unit sets from the
//! single definition in the Go code.
//!
//! Commands:
//!   login USER DEVICE-NAME       log in (password on standard input), set up
//!                                cross-signing, key backup and recovery, and
//!                                print the recovery key once
//!   trust OWNER                  record and verify the owner's identity;
//!                                stands in for the emoji comparison for now
//!   recover USER DEVICE-NAME OWNER
//!                                after losing the store: log in again
//!                                (password, then the recovery key, on
//!                                standard input) and restore the keys
//!   devices                      list the account's devices as JSON lines
//!   others                       sign out every other device of the account
//!                                (password on standard input), as when the
//!                                agent has moved to this machine
//!   seal SHA256                  seal the archive of that digest with the
//!                                agent's identity, offline
//!   rooms                        the granted rooms' states as the owner
//!                                accepted them, offline
//!   adopt                        take those states over, from standard
//!                                input, for rooms not yet seen
//!   logout                       sign this device out
//!   whoami                       the account, device and owner, offline
//!   invites OWNER                list the agent's invitations as JSON lines
//!   verify OWNER                 join the granted room and compare emoji
//!                                with the owner, who starts it in Element
//!   run                          serve the bridge
//!
//! Settings come from the environment, which the service unit sets:
//! KEYHOLDER_STATE_DIR, KEYHOLDER_HOMESERVER, KEYHOLDER_SOCKET (unless
//! systemd passes the socket), KEYHOLDER_BRIDGE_UID, KEYHOLDER_ROOMS_FILE,
//! KEYHOLDER_ACCEPTED_FILE, KEYHOLDER_IDENTITY_FILE, KEYHOLDER_SHARED_FILE,
//! KEYHOLDER_PASSPHRASE_FILE (or the systemd credential "passphrase"), and the
//! tuning values read in `Config::from_env`.

// matrix-sdk's futures are deep; its documentation asks for this. Rust
// 1.97 cannot prove that they may move between threads without it, though
// later releases can.
#![recursion_limit = "256"]

mod audit;
mod files;
mod holder;
mod moving;
mod serve;
mod setup;
mod shared;
mod watch;

use anyhow::{Context, Result, anyhow, bail};
use keyholder::store::Store;
use matrix_sdk::{
    Client,
    authentication::matrix::MatrixSession,
    encryption::{BackupDownloadStrategy, EncryptionSettings, recovery::RecoveryError},
    ruma::{
        DeviceId, OwnedDeviceId, UserId,
        api::{client::uiaa, error::ErrorKind},
    },
};
use matrix_sdk_base::crypto::{CollectStrategy, DecryptionSettings, TrustRequirement};
use serde_json::json;
use std::{
    env,
    os::unix::fs::PermissionsExt,
    path::PathBuf,
    process::ExitCode,
    time::{Duration, SystemTime, UNIX_EPOCH},
};

pub(crate) fn program_name() -> String {
    env::var("KEYHOLDER_PROGRAM_NAME").unwrap_or_else(|_| "keyholder".to_string())
}

/// Logs a line to standard error, which the journal keeps. Callers never
/// pass message text.
pub(crate) fn log(msg: impl std::fmt::Display) {
    eprintln!("{}: {}", program_name(), msg);
}

pub(crate) fn now() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs() as i64)
        .unwrap_or(0)
}

/// Fixed exit codes, on which systemd does not restart the service; the
/// command line shows their meaning in `status`.
#[derive(Debug)]
pub(crate) struct Exit {
    pub code: u8,
    pub reason: String,
}

impl Exit {
    /// The configuration is missing, malformed or unsafe.
    pub const CONFIG: u8 = 78;
    /// The store cannot be opened or read.
    pub const STORE: u8 = 74;
    /// The device has been signed out, or is not cross-signed.
    pub const DEVICE: u8 = 77;
    /// Another copy holds this identity.
    pub const LOCKED: u8 = 75;

    pub fn error(code: u8, reason: impl Into<String>) -> anyhow::Error {
        anyhow::Error::new(Exit {
            code,
            reason: reason.into(),
        })
    }
}

impl std::fmt::Display for Exit {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.reason)
    }
}

impl std::error::Error for Exit {}

#[derive(Clone, Copy, Debug, PartialEq)]
pub(crate) enum TrustMode {
    /// The library decrypts everything; the key holder checks trust.
    Check,
    /// The library refuses to decrypt messages from devices that are not
    /// cross-signed; the key holder still checks the owner's identity.
    Strict,
}

#[derive(Clone, Debug)]
pub(crate) struct Config {
    pub state_dir: PathBuf,
    pub homeserver: String,
    pub passphrase: String,
    pub rooms_file: PathBuf,
    /// Room changes the owner has accepted, written by the root service.
    pub accepted_file: PathBuf,
    /// The owner's identity as another agent on this machine confirmed it by
    /// emoji, written by the root service (Holder::settle_identity).
    pub identity_file: PathBuf,
    /// The rooms shared between agents, and the agents that share each,
    /// written by the root service (shared.rs).
    pub shared_file: PathBuf,
    pub socket: Option<PathBuf>,
    pub bridge_uid: Option<u32>,
    pub trust: TrustMode,
    pub page: u32,
    pub retry: Duration,
    pub hold_alert: i64,
    pub give_up: i64,
    pub send_window: i64,
    /// The self-check: how often it runs, after how long a message counts
    /// as stuck, and how many pages of history it reads.
    pub audit_every: Duration,
    pub stuck_after: i64,
    pub audit_pages: u32,
    /// Files the owner sends: where they are left for the bridge, if
    /// anywhere, the largest taken, and how long fetching one may take.
    pub files_dir: Option<PathBuf>,
    pub max_file: u64,
    pub file_timeout: Duration,
    /// Where the bridge leaves files for the key holder to send, if
    /// anywhere.
    pub send_dir: Option<PathBuf>,
}

fn var(name: &str) -> Result<String> {
    env::var(name).map_err(|_| Exit::error(Exit::CONFIG, format!("{name} is not set")))
}

fn num(name: &str, default: i64) -> Result<i64> {
    match env::var(name) {
        Ok(v) => v
            .parse()
            .map_err(|_| Exit::error(Exit::CONFIG, format!("{name} is not a number"))),
        Err(_) => Ok(default),
    }
}

impl Config {
    fn from_env() -> Result<Config> {
        // A systemd credential is private to the service whatever its mode
        // shows: systemd gives it to root, with an access entry for the
        // service's account alone, whose mask appears as the group's bits.
        // A file named directly must be readable by this account only.
        let (passphrase_file, from_systemd) = match env::var("KEYHOLDER_PASSPHRASE_FILE") {
            Ok(p) => (PathBuf::from(p), false),
            Err(_) => (
                PathBuf::from(var("CREDENTIALS_DIRECTORY")?).join("passphrase"),
                true,
            ),
        };
        let meta = std::fs::metadata(&passphrase_file).map_err(|e| {
            Exit::error(
                Exit::CONFIG,
                format!("reading {}: {e}", passphrase_file.display()),
            )
        })?;
        let others = if from_systemd { 0o007 } else { 0o077 };
        if meta.permissions().mode() & others != 0 {
            return Err(Exit::error(
                Exit::CONFIG,
                format!(
                    "{} can be read by others; make it readable only by this account (chmod 600)",
                    passphrase_file.display()
                ),
            ));
        }
        let passphrase = std::fs::read_to_string(&passphrase_file)
            .with_context(|| format!("reading {}", passphrase_file.display()))?
            .trim()
            .to_string();
        if passphrase.is_empty() {
            return Err(Exit::error(Exit::CONFIG, "the store passphrase is empty"));
        }
        let state_dir = PathBuf::from(var("KEYHOLDER_STATE_DIR")?);
        Ok(Config {
            rooms_file: env::var("KEYHOLDER_ROOMS_FILE")
                .map(PathBuf::from)
                .unwrap_or_else(|_| state_dir.join("rooms")),
            accepted_file: env::var("KEYHOLDER_ACCEPTED_FILE")
                .map(PathBuf::from)
                .unwrap_or_else(|_| state_dir.join("accepted")),
            identity_file: env::var("KEYHOLDER_IDENTITY_FILE")
                .map(PathBuf::from)
                .unwrap_or_else(|_| state_dir.join("identity")),
            shared_file: env::var("KEYHOLDER_SHARED_FILE")
                .map(PathBuf::from)
                .unwrap_or_else(|_| state_dir.join("shared")),
            socket: env::var("KEYHOLDER_SOCKET").ok().map(PathBuf::from),
            bridge_uid: match env::var("KEYHOLDER_BRIDGE_UID") {
                Ok(v) => Some(v.parse().map_err(|_| {
                    Exit::error(Exit::CONFIG, "KEYHOLDER_BRIDGE_UID is not a user id")
                })?),
                Err(_) => None,
            },
            state_dir,
            homeserver: var("KEYHOLDER_HOMESERVER")?,
            passphrase,
            trust: match env::var("KEYHOLDER_TRUST").as_deref() {
                Ok("strict") => TrustMode::Strict,
                Ok("check") | Err(_) => TrustMode::Check,
                Ok(other) => {
                    return Err(Exit::error(
                        Exit::CONFIG,
                        format!("KEYHOLDER_TRUST must be check or strict, not {other}"),
                    ));
                }
            },
            page: num("KEYHOLDER_PAGE", 50)? as u32,
            retry: Duration::from_secs(num("KEYHOLDER_RETRY_SECS", 60)? as u64),
            hold_alert: num("KEYHOLDER_HOLD_ALERT_SECS", 120)?,
            give_up: num("KEYHOLDER_GIVE_UP_SECS", 7 * 24 * 3600)?,
            send_window: num("KEYHOLDER_SEND_WINDOW_SECS", 24 * 3600)?,
            audit_every: Duration::from_secs(num("KEYHOLDER_AUDIT_SECS", 600)? as u64),
            stuck_after: num("KEYHOLDER_STUCK_SECS", 900)?,
            audit_pages: num("KEYHOLDER_AUDIT_PAGES", 10)? as u32,
            files_dir: files::dir_from_env(),
            max_file: num("KEYHOLDER_MAX_FILE_BYTES", 25 << 20)? as u64,
            file_timeout: Duration::from_secs(num("KEYHOLDER_FILE_SECS", 120)? as u64),
            send_dir: env::var("KEYHOLDER_SEND_DIR").ok().map(PathBuf::from),
        })
    }
}

pub(crate) async fn build_client(cfg: &Config, bootstrap: bool) -> Result<Client> {
    std::fs::create_dir_all(&cfg.state_dir)?;
    let trust = match cfg.trust {
        TrustMode::Check => TrustRequirement::Untrusted,
        TrustMode::Strict => TrustRequirement::CrossSigned,
    };
    Client::builder()
        .homeserver_url(&cfg.homeserver)
        // The configured homeserver is used as given, never replaced by the
        // address the server suggests at log-in.
        .respect_login_well_known(false)
        .sqlite_store(cfg.state_dir.join("sdk"), Some(&cfg.passphrase))
        .with_encryption_settings(EncryptionSettings {
            auto_enable_cross_signing: bootstrap,
            backup_download_strategy: BackupDownloadStrategy::AfterDecryptionFailure,
            auto_enable_backups: bootstrap,
        })
        // Room keys go only to devices their owners have cross-signed.
        .with_room_key_recipient_strategy(CollectStrategy::IdentityBasedStrategy)
        .with_decryption_settings(DecryptionSettings {
            sender_device_trust_requirement: trust,
        })
        .build()
        .await
        .map_err(|e| Exit::error(Exit::STORE, format!("opening the store: {e}")))
}

pub(crate) fn open_store(cfg: &Config) -> Result<Store> {
    std::fs::create_dir_all(&cfg.state_dir)?;
    Store::open(&cfg.state_dir.join("keyholder.sqlite3")).map_err(|e| {
        Exit::error(
            Exit::STORE,
            format!("opening the key holder's records: {e}"),
        )
    })
}

pub(crate) async fn restore(cfg: &Config, store: &Store) -> Result<Client> {
    let session: MatrixSession = serde_json::from_str(
        &store
            .get("session")?
            .ok_or_else(|| Exit::error(Exit::CONFIG, "not logged in; run login first"))?,
    )?;
    let client = build_client(cfg, false).await?;
    client
        .restore_session(session)
        .await
        .map_err(|e| Exit::error(Exit::STORE, format!("restoring the session: {e}")))?;
    client
        .encryption()
        .wait_for_e2ee_initialization_tasks()
        .await;
    Ok(client)
}

pub(crate) fn read_stdin_line() -> Result<String> {
    let mut line = String::new();
    std::io::stdin().read_line(&mut line)?;
    Ok(line.trim_end_matches(['\r', '\n']).to_string())
}

/// Set in the store from a login's first moment until its recovery key has
/// been shown. A login cut short is not done: the agent would work, and its
/// owner would never have been given the key to recover it with.
const LOGIN_BEGUN: &str = "login begun";

/// Removes what a login that will not be finished has left: the Matrix
/// library's store and, if the homeserver can be reached, the device.
async fn undo_login(cfg: &Config, store: &Store, client: Option<Client>) -> Result<()> {
    if let Some(client) = client {
        if let Err(e) = client.matrix_auth().logout().await {
            log(format!("signing the unfinished device out: {e}"));
        }
        drop(client);
    }
    std::fs::remove_dir_all(cfg.state_dir.join("sdk")).ok();
    store.remove("session")?;
    store.remove(LOGIN_BEGUN)
}

async fn login(cfg: &Config, user: &str, device_name: &str) -> Result<()> {
    let password = read_stdin_line()?;
    let store = open_store(cfg)?;
    let begun = store.get(LOGIN_BEGUN)?.is_some();
    match store.get("session")? {
        Some(_) if !begun => bail!("already logged in"),
        Some(_) => {
            // Cut short after the device was made. If its identity is
            // there too, only the recovery key is missing.
            let client = restore(cfg, &store).await?;
            if signed_up(&client).await {
                return show_recovery_key(&store, &client).await;
            }
            undo_login(cfg, &store, Some(client)).await?;
        }
        None => undo_login(cfg, &store, None).await?,
    }
    let client = build_client(cfg, true).await?;
    client
        .matrix_auth()
        .login_username(user, &password)
        .initial_device_display_name(device_name)
        .await?;
    let session = client
        .matrix_auth()
        .session()
        .ok_or_else(|| anyhow!("no session after login"))?;
    store.set(LOGIN_BEGUN, "1")?;
    store.set("session", &serde_json::to_string(&session)?)?;
    client
        .encryption()
        .wait_for_e2ee_initialization_tasks()
        .await;
    if !signed_up(&client).await {
        // The account has an identity already, as when the agent was made
        // before, and a new device cannot sign itself without the recovery
        // key. The device is signed out again and nothing is kept, so that
        // the command line can recover the identity instead.
        let me = session.meta.user_id.clone();
        let has_identity = client
            .encryption()
            .request_user_identity(&me)
            .await?
            .is_some();
        undo_login(cfg, &store, Some(client)).await?;
        if has_identity {
            println!("{}", json!({"has_identity": true, "user_id": me}));
            bail!("the account already has an identity: recover it with its recovery key");
        }
        bail!("cross-signing was not set up");
    }
    show_recovery_key(&store, &client).await
}

/// Whether this device has set up the account's identity.
async fn signed_up(client: &Client) -> bool {
    client
        .encryption()
        .cross_signing_status()
        .await
        .is_some_and(|s| s.is_complete())
}

/// The last step of a login: makes the recovery key and shows it. A key
/// that was made and never shown, because the connection broke, is
/// replaced.
async fn show_recovery_key(store: &Store, client: &Client) -> Result<()> {
    let recovery = client.encryption().recovery();
    let mut tries = 0;
    let key = loop {
        tries += 1;
        match recovery.enable().await {
            Ok(key) => break key,
            Err(e) if tries == 5 => {
                return Err(e).context(
                    "making the recovery key; run the command again, and it goes on from here",
                );
            }
            Err(RecoveryError::BackupExistsOnServer) => {
                recovery.disable().await.context("replacing the backup")?;
            }
            Err(e) => {
                log(format!("making the recovery key: {e}; trying again"));
                tokio::time::sleep(Duration::from_secs(2)).await;
            }
        }
    };
    let meta = client
        .session_meta()
        .ok_or_else(|| anyhow!("no session after login"))?;
    record_own_identity(client, store).await?;
    println!(
        "{}",
        json!({"user_id": meta.user_id, "device_id": meta.device_id, "recovery_key": key})
    );
    store.remove(LOGIN_BEGUN)
}

async fn trust(cfg: &Config, owner: &str) -> Result<()> {
    let store = open_store(cfg)?;
    let client = restore(cfg, &store).await?;
    let owner_id = UserId::parse(owner)?;
    let identity = client
        .encryption()
        .request_user_identity(&owner_id)
        .await?
        .ok_or_else(|| anyhow!("{owner} has no cross-signing identity"))?;
    identity.verify().await?;
    store.set("owner", owner_id.as_str())?;
    println!("{}", json!({"owner": owner_id, "verified": true}));
    Ok(())
}

/// After the store is lost: a new login, then the cross-signing keys and the
/// key-backup key restored from the account's secret storage with the
/// recovery key. Restoring signs the new device. Room keys come back from
/// key backup as messages need them.
async fn recover(cfg: &Config, user: &str, device_name: &str, owner: &str) -> Result<()> {
    let password = read_stdin_line()?;
    let recovery_key = read_stdin_line()?;
    let store = open_store(cfg)?;
    if store.get("session")?.is_some() && store.get(LOGIN_BEGUN)?.is_none() {
        bail!("this store still has a session; recover only replaces a lost store");
    }
    // Nothing is kept of an attempt that does not succeed, such as one with
    // a mistyped key, so that the next begins as the first did.
    undo_login(cfg, &store, None).await?;
    let client = build_client(cfg, false).await?;
    client
        .matrix_auth()
        .login_username(user, &password)
        .initial_device_display_name(device_name)
        .await?;
    match recovered(&client, &recovery_key).await {
        Ok(session) => {
            record_own_identity(&client, &store).await?;
            finish_recovery(&store, owner, &session)
        }
        Err(e) => {
            undo_login(cfg, &store, Some(client)).await?;
            Err(e)
        }
    }
}

/// Restores the account's identity to a device just logged in, and returns
/// its session once the homeserver shows the device as signed.
async fn recovered(client: &Client, recovery_key: &str) -> Result<MatrixSession> {
    client
        .encryption()
        .wait_for_e2ee_initialization_tasks()
        .await;
    let session = client
        .matrix_auth()
        .session()
        .ok_or_else(|| anyhow!("no session after login"))?;
    client
        .encryption()
        .recovery()
        .recover(recovery_key)
        .await
        .context("restoring from the recovery key")?;
    // Restoring imports the self-signing key; sign this device with it if
    // that has not happened yet, then read the result back from the server.
    if let Some(own) = client.encryption().get_own_device().await?
        && !own.is_cross_signed_by_owner()
    {
        own.verify().await.context("signing the recovered device")?;
    }
    // The signature is uploaded with the client's queued requests, which go
    // out during a sync, and reaches the local copy of the device only when
    // the account's keys are fetched again; so do both until it shows.
    let me = client
        .user_id()
        .ok_or_else(|| anyhow!("no user"))?
        .to_owned();
    let mut signed = false;
    for _ in 0..40 {
        client
            .sync_once(matrix_sdk::config::SyncSettings::default().timeout(Duration::ZERO))
            .await?;
        client.encryption().request_user_identity(&me).await?;
        if client
            .encryption()
            .get_own_device()
            .await?
            .is_some_and(|d| d.is_cross_signed_by_owner())
        {
            signed = true;
            break;
        }
        tokio::time::sleep(Duration::from_millis(500)).await;
    }
    if !signed {
        bail!("the recovered device is not cross-signed");
    }
    Ok(session)
}

/// Records a recovery that has succeeded.
fn finish_recovery(store: &Store, owner: &str, session: &MatrixSession) -> Result<()> {
    let owner_id = UserId::parse(owner)?;
    store.set("owner", owner_id.as_str())?;
    // Messages from before this moment are refused: they may have been
    // dealt with before the store was lost.
    let now_ms = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_millis() as i64)
        .unwrap_or(0);
    store.set("recovered_at_ms", &now_ms.to_string())?;
    store.set("session", &serde_json::to_string(session)?)?;
    println!(
        "{}",
        json!({"user_id": session.meta.user_id, "device_id": session.meta.device_id, "recovered": true})
    );
    Ok(())
}

/// Signs the agent's device out of the homeserver, as when the agent is
/// removed, so that no dead device is left on its account. It needs no
/// password: the device signs itself out with its own session. A device
/// that the homeserver no longer knows is signed out already, as when the
/// agent has moved to another machine, whose new device signed this one
/// out.
async fn logout(cfg: &Config) -> Result<()> {
    let store = open_store(cfg)?;
    if store.get("session")?.is_none() {
        println!("{}", json!({"logged_out": false}));
        return Ok(());
    }
    let client = restore(cfg, &store).await?;
    match client.matrix_auth().logout().await {
        Ok(_) => println!("{}", json!({"logged_out": true})),
        Err(e)
            if matches!(
                e.client_api_error_kind(),
                Some(ErrorKind::UnknownToken { .. })
            ) =>
        {
            println!("{}", json!({"logged_out": true, "already": true}))
        }
        Err(e) => return Err(e).context("signing the device out"),
    }
    Ok(())
}

/// The account's devices but this one, as the homeserver lists them.
async fn other_devices(client: &Client, own: &DeviceId) -> Result<Vec<OwnedDeviceId>> {
    let all = client.devices().await?.devices;
    Ok(all
        .into_iter()
        .map(|d| d.device_id)
        .filter(|d| d != own)
        .collect())
}

/// Signs out every other device of the agent's account, with the account's
/// password from standard input, which the homeserver asks for again
/// before it deletes a device. An agent's account is used for nothing but
/// the agent, so any other device is an older copy of it: one left on the
/// machine it moved from, or brought back from a backup of that machine, or
/// made by importing the same archive twice. Once signed out, no such copy
/// can read a message or send one, and its key holder stops for good.
async fn sign_out_others(cfg: &Config) -> Result<()> {
    let password = read_stdin_line()?;
    let store = open_store(cfg)?;
    let client = restore(cfg, &store).await?;
    let (Some(own), Some(user)) = (client.device_id(), client.user_id()) else {
        bail!("not logged in");
    };
    let (own, user) = (own.to_owned(), user.to_owned());
    let found = other_devices(&client, &own).await?;
    let mut failed = None;
    if !found.is_empty() {
        // The first request is always refused, with the session to answer
        // in; the second carries the password. A homeserver that asks
        // again after that has not taken the password.
        if let Err(e) = client.delete_devices(&found, None).await {
            let auth = e.as_uiaa_response().map(|info| {
                let mut auth = uiaa::Password::new(
                    uiaa::UserIdentifier::Matrix(uiaa::MatrixUserIdentifier::new(user.to_string())),
                    password,
                );
                auth.session = info.session.clone();
                uiaa::AuthData::Password(auth)
            });
            failed = match auth {
                None => Some(anyhow!(e)),
                Some(auth) => match client.delete_devices(&found, Some(auth)).await {
                    Ok(_) => None,
                    Err(e) if e.as_uiaa_response().is_some() => Some(anyhow!(
                        "the homeserver did not accept the account's password for this"
                    )),
                    Err(e) => Some(anyhow!(e)),
                },
            };
        }
    }
    // The homeserver's own list says whether they are gone.
    let left = other_devices(&client, &own).await?;
    println!(
        "{}",
        json!({"others": found, "left": left, "signed_out": left.is_empty()})
    );
    match (left.is_empty(), failed) {
        (true, _) => Ok(()),
        (false, Some(e)) => Err(e.context("signing out the account's other devices")),
        (false, None) => bail!("the homeserver still lists the account's other devices"),
    }
}

/// Reports the account, the device and the recorded owner, if any, without
/// reaching the homeserver, so that the command line can resume an
/// interrupted set-up. A login that was cut short is not reported as one.
/// Where the store keeps the public master key of the owner's identity that
/// this agent has confirmed.
pub(crate) const CONFIRMED: &str = "owner identity";

/// Where the store keeps the public master key of the agent's own identity,
/// which the root service hands to the agents it shares a room with.
pub(crate) const OWN: &str = "own identity";

/// Records the agent's own identity, as this device holds it, so that
/// `whoami` can tell it without reaching the homeserver.
pub(crate) async fn record_own_identity(client: &Client, store: &Store) -> Result<()> {
    let Some(me) = client.user_id() else {
        return Ok(());
    };
    let identity = client.encryption().get_user_identity(me).await?;
    if let Some(key) = identity.as_ref().and_then(holder::master)
        && store.get(OWN)?.as_deref() != Some(&key)
    {
        store.set(OWN, &key)?;
    }
    Ok(())
}

fn whoami(cfg: &Config) -> Result<()> {
    let store = open_store(cfg)?;
    let session: Option<MatrixSession> = store
        .get("session")?
        .filter(|_| store.get(LOGIN_BEGUN).is_ok_and(|b| b.is_none()))
        .map(|s| serde_json::from_str(&s))
        .transpose()?;
    println!(
        "{}",
        json!({
            "logged_in": session.is_some(),
            "user_id": session.as_ref().map(|s| s.meta.user_id.to_string()),
            "device_id": session.as_ref().map(|s| s.meta.device_id.to_string()),
            "owner": store.get("owner")?,
            // The public key of the owner's identity that this agent has
            // confirmed, for the root service to hand to other agents.
            "identity": store.get(CONFIRMED)?,
            // The public key of the agent's own identity, for the root
            // service to hand to the agents it shares a room with.
            "self": store.get(OWN)?,
        })
    );
    Ok(())
}

async fn devices(cfg: &Config) -> Result<()> {
    let store = open_store(cfg)?;
    let client = restore(cfg, &store).await?;
    let own = client.device_id().map(|d| d.to_string());
    for d in client.devices().await?.devices {
        println!(
            "{}",
            json!({
                "device_id": d.device_id, "name": d.display_name,
                "last_seen_ts": d.last_seen_ts, "this": Some(d.device_id.to_string()) == own,
            })
        );
    }
    Ok(())
}

/// The release's version, which the build gives in KEYHOLDER_VERSION, or
/// the crate's own when built without it.
fn program_version() -> &'static str {
    option_env!("KEYHOLDER_VERSION").unwrap_or(env!("CARGO_PKG_VERSION"))
}

#[tokio::main]
async fn main() -> ExitCode {
    let args: Vec<String> = env::args().skip(1).collect();
    if args.first().map(String::as_str) == Some("--version") {
        println!("{} {}", program_name(), program_version());
        return ExitCode::SUCCESS;
    }
    let result = async {
        let cfg = Config::from_env()?;
        match args
            .iter()
            .map(String::as_str)
            .collect::<Vec<_>>()
            .as_slice()
        {
            ["login", user, device_name] => login(&cfg, user, device_name).await,
            ["trust", owner] => trust(&cfg, owner).await,
            ["recover", user, device_name, owner] => {
                recover(&cfg, user, device_name, owner).await
            }
            ["devices"] => devices(&cfg).await,
            ["others"] => sign_out_others(&cfg).await,
            ["seal", digest] => moving::seal(&cfg, digest).await,
            ["rooms"] => moving::rooms(&cfg),
            ["adopt"] => moving::adopt(&cfg),
            ["logout"] => logout(&cfg).await,
            ["whoami"] => whoami(&cfg),
            ["invites", owner] => setup::invites(&cfg, owner).await,
            ["verify", owner] => setup::verify(&cfg, owner).await,
            ["run"] => {
                // The version this key holder runs, for status and the
                // doctor to compare.
                std::fs::create_dir_all(&cfg.state_dir)?;
                std::fs::write(cfg.state_dir.join("version"), format!("{}\n", program_version()))?;
                serve::run(cfg).await
            }
            _ => Err(Exit::error(
                Exit::CONFIG,
                "usage: login USER DEVICE-NAME | trust OWNER | recover USER DEVICE-NAME OWNER | devices | others | seal SHA256 | rooms | adopt | logout | whoami | invites OWNER | verify OWNER | run",
            )),
        }
    }
    .await;
    match result {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            log(format!("{e:#}"));
            match e.downcast_ref::<Exit>() {
                Some(exit) => ExitCode::from(exit.code),
                None => ExitCode::FAILURE,
            }
        }
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn name_defaults_without_environment() {
        // The variable is unset in tests unless a test sets it.
        if std::env::var("KEYHOLDER_PROGRAM_NAME").is_err() {
            assert_eq!(super::program_name(), "keyholder");
        }
    }
}
