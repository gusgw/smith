//! The key holder's end of the protocol between the bridge and the key
//! holder, version 1 (docs/protocol.md, protocol/schema.json). The bridge's
//! end is internal/khproto in the Go code; both are tested against the
//! conversations in protocol/examples.
//!
//! A [`Session`] serves one bridge connection. It knows nothing of Matrix:
//! sending and status go through a [`Backend`], so the same session runs
//! over the real key holder and over the fake used in tests.

use serde::{Deserialize, Serialize};
use serde_json::Value;
use tokio::io::{AsyncBufReadExt, AsyncRead, AsyncWrite, AsyncWriteExt, BufReader};

/// The protocol version this end speaks.
pub const VERSION: u32 = 1;
/// The longest line either side accepts, without its newline.
pub const MAX_LINE: usize = 1 << 20;

/// Messages from the bridge.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum FromBridge {
    Hello {
        versions: Vec<u32>,
        /// Whether the bridge handles rooms shared between agents: only
        /// then is it given another agent's message, or told that the
        /// owner has left such a room.
        #[serde(default, skip_serializing_if = "is_false")]
        shared: bool,
    },
    Ack {
        event_id: String,
    },
    Send {
        request: String,
        room: String,
        body: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        html: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        replaces: Option<String>,
        /// The other agents that the message addresses, in a room shared
        /// between agents, by their Matrix ids; the key holder writes the
        /// message's mentions from them.
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        mentions: Vec<String>,
        /// The owner's message that opened the exchange the message belongs
        /// to, by its event id.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        exchange: Option<String>,
    },
    GetStatus {
        request: String,
    },
    /// Post a poll whose choices answer a request: `body` is the text
    /// shown by a client that cannot show polls.
    SendPoll {
        request: String,
        room: String,
        body: String,
        question: String,
        answers: Vec<PollAnswer>,
    },
    /// End a poll the agent posted, so that no more votes are taken.
    EndPoll {
        request: String,
        room: String,
        poll: String,
        body: String,
    },
    /// Post a file: `file` is its name in the folder where the bridge
    /// leaves files for the key holder, never a path, and `name` is what
    /// the room is to call it.
    SendFile {
        request: String,
        room: String,
        file: String,
        name: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        mimetype: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        caption: Option<String>,
    },
}

/// Messages from the key holder.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum FromKeyholder {
    Welcome {
        version: u32,
        user_id: String,
        device_id: String,
        owner: String,
        /// Set in answer to a bridge that handles rooms shared between
        /// agents: this key holder does too.
        #[serde(default, skip_serializing_if = "is_false")]
        shared: bool,
    },
    Message(Message),
    /// The owner is no longer a joined member of a room shared between
    /// agents. It comes in the room's order and is acknowledged as a
    /// message is.
    OwnerLeft {
        room: String,
        event_id: String,
    },
    Held {
        room: String,
        event_id: String,
        reason: String,
        /// Who sent the message, when it was another agent and not the
        /// owner.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        sender: Option<String>,
    },
    Lost {
        room: String,
        event_id: String,
        reason: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        sender: Option<String>,
    },
    Refused {
        room: String,
        event_id: String,
        reason: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        sender: Option<String>,
    },
    Sent {
        request: String,
        event_id: String,
    },
    SendFailed {
        request: String,
        reason: String,
        retry: bool,
    },
    Status {
        request: String,
        synced: bool,
        rooms: Vec<String>,
        held: u64,
    },
    Error {
        code: String,
        message: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        request: Option<String>,
    },
}

/// One choice in a poll: `id` comes back in a vote, `text` is shown.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct PollAnswer {
    pub id: String,
    pub text: String,
}

/// A message from the owner, or in a room shared between agents from
/// another of the owner's agents, decrypted and checked.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct Message {
    pub room: String,
    pub event_id: String,
    pub sender: String,
    pub device: String,
    pub trust: String,
    pub ts: i64,
    pub content: Value,
    /// How many more of the owner's messages the key holder has already
    /// fetched and will examine after this one: at least so many wait
    /// behind it. Left out when none do.
    #[serde(default, skip_serializing_if = "is_zero")]
    pub waiting: u64,
    /// The message's file, fetched, checked against its hash and
    /// decrypted, where the bridge can take it. The content then carries
    /// neither the file's key nor its address.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub file: Option<FileRef>,
    /// When the message is a vote in a poll, the ids of the choices made,
    /// read from inside the encryption; the content is then the vote's.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub vote: Option<Vec<String>>,
    /// Set when the message comes from another of the owner's agents, in a
    /// room shared between agents, and not from the owner. It is given only
    /// to a bridge that said it handles such rooms.
    #[serde(default, skip_serializing_if = "is_false")]
    pub peer: bool,
    /// Set on every message from a room shared between agents, the owner's
    /// too: a bridge whose own list does not have the room must not take it
    /// for one of the agent's own.
    #[serde(default, skip_serializing_if = "is_false")]
    pub shared: bool,
    /// For such a message, the owner's message that opened the exchange it
    /// belongs to, as the sending agent's bridge named it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub exchange: Option<String>,
}

/// A file the key holder has left for the bridge.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct FileRef {
    pub path: String,
    pub size: u64,
}

fn is_zero(n: &u64) -> bool {
    *n == 0
}

fn is_false(b: &bool) -> bool {
    !*b
}

/// The fields each bridge message must have, for the bad_message error.
const REQUIRED: &[(&str, &[&str])] = &[
    ("hello", &["versions"]),
    ("ack", &["event_id"]),
    ("send", &["request", "room", "body"]),
    ("get_status", &["request"]),
    ("send_file", &["request", "room", "file", "name"]),
    (
        "send_poll",
        &["request", "room", "body", "question", "answers"],
    ),
    ("end_poll", &["request", "room", "poll", "body"]),
];

/// Who the key holder is, for the welcome.
#[derive(Clone, Debug)]
pub struct Identity {
    pub user_id: String,
    pub device_id: String,
    pub owner: String,
}

/// What a send came to.
#[derive(Clone, Debug, PartialEq)]
pub enum SendOutcome {
    Sent { event_id: String },
    Failed { reason: String, retry: bool },
}

/// The key holder's state, for get_status.
#[derive(Clone, Debug, PartialEq)]
pub struct StatusInfo {
    pub synced: bool,
    pub rooms: Vec<String>,
    pub held: u64,
}

/// A request to post a message, a poll, or the end of a poll.
#[derive(Clone, Debug, PartialEq)]
pub struct SendRequest {
    pub request: String,
    pub room: String,
    pub body: String,
    pub html: Option<String>,
    pub replaces: Option<String>,
    /// A poll's question and choices; `body` is then its text for clients
    /// without polls.
    pub poll: Option<(String, Vec<PollAnswer>)>,
    /// The poll this ends; `body` is then the end's text.
    pub ends: Option<String>,
    /// The other agents a message addresses, and the exchange it belongs
    /// to, in a room shared between agents.
    pub mentions: Vec<String>,
    pub exchange: Option<String>,
}

/// A request to post a file the bridge has left for the key holder.
#[derive(Clone, Debug, PartialEq)]
pub struct SendFileRequest {
    pub request: String,
    pub room: String,
    pub file: String,
    pub name: String,
    pub mimetype: Option<String>,
    pub caption: Option<String>,
}

/// What the session needs from the rest of the key holder.
#[allow(async_fn_in_trait)]
pub trait Backend {
    fn identity(&self) -> Identity;
    async fn send(&mut self, request: SendRequest) -> SendOutcome;
    async fn send_file(&mut self, request: SendFileRequest) -> SendOutcome;
    async fn status(&mut self) -> StatusInfo;
}

/// Why a session ended.
#[derive(Debug)]
pub enum Closed {
    /// The bridge closed the connection.
    Eof,
    /// The key holder closed it after a fatal error, which it has sent.
    Refused(&'static str),
    /// Reading or writing failed.
    Io(std::io::Error),
}

impl std::fmt::Display for Closed {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Closed::Eof => write!(f, "the bridge closed the connection"),
            Closed::Refused(code) => write!(f, "the connection was closed after {code}"),
            Closed::Io(e) => write!(f, "the connection failed: {e}"),
        }
    }
}

impl std::error::Error for Closed {}

impl From<std::io::Error> for Closed {
    fn from(e: std::io::Error) -> Self {
        Closed::Io(e)
    }
}

/// What one request from the bridge came to.
#[derive(Debug, PartialEq)]
pub enum Served {
    Ack(String),
    Answered,
}

/// A request from the bridge, read but not yet handled. Reading one is safe
/// to cancel, so a caller can wait for it alongside other work.
#[derive(Debug)]
pub enum Incoming {
    Ack(String),
    Send(SendRequest),
    SendFile(SendFileRequest),
    GetStatus(String),
    /// A line that is answered with an error and otherwise ignored.
    Invalid {
        code: &'static str,
        message: String,
        request: Option<String>,
    },
    /// A line longer than the limit, after which the connection closes.
    TooLong,
}

enum Line {
    Text(Vec<u8>),
    TooLong,
}

/// One bridge connection. A task reads whole lines into a queue, so that
/// waiting for the next request can be cancelled without losing a line.
pub struct Session<W> {
    lines: tokio::sync::mpsc::Receiver<std::io::Result<Line>>,
    writer: W,
    /// Whether the bridge said that it handles rooms shared between agents.
    shared: bool,
}

impl<W: AsyncWrite + Unpin> Session<W> {
    /// Reads the bridge's hello and answers it. On a fatal error the error
    /// has been sent and the caller should drop the connection.
    pub async fn accept<R, B>(reader: R, writer: W, backend: &B) -> Result<Self, Closed>
    where
        R: AsyncRead + Unpin + Send + 'static,
        B: Backend,
    {
        let (tx, rx) = tokio::sync::mpsc::channel(16);
        tokio::spawn(read_lines(BufReader::with_capacity(64 * 1024, reader), tx));
        let mut s = Session {
            lines: rx,
            writer,
            shared: false,
        };
        let line = match s.lines.recv().await {
            None => return Err(Closed::Eof),
            Some(Err(e)) => return Err(Closed::Io(e)),
            Some(Ok(Line::TooLong)) => {
                s.fatal("line_too_long", "a line was longer than 1 MiB")
                    .await?;
                return Err(Closed::Refused("line_too_long"));
            }
            Some(Ok(Line::Text(l))) => l,
        };
        let hello = serde_json::from_slice::<Value>(&line)
            .ok()
            .and_then(|v| serde_json::from_value::<FromBridge>(v).ok());
        let Some(FromBridge::Hello { versions, shared }) = hello else {
            s.fatal("hello_first", "send hello first").await?;
            return Err(Closed::Refused("hello_first"));
        };
        if !versions.contains(&VERSION) {
            s.fatal("unsupported_version", "this key holder speaks version 1")
                .await?;
            return Err(Closed::Refused("unsupported_version"));
        }
        let id = backend.identity();
        s.shared = shared;
        s.write(&FromKeyholder::Welcome {
            version: VERSION,
            user_id: id.user_id,
            device_id: id.device_id,
            owner: id.owner,
            shared,
        })
        .await?;
        Ok(s)
    }

    /// Whether the bridge handles rooms shared between agents. One that
    /// does not is never given another agent's message: it would take it
    /// for the owner's.
    pub fn shared(&self) -> bool {
        self.shared
    }

    /// Sends a message that needs no acknowledgement.
    pub async fn notify(&mut self, msg: &FromKeyholder) -> Result<(), Closed> {
        self.write(msg).await
    }

    /// Sends a message from the owner and waits for its acknowledgement,
    /// answering whatever else the bridge asks meanwhile. An ack naming any
    /// other event is ignored.
    pub async fn deliver<B: Backend>(
        &mut self,
        backend: &mut B,
        msg: Message,
    ) -> Result<(), Closed> {
        let id = msg.event_id.clone();
        self.acknowledged(backend, &FromKeyholder::Message(msg), &id)
            .await
    }

    /// Tells the bridge that the owner has left a room shared between
    /// agents, and waits for the acknowledgement as for a message.
    pub async fn deliver_left<B: Backend>(
        &mut self,
        backend: &mut B,
        room: &str,
        event_id: &str,
    ) -> Result<(), Closed> {
        let left = FromKeyholder::OwnerLeft {
            room: room.to_string(),
            event_id: event_id.to_string(),
        };
        self.acknowledged(backend, &left, event_id).await
    }

    async fn acknowledged<B: Backend>(
        &mut self,
        backend: &mut B,
        msg: &FromKeyholder,
        id: &str,
    ) -> Result<(), Closed> {
        self.write(msg).await?;
        loop {
            match self.next_request().await? {
                Incoming::Ack(acked) if acked == id => return Ok(()),
                other => {
                    self.handle(other, backend).await?;
                }
            }
        }
    }

    /// Reads and handles one request from the bridge.
    pub async fn serve_one<B: Backend>(&mut self, backend: &mut B) -> Result<Served, Closed> {
        let incoming = self.next_request().await?;
        self.handle(incoming, backend).await
    }

    /// Waits for the next request. Safe to cancel: no line is lost.
    pub async fn next_request(&mut self) -> Result<Incoming, Closed> {
        let line = match self.lines.recv().await {
            None => return Err(Closed::Eof),
            Some(Err(e)) => return Err(Closed::Io(e)),
            Some(Ok(Line::TooLong)) => return Ok(Incoming::TooLong),
            Some(Ok(Line::Text(l))) => l,
        };
        Ok(parse(&line))
    }

    /// Answers one request.
    pub async fn handle<B: Backend>(
        &mut self,
        incoming: Incoming,
        backend: &mut B,
    ) -> Result<Served, Closed> {
        match incoming {
            Incoming::Ack(event_id) => return Ok(Served::Ack(event_id)),
            Incoming::TooLong => {
                self.fatal("line_too_long", "a line was longer than 1 MiB")
                    .await?;
                return Err(Closed::Refused("line_too_long"));
            }
            Incoming::Invalid {
                code,
                message,
                request,
            } => self.error(code, &message, request).await?,
            Incoming::Send(r) => {
                let request = r.request.clone();
                let reply = match backend.send(r).await {
                    SendOutcome::Sent { event_id } => FromKeyholder::Sent { request, event_id },
                    SendOutcome::Failed { reason, retry } => FromKeyholder::SendFailed {
                        request,
                        reason,
                        retry,
                    },
                };
                self.write(&reply).await?;
            }
            Incoming::SendFile(r) => {
                let request = r.request.clone();
                let reply = match backend.send_file(r).await {
                    SendOutcome::Sent { event_id } => FromKeyholder::Sent { request, event_id },
                    SendOutcome::Failed { reason, retry } => FromKeyholder::SendFailed {
                        request,
                        reason,
                        retry,
                    },
                };
                self.write(&reply).await?;
            }
            Incoming::GetStatus(request) => {
                let s = backend.status().await;
                self.write(&FromKeyholder::Status {
                    request,
                    synced: s.synced,
                    rooms: s.rooms,
                    held: s.held,
                })
                .await?;
            }
        }
        Ok(Served::Answered)
    }

    async fn fatal(&mut self, code: &str, message: &str) -> Result<(), Closed> {
        self.error(code, message, None).await?;
        self.writer.shutdown().await?;
        Ok(())
    }

    async fn error(
        &mut self,
        code: &str,
        message: &str,
        request: Option<String>,
    ) -> Result<(), Closed> {
        self.write(&FromKeyholder::Error {
            code: code.to_string(),
            message: message.to_string(),
            request,
        })
        .await
    }

    async fn write(&mut self, msg: &FromKeyholder) -> Result<(), Closed> {
        let mut line = serde_json::to_vec(msg).map_err(std::io::Error::other)?;
        line.push(b'\n');
        self.writer.write_all(&line).await?;
        self.writer.flush().await?;
        Ok(())
    }
}

/// Parses one line from the bridge.
fn parse(line: &[u8]) -> Incoming {
    let Ok(Value::Object(obj)) = serde_json::from_slice::<Value>(line) else {
        return Incoming::Invalid {
            code: "bad_json",
            message: "not a JSON object".into(),
            request: None,
        };
    };
    let request = obj
        .get("request")
        .and_then(Value::as_str)
        .map(str::to_string);
    let kind = obj
        .get("type")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let Some((_, required)) = REQUIRED.iter().find(|(k, _)| *k == kind) else {
        return Incoming::Invalid {
            code: "unknown_type",
            message: format!("unknown message type {kind}"),
            request,
        };
    };
    if let Some(missing) = required.iter().find(|f| !obj.contains_key(**f)) {
        return Incoming::Invalid {
            code: "bad_message",
            message: format!("{kind} needs {missing}"),
            request,
        };
    }
    match serde_json::from_value::<FromBridge>(Value::Object(obj)) {
        Err(e) => Incoming::Invalid {
            code: "bad_message",
            message: format!("{kind}: {e}"),
            request,
        },
        Ok(FromBridge::Ack { event_id }) => Incoming::Ack(event_id),
        Ok(FromBridge::Hello { .. }) => Incoming::Invalid {
            code: "bad_message",
            message: "hello comes only first".into(),
            request: None,
        },
        Ok(FromBridge::Send {
            request,
            room,
            body,
            html,
            replaces,
            mentions,
            exchange,
        }) => Incoming::Send(SendRequest {
            request,
            room,
            body,
            html,
            replaces,
            poll: None,
            ends: None,
            mentions,
            exchange,
        }),
        Ok(FromBridge::SendPoll {
            request,
            room,
            body,
            question,
            answers,
        }) => Incoming::Send(SendRequest {
            request,
            room,
            body,
            html: None,
            replaces: None,
            poll: Some((question, answers)),
            ends: None,
            mentions: Vec::new(),
            exchange: None,
        }),
        Ok(FromBridge::EndPoll {
            request,
            room,
            poll,
            body,
        }) => Incoming::Send(SendRequest {
            request,
            room,
            body,
            html: None,
            replaces: None,
            poll: None,
            ends: Some(poll),
            mentions: Vec::new(),
            exchange: None,
        }),
        Ok(FromBridge::GetStatus { request }) => Incoming::GetStatus(request),
        Ok(FromBridge::SendFile {
            request,
            room,
            file,
            name,
            mimetype,
            caption,
        }) => Incoming::SendFile(SendFileRequest {
            request,
            room,
            file,
            name,
            mimetype,
            caption,
        }),
    }
}

/// Reads lines of at most MAX_LINE bytes into the queue, until the
/// connection ends, a read fails or a line is too long.
async fn read_lines<R: AsyncRead + Unpin>(
    mut reader: BufReader<R>,
    tx: tokio::sync::mpsc::Sender<std::io::Result<Line>>,
) {
    loop {
        let mut line = Vec::new();
        let result = loop {
            let buf = match reader.fill_buf().await {
                Ok(b) => b,
                Err(e) => break Err(e),
            };
            if buf.is_empty() {
                return; // end of the connection
            }
            match buf.iter().position(|b| *b == b'\n') {
                Some(i) => {
                    line.extend_from_slice(&buf[..i]);
                    reader.consume(i + 1);
                    break Ok(if line.len() > MAX_LINE {
                        Line::TooLong
                    } else {
                        Line::Text(line)
                    });
                }
                None => {
                    let n = buf.len();
                    line.extend_from_slice(buf);
                    reader.consume(n);
                    if line.len() > MAX_LINE {
                        break Ok(Line::TooLong);
                    }
                }
            }
        };
        let stop = !matches!(result, Ok(Line::Text(_)));
        if tx.send(result).await.is_err() || stop {
            return;
        }
    }
}

#[cfg(test)]
mod tests;
