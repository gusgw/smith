//! Test harness for the key holder: a scripted owner on the same Matrix
//! library, the key holder run as a separate process, and the misbehaving
//! proxy from test/proxy. The tests need the local test homeserver
//! (test/homeserver/start.sh); without it they print a note and pass.

#![allow(dead_code)]

use anyhow::{Context, Result, anyhow, bail};
use matrix_sdk::{
    Client, Room,
    attachment::AttachmentConfig,
    config::SyncSettings,
    encryption::EncryptionSettings,
    media::{MediaFormat, MediaRequestParameters},
    ruma::{
        OwnedDeviceId, OwnedEventId, OwnedRoomId, OwnedTransactionId, OwnedUserId, TransactionId,
        api::client::{message::send_message_event, room::create_room, room::get_room_event},
        events::{
            InitialStateEvent,
            room::{
                EncryptedFile, MediaSource, encryption::RoomEncryptionEventContent,
                message::RoomMessageEventContent,
            },
        },
        serde::Raw,
    },
};
use matrix_sdk_base::crypto::AttachmentEncryptor;
use serde_json::{Value, json};
use std::{
    path::{Path, PathBuf},
    process::Stdio,
    sync::atomic::{AtomicU32, Ordering},
    time::Duration,
};
use tokio::{
    io::{AsyncBufReadExt, AsyncWriteExt, BufReader},
    process::{Child, ChildStdin, Command},
    sync::{OnceCell, mpsc},
};

pub const WAIT: Duration = Duration::from_secs(90);

/// The test homeserver's address, or None if it is not running.
pub fn homeserver() -> Option<String> {
    match std::env::var("TEST_HOMESERVER_URL") {
        Ok(u) if !u.is_empty() => Some(u),
        _ => {
            eprintln!("TEST_HOMESERVER_URL is not set; skipping (run make test-matrix)");
            None
        }
    }
}

fn repo_root() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("../..")
}

static COUNTER: AtomicU32 = AtomicU32::new(0);

/// A user name not used before on this homeserver.
pub fn unique(prefix: &str) -> String {
    let n = COUNTER.fetch_add(1, Ordering::SeqCst);
    let t = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_millis();
    format!("{prefix}{}x{t}x{n}", std::process::id())
}

pub async fn register(user: &str, password: &str) -> Result<OwnedUserId> {
    let out = Command::new(repo_root().join("test/homeserver/register.sh"))
        .args([user, password])
        .output()
        .await?;
    if !out.status.success() {
        bail!("register {user}: {}", String::from_utf8_lossy(&out.stderr));
    }
    Ok(String::from_utf8(out.stdout)?.trim().try_into()?)
}

/// The scripted owner: one device of the owner's account.
pub struct Owner {
    pub client: Client,
    pub user: OwnedUserId,
    pub password: String,
    _dir: tempfile::TempDir,
}

impl Owner {
    /// Registers a new owner and logs in its first device, which sets up
    /// cross-signing and so is cross-signed.
    pub async fn new(url: &str) -> Result<Owner> {
        let name = unique("owner");
        let password = format!("pw-{name}");
        let user = register(&name, &password).await?;
        let owner = Owner::login(url, &user, &password, true).await?;
        Ok(owner)
    }

    /// Logs in another device of the same owner. It is not cross-signed
    /// until the first device signs it.
    pub async fn login(
        url: &str,
        user: &OwnedUserId,
        password: &str,
        first: bool,
    ) -> Result<Owner> {
        Owner::login_with(url, user, password, first, false).await
    }

    /// Registers a new owner whose client shares room keys only with
    /// devices their owners have cross-signed, as Element does with
    /// "exclude insecure devices" on.
    pub async fn new_strict(url: &str) -> Result<Owner> {
        let name = unique("owner");
        let password = format!("pw-{name}");
        let user = register(&name, &password).await?;
        Owner::login_with(url, &user, &password, true, true).await
    }

    pub async fn login_with(
        url: &str,
        user: &OwnedUserId,
        password: &str,
        first: bool,
        strict: bool,
    ) -> Result<Owner> {
        let dir = tempfile::tempdir()?;
        let mut builder = Client::builder()
            .homeserver_url(url)
            .sqlite_store(dir.path(), None)
            .with_encryption_settings(EncryptionSettings {
                auto_enable_cross_signing: first,
                ..Default::default()
            });
        if strict {
            builder = builder.with_room_key_recipient_strategy(
                matrix_sdk_base::crypto::CollectStrategy::IdentityBasedStrategy,
            );
        }
        let client = builder.build().await?;
        client
            .matrix_auth()
            .login_username(user.localpart(), password)
            .initial_device_display_name(if first {
                "owner first device"
            } else {
                "owner new device"
            })
            .await?;
        client
            .encryption()
            .wait_for_e2ee_initialization_tasks()
            .await;
        let sync = client.clone();
        tokio::spawn(async move {
            let _ = sync
                .sync(SyncSettings::default().timeout(Duration::from_secs(5)))
                .await;
        });
        Ok(Owner {
            client,
            user: user.clone(),
            password: password.to_string(),
            _dir: dir,
        })
    }

    pub fn device_id(&self) -> OwnedDeviceId {
        self.client.device_id().unwrap().to_owned()
    }

    pub async fn create_room(&self, invite: &OwnedUserId) -> Result<OwnedRoomId> {
        self.create_room_for(std::slice::from_ref(invite)).await
    }

    /// Makes an encrypted room and invites each of these accounts to it, as
    /// for a room shared between agents.
    pub async fn create_room_for(&self, invite: &[OwnedUserId]) -> Result<OwnedRoomId> {
        let mut req = create_room::v3::Request::new();
        req.invite = invite.to_vec();
        req.initial_state = vec![
            InitialStateEvent::with_empty_state_key(
                RoomEncryptionEventContent::with_recommended_defaults(),
            )
            .to_raw_any(),
        ];
        let room = self.client.create_room(req).await?;
        Ok(room.room_id().to_owned())
    }

    async fn room(&self, room: &OwnedRoomId) -> Result<Room> {
        for _ in 0..100 {
            if let Some(r) = self.client.get_room(room) {
                return Ok(r);
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        Err(anyhow!("owner never saw {room}"))
    }

    /// Waits until the agent has joined, so that it receives the room key.
    pub async fn wait_joined(&self, room: &OwnedRoomId, agent: &OwnedUserId) -> Result<()> {
        let r = self.room(room).await?;
        for _ in 0..600 {
            if let Ok(Some(m)) = r.get_member_no_sync(agent).await
                && m.membership() == &matrix_sdk::ruma::events::room::member::MembershipState::Join
            {
                return Ok(());
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        Err(anyhow!("{agent} never joined {room}"))
    }

    pub async fn send(&self, room: &OwnedRoomId, text: &str) -> Result<OwnedEventId> {
        let r = self.room(room).await?;
        Ok(r.send(RoomMessageEventContent::text_plain(text))
            .await?
            .response
            .event_id)
    }

    /// Sends a message that mentions these accounts, as Element does when
    /// the owner picks a name from its list.
    pub async fn send_to(
        &self,
        room: &OwnedRoomId,
        text: &str,
        mentions: &[&OwnedUserId],
    ) -> Result<OwnedEventId> {
        self.send_content(
            room,
            json!({"msgtype": "m.text", "body": text, "m.mentions": {"user_ids": mentions}}),
        )
        .await
    }

    /// Leaves a room.
    pub async fn leave(&self, room: &OwnedRoomId) -> Result<()> {
        self.room(room).await?.leave().await?;
        Ok(())
    }

    /// Marks another user's identity as verified, as the emoji comparison
    /// would.
    pub async fn verify(&self, user: &OwnedUserId) -> Result<()> {
        let id = self
            .client
            .encryption()
            .request_user_identity(user)
            .await?
            .ok_or_else(|| anyhow!("{user} has no identity"))?;
        id.verify().await?;
        Ok(())
    }

    /// Opens an encrypted direct-message room with another user, as Element
    /// does for "Start chat".
    pub async fn create_dm(&self, user: &OwnedUserId) -> Result<OwnedRoomId> {
        Ok(self.client.create_dm(user).await?.room_id().to_owned())
    }

    /// Marks a room as the direct chat with its other member, and waits until
    /// this client knows it. Asked to verify before that, it would open a new
    /// room for it, which the agent is not granted and does not join.
    pub async fn make_direct(&self, room: &OwnedRoomId) -> Result<()> {
        let room = self
            .client
            .get_room(room)
            .ok_or_else(|| anyhow!("not in the room"))?;
        room.set_is_direct(true).await?;
        let deadline = tokio::time::Instant::now() + WAIT;
        while room.direct_targets().is_empty() {
            if tokio::time::Instant::now() > deadline {
                bail!("the room was not marked as a direct chat");
            }
            tokio::time::sleep(Duration::from_millis(50)).await;
        }
        Ok(())
    }

    /// Plays the owner's part of the emoji comparison: requests it, accepts
    /// the agent's comparison, and returns the emoji once keys are
    /// exchanged, with the comparison to confirm.
    pub async fn start_verification(
        &self,
        user: &OwnedUserId,
    ) -> Result<(
        Vec<String>,
        matrix_sdk::encryption::verification::SasVerification,
    )> {
        use futures_util::StreamExt;
        use matrix_sdk::encryption::verification::{
            SasState, Verification, VerificationRequestState,
        };
        let identity = self
            .client
            .encryption()
            .request_user_identity(user)
            .await?
            .ok_or_else(|| anyhow!("{user} has no identity"))?;
        let request = identity.request_verification().await?;
        let mut changes = Box::pin(request.changes());
        // As Element does, the owner starts the comparison once the agent is
        // ready.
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
                VerificationRequestState::Cancelled(info) => bail!("cancelled: {}", info.reason()),
                _ => {}
            }
            tokio::time::timeout(WAIT, changes.next())
                .await?
                .ok_or_else(|| anyhow!("request ended"))?;
        };
        if !sas.we_started() {
            sas.accept().await?;
        }
        let mut sas_changes = Box::pin(sas.changes());
        loop {
            if let SasState::KeysExchanged { .. } = sas.state() {
                break;
            }
            tokio::time::timeout(WAIT, sas_changes.next())
                .await?
                .ok_or_else(|| anyhow!("comparison ended"))?;
        }
        let emoji = sas
            .emoji()
            .ok_or_else(|| anyhow!("no emoji"))?
            .iter()
            .map(|e| e.symbol.to_string())
            .collect();
        Ok((emoji, sas))
    }

    /// Waits until this client knows a device of another user, so that it
    /// shares room keys with it.
    pub async fn wait_for_device(&self, user: &OwnedUserId, device: &str) -> Result<()> {
        for _ in 0..600 {
            let devices = self.client.encryption().get_user_devices(user).await?;
            if devices.devices().any(|d| d.device_id().as_str() == device) {
                return Ok(());
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        Err(anyhow!("never saw {user}'s device {device}"))
    }

    /// Cross-signs another device of the owner, with this device's keys.
    pub async fn cross_sign(&self, device: &OwnedDeviceId) -> Result<()> {
        for _ in 0..300 {
            if let Some(d) = self
                .client
                .encryption()
                .get_device(&self.user, device)
                .await?
            {
                d.verify().await?;
                return Ok(());
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        Err(anyhow!("never saw device {device}"))
    }

    /// Sends a copy of an earlier encrypted event as a new event, as a
    /// hostile homeserver could.
    pub async fn replay(&self, room: &OwnedRoomId, event: &OwnedEventId) -> Result<OwnedEventId> {
        let raw = self
            .client
            .send(get_room_event::v3::Request::new(
                room.clone(),
                event.clone(),
            ))
            .await?
            .event;
        let content: Raw<_> = raw
            .get_field::<Raw<Value>>("content")?
            .ok_or_else(|| anyhow!("no content"))?
            .cast_unchecked();
        let req = send_message_event::v3::Request::new_raw(
            room.clone(),
            TransactionId::new(),
            "m.room.encrypted".into(),
            content,
        );
        Ok(self.client.send(req).await?.event_id)
    }

    /// Sends a file as Element does: encrypted, uploaded, and named in an
    /// encrypted message that carries its key and hash.
    pub async fn send_file(
        &self,
        room: &OwnedRoomId,
        name: &str,
        mime: &str,
        data: Vec<u8>,
    ) -> Result<OwnedEventId> {
        let r = self.room(room).await?;
        Ok(
            r.send_attachment(name, &mime.parse()?, data, AttachmentConfig::new())
                .await?
                .event_id,
        )
    }

    /// Encrypts and uploads a file without sending a message for it, and
    /// returns what a message would say of it: its address, key and hash.
    pub async fn upload_encrypted(&self, data: &[u8]) -> Result<Value> {
        let mut plain = std::io::Cursor::new(data.to_vec());
        let mut encryptor = AttachmentEncryptor::new(&mut plain);
        let mut encrypted = Vec::new();
        std::io::Read::read_to_end(&mut encryptor, &mut encrypted)?;
        let mut file = serde_json::to_value(encryptor.finish())?;
        let uploaded = self
            .client
            .media()
            .upload(&"application/octet-stream".parse()?, encrypted, None)
            .await?;
        file["url"] = json!(uploaded.content_uri);
        Ok(file)
    }

    /// Sends an encrypted room message with any content.
    pub async fn send_content(&self, room: &OwnedRoomId, content: Value) -> Result<OwnedEventId> {
        self.send_event(room, "m.room.message", content).await
    }

    /// Sends an encrypted event of any type, such as a vote in a poll.
    pub async fn send_event(
        &self,
        room: &OwnedRoomId,
        kind: &str,
        content: Value,
    ) -> Result<OwnedEventId> {
        let r = self.room(room).await?;
        Ok(r.send_raw(kind, content).await?.response.event_id)
    }

    /// Sends a message without encryption, bypassing the library.
    pub async fn send_unencrypted(&self, room: &OwnedRoomId, text: &str) -> Result<OwnedEventId> {
        self.send_unencrypted_content(room, json!({"msgtype": "m.text", "body": text}))
            .await
    }

    /// Sends a room message unencrypted, with any content.
    pub async fn send_unencrypted_content(
        &self,
        room: &OwnedRoomId,
        content: Value,
    ) -> Result<OwnedEventId> {
        self.send_unencrypted_event(room, "m.room.message", content)
            .await
    }

    /// Sends an event of any type without encryption, bypassing the library.
    pub async fn send_unencrypted_event(
        &self,
        room: &OwnedRoomId,
        kind: &str,
        content: Value,
    ) -> Result<OwnedEventId> {
        let content = Raw::new(&content)?.cast_unchecked();
        let req = send_message_event::v3::Request::new_raw(
            room.clone(),
            OwnedTransactionId::from(unique("t").as_str()),
            kind.into(),
            content,
        );
        Ok(self.client.send(req).await?.event_id)
    }

    /// Reads and decrypts an event, as the owner's Element would, waiting
    /// for the room key to arrive.
    /// Counts the messages in a room with this body, among its newest
    /// hundred events.
    pub async fn count(&self, room: &OwnedRoomId, body: &str) -> Result<usize> {
        let r = self.room(room).await?;
        let mut opts = matrix_sdk::room::MessagesOptions::backward();
        opts.limit = 100u32.into();
        let msgs = r.messages(opts).await?;
        Ok(msgs
            .chunk
            .iter()
            .filter(|ev| {
                ev.raw()
                    .get_field::<Value>("content")
                    .ok()
                    .flatten()
                    .and_then(|c| c.get("body").cloned())
                    == Some(Value::from(body))
            })
            .count())
    }

    pub async fn read(&self, room: &OwnedRoomId, event: &OwnedEventId) -> Result<Value> {
        let r = self.room(room).await?;
        let raw = self
            .client
            .send(get_room_event::v3::Request::new(
                room.clone(),
                event.clone(),
            ))
            .await?
            .event;
        for _ in 0..300 {
            let ev = r.decrypt_event(raw.cast_ref_unchecked(), None).await?;
            if ev.encryption_info().is_some() {
                return Ok(ev
                    .raw()
                    .get_field::<Value>("content")?
                    .unwrap_or(Value::Null));
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        Err(anyhow!("the owner could not decrypt {event}"))
    }

    /// Fetches and decrypts the file a message's content names, as the
    /// owner's Element would, checking it against its hash.
    pub async fn fetch_file(&self, content: &Value) -> Result<Vec<u8>> {
        let file: EncryptedFile = serde_json::from_value(content["file"].clone())?;
        let request = MediaRequestParameters {
            source: MediaSource::Encrypted(Box::new(file)),
            format: MediaFormat::File,
        };
        Ok(self
            .client
            .media()
            .get_media_content(&request, false)
            .await?)
    }
}

/// One agent's key holder: its state folder and settings.
pub struct KeyHolder {
    pub dir: tempfile::TempDir,
    pub homeserver: String,
    pub env: Vec<(String, String)>,
    pub user: Option<OwnedUserId>,
    pub password: Option<String>,
    pub recovery_key: Option<String>,
    pub device: Option<String>,
    /// Whether the bridge that connects says that it handles rooms shared
    /// between agents.
    pub shared: bool,
}

impl KeyHolder {
    pub fn new(homeserver: &str) -> Result<KeyHolder> {
        let dir = tempfile::tempdir()?;
        let pass = dir.path().join("passphrase");
        std::fs::write(&pass, "test store passphrase")?;
        std::fs::set_permissions(&pass, std::os::unix::fs::PermissionsExt::from_mode(0o600))?;
        std::fs::write(dir.path().join("rooms"), "")?;
        Ok(KeyHolder {
            dir,
            homeserver: homeserver.to_string(),
            env: vec![],
            user: None,
            password: None,
            recovery_key: None,
            device: None,
            shared: false,
        })
    }

    pub fn set(&mut self, key: &str, value: &str) {
        self.env.retain(|(k, _)| k != key);
        self.env.push((key.into(), value.into()));
    }

    fn command(&self, args: &[&str]) -> Command {
        // KEYHOLDER_BIN tests the static release program instead.
        let bin = std::env::var("KEYHOLDER_BIN")
            .unwrap_or_else(|_| env!("CARGO_BIN_EXE_keyholder").to_string());
        let mut c = Command::new(bin);
        c.args(args)
            .env("KEYHOLDER_STATE_DIR", self.dir.path().join("state"))
            .env("KEYHOLDER_HOMESERVER", &self.homeserver)
            .env(
                "KEYHOLDER_PASSPHRASE_FILE",
                self.dir.path().join("passphrase"),
            )
            .env("KEYHOLDER_ROOMS_FILE", self.dir.path().join("rooms"))
            .env("KEYHOLDER_SHARED_FILE", self.dir.path().join("shared"))
            .env("KEYHOLDER_SOCKET", self.socket())
            .envs(self.env.iter().map(|(k, v)| (k.as_str(), v.as_str())))
            .kill_on_drop(true);
        c
    }

    /// Registers the agent's account and logs the key holder in.
    pub async fn login(&mut self) -> Result<Value> {
        let name = unique("agent");
        let password = format!("pw-{name}");
        let user = register(&name, &password).await?;
        self.user = Some(user.clone());
        self.password = Some(password.clone());
        let mut child = self
            .command(&["login", user.as_str(), "test agent"])
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn()?;
        child
            .stdin
            .take()
            .unwrap()
            .write_all(format!("{password}\n").as_bytes())
            .await?;
        let out = child.wait_with_output().await?;
        if !out.status.success() {
            bail!("login failed");
        }
        let v: Value = serde_json::from_slice(&out.stdout)?;
        self.recovery_key = v["recovery_key"].as_str().map(str::to_string);
        self.device = v["device_id"].as_str().map(str::to_string);
        Ok(v)
    }

    pub async fn trust(&self, owner: &OwnedUserId) -> Result<()> {
        let status = self.command(&["trust", owner.as_str()]).status().await?;
        if !status.success() {
            bail!("trust failed");
        }
        Ok(())
    }

    /// Joins a room as the agent without the key holder running, using the
    /// access token from its records.
    pub async fn join_directly(&self, room: &OwnedRoomId) -> Result<()> {
        let db = rusqlite::Connection::open(self.dir.path().join("state/keyholder.sqlite3"))?;
        let session: String =
            db.query_row("SELECT value FROM kv WHERE key = 'session'", [], |r| {
                r.get(0)
            })?;
        let session: Value = serde_json::from_str(&session)?;
        let token = session["access_token"]
            .as_str()
            .ok_or_else(|| anyhow!("no token"))?;
        let room = room.as_str().replace('!', "%21").replace(':', "%3A");
        let resp = matrix_sdk::reqwest::Client::new()
            .post(format!(
                "{}/_matrix/client/v3/rooms/{room}/join",
                self.homeserver
            ))
            .bearer_auth(token)
            .header("Content-Type", "application/json")
            .body("{}")
            .send()
            .await?;
        if !resp.status().is_success() {
            bail!("join: {}", resp.status());
        }
        Ok(())
    }

    /// Records the owner without verifying the owner's identity, as if the
    /// emoji comparison had not happened yet.
    pub fn set_owner_unverified(&self, owner: &OwnedUserId) -> Result<()> {
        let db = rusqlite::Connection::open(self.dir.path().join("state/keyholder.sqlite3"))?;
        db.execute(
            "INSERT INTO kv (key, value) VALUES ('owner', ?1)",
            [owner.as_str()],
        )?;
        Ok(())
    }

    pub fn grant(&self, room: &OwnedRoomId) -> Result<()> {
        let p = self.dir.path().join("rooms");
        let mut text = std::fs::read_to_string(&p)?;
        text.push_str(room.as_str());
        text.push('\n');
        std::fs::write(p, text)?;
        Ok(())
    }

    /// Writes the list of rooms shared between agents, as the root service
    /// does: each room with the agents that share it with this one, by
    /// account and public master key.
    pub fn share(&self, rooms: &[(&OwnedRoomId, &[(&OwnedUserId, &str)])]) -> Result<()> {
        let mut text = String::new();
        for (room, peers) in rooms {
            text.push_str(&format!("{room}\n"));
            for (user, key) in *peers {
                text.push_str(&format!("{room} {user} {key}\n"));
            }
        }
        let path = self.dir.path().join("shared");
        let tmp = self.dir.path().join("shared.new");
        std::fs::write(&tmp, text)?;
        std::fs::rename(tmp, path)?;
        Ok(())
    }

    /// The public master key of the agent's own identity, as its key holder
    /// recorded it for the root service.
    pub async fn own_identity(&self) -> Result<String> {
        let out = self.command_output(&["whoami"], &[]).await?;
        let v: Value = serde_json::from_str(out.lines().last().unwrap_or("{}"))?;
        v["self"]
            .as_str()
            .map(str::to_string)
            .ok_or_else(|| anyhow!("the key holder has not recorded its own identity: {v}"))
    }

    pub fn socket(&self) -> PathBuf {
        self.dir.path().join("keyholder.sock")
    }

    /// Starts the key holder and connects to it as the bridge would.
    pub async fn start(&self) -> Result<Running> {
        let child = self.command(&["run"]).stdin(Stdio::null()).spawn()?;
        let pid = child.id().unwrap_or(0);
        let mut r = Running {
            child,
            conn: None,
            socket: self.socket(),
            pid,
            shared: self.shared,
        };
        let deadline = tokio::time::Instant::now() + WAIT;
        loop {
            match Bridge::connect(&self.socket(), self.shared).await {
                Ok(b) => {
                    r.conn = Some(b);
                    return Ok(r);
                }
                Err(e) if tokio::time::Instant::now() > deadline => {
                    return Err(e.context("connecting to the key holder"));
                }
                Err(_) => tokio::time::sleep(Duration::from_millis(100)).await,
            }
        }
    }

    /// Runs the key holder and returns its exit code, for runs that should
    /// be refused at start.
    pub async fn run_expecting_exit(&self) -> Result<i32> {
        let status =
            tokio::time::timeout(WAIT, self.command(&["run"]).stdin(Stdio::null()).status())
                .await
                .map_err(|_| anyhow!("the key holder kept running"))??;
        status.code().ok_or_else(|| anyhow!("killed by a signal"))
    }

    /// Starts a command of the key holder with its standard input and
    /// output open, for interactive commands such as verify.
    pub fn spawn(
        &self,
        args: &[&str],
    ) -> Result<(Child, ChildStdin, mpsc::UnboundedReceiver<Value>)> {
        let mut child = self
            .command(args)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn()?;
        let stdin = child.stdin.take().unwrap();
        let stdout = child.stdout.take().unwrap();
        let (tx, rx) = mpsc::unbounded_channel();
        tokio::spawn(async move {
            let mut lines = BufReader::new(stdout).lines();
            while let Ok(Some(line)) = lines.next_line().await {
                if let Ok(v) = serde_json::from_str::<Value>(&line) {
                    let _ = tx.send(v);
                }
            }
        });
        Ok((child, stdin, rx))
    }

    /// Runs a command of the key holder with input lines on standard input,
    /// and returns its standard output.
    pub async fn command_output(&self, args: &[&str], input: &[&str]) -> Result<String> {
        let (code, out) = self.command_status(args, input).await?;
        if code != Some(0) {
            bail!("{args:?} failed with {code:?}");
        }
        Ok(out)
    }

    /// Runs a command with the given input lines, returning its exit code
    /// and its output, whether or not it succeeded.
    pub async fn command_status(
        &self,
        args: &[&str],
        input: &[&str],
    ) -> Result<(Option<i32>, String)> {
        let mut child = self
            .command(args)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn()?;
        let mut stdin = child.stdin.take().unwrap();
        for line in input {
            stdin.write_all(format!("{line}\n").as_bytes()).await?;
        }
        drop(stdin);
        let out = child.wait_with_output().await?;
        Ok((out.status.code(), String::from_utf8(out.stdout)?))
    }
}

/// A bridge's connection to the key holder: the protocol of
/// docs/protocol.md, after the handshake.
pub struct Bridge {
    writer: tokio::net::unix::OwnedWriteHalf,
    rx: mpsc::UnboundedReceiver<Value>,
    pub welcome: Value,
}

impl Bridge {
    /// Connects as a bridge does. `shared` says whether it handles rooms
    /// shared between agents, which a bridge from before them does not say.
    pub async fn connect(path: &std::path::Path, shared: bool) -> Result<Bridge> {
        let stream = tokio::net::UnixStream::connect(path).await?;
        let (read, mut writer) = stream.into_split();
        // A key holder that refuses the connection, as when busy, may close
        // it before the hello is written; its answer is still there to read.
        let mut hello = json!({"type": "hello", "versions": [1]});
        if shared {
            hello["shared"] = json!(true);
        }
        let wrote = writer.write_all(format!("{hello}\n").as_bytes()).await;
        let mut lines = BufReader::new(read).lines();
        let first = tokio::time::timeout(WAIT, lines.next_line())
            .await
            .map_err(|_| anyhow!("no welcome"))?;
        let first = match (first, wrote) {
            (Ok(Some(line)), _) => line,
            (_, Err(e)) => return Err(e.into()),
            (Ok(None), Ok(())) => bail!("closed before the welcome"),
            (Err(e), Ok(())) => return Err(e.into()),
        };
        let welcome: Value = serde_json::from_str(&first)?;
        if welcome["type"] != "welcome" {
            bail!("expected welcome, got {welcome}");
        }
        let (tx, rx) = mpsc::unbounded_channel();
        tokio::spawn(async move {
            while let Ok(Some(line)) = lines.next_line().await {
                match serde_json::from_str::<Value>(&line) {
                    Ok(v) => {
                        let _ = tx.send(v);
                    }
                    Err(_) => eprintln!("the key holder sent: {line}"),
                }
            }
        });
        Ok(Bridge {
            writer,
            rx,
            welcome,
        })
    }
}

/// A running key holder, seen from the bridge's side.
pub struct Running {
    child: Child,
    conn: Option<Bridge>,
    socket: PathBuf,
    pub pid: u32,
    /// Whether the bridge says that it handles rooms shared between agents.
    pub shared: bool,
}

impl Running {
    /// Ends the bridge's connection, unread lines and all, as when the bridge
    /// is killed, and makes another.
    pub async fn reconnect(&mut self) -> Result<()> {
        self.conn = None;
        tokio::time::sleep(Duration::from_secs(1)).await;
        let deadline = tokio::time::Instant::now() + WAIT;
        loop {
            match Bridge::connect(&self.socket, self.shared).await {
                Ok(b) => {
                    self.conn = Some(b);
                    return Ok(());
                }
                Err(e) if tokio::time::Instant::now() > deadline => return Err(e),
                Err(_) => tokio::time::sleep(Duration::from_millis(200)).await,
            }
        }
    }

    fn conn(&mut self) -> &mut Bridge {
        self.conn.as_mut().expect("connected")
    }

    /// The key holder's welcome to the bridge connected now.
    pub fn welcome(&mut self) -> Value {
        self.conn().welcome.clone()
    }

    /// The next line, or None after the wait.
    pub async fn next(&mut self, wait: Duration) -> Option<Value> {
        tokio::time::timeout(wait, self.conn().rx.recv())
            .await
            .ok()
            .flatten()
    }

    /// Waits for a line of the given type, failing on any other.
    pub async fn expect(&mut self, kind: &str) -> Result<Value> {
        let v = self
            .next(WAIT)
            .await
            .ok_or_else(|| anyhow!("no {kind} line"))?;
        if v["type"] != kind {
            bail!("expected {kind}, got {v}");
        }
        Ok(v)
    }

    /// Checks that nothing arrives for a while.
    pub async fn quiet(&mut self, wait: Duration) -> Result<()> {
        match self.next(wait).await {
            None => Ok(()),
            Some(v) => bail!("unexpected line {v}"),
        }
    }

    pub async fn write(&mut self, v: Value) -> Result<()> {
        let mut line = v.to_string();
        line.push('\n');
        self.conn().writer.write_all(line.as_bytes()).await?;
        Ok(())
    }

    pub async fn ack(&mut self, event_id: &Value) -> Result<()> {
        self.write(json!({"type": "ack", "event_id": event_id}))
            .await
    }

    /// Expects a message with this text, and acknowledges it.
    pub async fn take(&mut self, text: &str) -> Result<Value> {
        let m = self.expect("message").await?;
        if m["content"]["body"] != text {
            bail!("expected {text:?}, got {m}");
        }
        self.ack(&m["event_id"]).await?;
        Ok(m)
    }

    /// Stops the key holder as systemd would, with SIGTERM, and waits.
    pub async fn stop(mut self) -> Result<Option<i32>> {
        Command::new("kill")
            .args(["-TERM", &self.pid.to_string()])
            .status()
            .await?;
        let status = tokio::time::timeout(WAIT, self.child.wait())
            .await
            .map_err(|_| anyhow!("the key holder did not stop"))??;
        Ok(status.code())
    }

    /// Kills the key holder at once, as a crash would.
    pub async fn kill(mut self) -> Result<()> {
        self.child.kill().await.context("kill")
    }

    /// Resident memory in KiB, from /proc.
    pub fn memory_kib(&self) -> Option<u64> {
        let status = std::fs::read_to_string(format!("/proc/{}/status", self.pid)).ok()?;
        status
            .lines()
            .find(|l| l.starts_with("VmRSS:"))?
            .split_whitespace()
            .nth(1)?
            .parse()
            .ok()
    }
}

/// An owner, a logged-in key holder that trusts the owner and is trusted by
/// it, and a granted room the agent has joined.
pub struct Setup {
    pub owner: Owner,
    pub kh: KeyHolder,
    pub room: OwnedRoomId,
    pub agent: OwnedUserId,
}

pub async fn setup(url: &str, kh_url: &str, env: &[(&str, &str)]) -> Result<(Setup, Running)> {
    let owner = Owner::new(url).await?;
    let mut kh = KeyHolder::new(kh_url)?;
    for (k, v) in env {
        kh.set(k, v);
    }
    kh.login().await?;
    let agent = kh.user.clone().unwrap();
    kh.trust(&owner.user).await?;
    owner.verify(&agent).await?;
    let room = owner.create_room(&agent).await?;
    kh.grant(&room)?;
    let running = kh.start().await?;
    owner.wait_joined(&room, &agent).await?;
    Ok((
        Setup {
            owner,
            kh,
            room,
            agent,
        },
        running,
    ))
}

static PROXY_BIN: OnceCell<PathBuf> = OnceCell::const_new();

/// The misbehaving proxy in front of the homeserver.
pub struct Proxy {
    pub url: String,
    _child: Child,
}

impl Proxy {
    pub async fn start(target: &str) -> Result<Proxy> {
        let bin = PROXY_BIN
            .get_or_try_init(|| async {
                let out = std::env::temp_dir().join(format!("test-proxy-{}", std::process::id()));
                let status = Command::new("go")
                    .args(["build", "-o"])
                    .arg(&out)
                    .arg("./test/proxy/cmd")
                    .current_dir(repo_root())
                    .status()
                    .await?;
                if !status.success() {
                    bail!("building the proxy failed");
                }
                Ok::<_, anyhow::Error>(out)
            })
            .await?;
        let mut child = Command::new(bin)
            .args(["-target", target])
            .stdout(Stdio::piped())
            .kill_on_drop(true)
            .spawn()?;
        let mut lines = BufReader::new(child.stdout.take().unwrap()).lines();
        let url = lines
            .next_line()
            .await?
            .ok_or_else(|| anyhow!("proxy printed nothing"))?;
        Ok(Proxy {
            url: url.trim().to_string(),
            _child: child,
        })
    }

    pub async fn rules(&self, rules: Value) -> Result<()> {
        let resp = matrix_sdk::reqwest::Client::new()
            .post(format!("{}/_proxy/rules", self.url))
            .header("Content-Type", "application/json")
            .body(rules.to_string())
            .send()
            .await?;
        if !resp.status().is_success() {
            bail!("setting proxy rules: {}", resp.status());
        }
        Ok(())
    }

    /// Waits until the proxy has applied an action to a request whose path
    /// ends with the given text.
    pub async fn wait_for(&self, path_end: &str, action: &str) -> Result<()> {
        for _ in 0..600 {
            let log: Value = matrix_sdk::reqwest::Client::new()
                .get(format!("{}/_proxy/log", self.url))
                .send()
                .await?
                .text()
                .await
                .map(|t| serde_json::from_str(&t).unwrap_or(Value::Null))?;
            let seen = log.as_array().into_iter().flatten().any(|e| {
                e["Path"].as_str().is_some_and(|p| p.ends_with(path_end)) && e["Action"] == action
            });
            if seen {
                return Ok(());
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        Err(anyhow!("the proxy never applied {action} to {path_end}"))
    }

    /// Lets every request go on that the proxy holds back.
    pub async fn release(&self) -> Result<()> {
        matrix_sdk::reqwest::Client::new()
            .post(format!("{}/_proxy/release", self.url))
            .send()
            .await?
            .error_for_status()?;
        Ok(())
    }

    pub async fn clear(&self) -> Result<()> {
        matrix_sdk::reqwest::Client::new()
            .delete(format!("{}/_proxy/rules", self.url))
            .send()
            .await?;
        Ok(())
    }
}
