//! The key holder's end of the protocol, replayed against the recorded
//! conversations in protocol/examples by a fake bridge.

use super::*;
use std::collections::{HashMap, VecDeque};
use std::path::PathBuf;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

#[derive(Debug, Deserialize)]
struct Step {
    #[serde(default)]
    note: Option<String>,
    #[serde(default)]
    from: Option<String>,
    #[serde(default)]
    line: Option<Value>,
    #[serde(default)]
    close: bool,
}

fn conversations() -> Vec<(String, Vec<Step>)> {
    let dir = PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("../../protocol/examples");
    let mut out = Vec::new();
    for entry in std::fs::read_dir(&dir).expect("examples") {
        let path = entry.unwrap().path();
        if path.extension().and_then(|e| e.to_str()) != Some("jsonl") {
            continue;
        }
        let text = std::fs::read_to_string(&path).unwrap();
        let steps: Vec<Step> = text
            .lines()
            .map(|l| serde_json::from_str(l).unwrap())
            .filter(|s: &Step| s.note.is_none())
            .collect();
        out.push((
            path.file_stem().unwrap().to_string_lossy().into_owned(),
            steps,
        ));
    }
    out.sort_by(|a, b| a.0.cmp(&b.0));
    assert!(out.len() >= 10, "found only {} conversations", out.len());
    out
}

fn is_rejected(steps: &[Step], i: usize) -> bool {
    steps
        .get(i + 1)
        .and_then(|s| s.line.as_ref())
        .is_some_and(|l| {
            l["type"] == "error"
                && ["unknown_type", "bad_message", "bad_json"]
                    .contains(&l["code"].as_str().unwrap_or(""))
        })
}

/// Every example line parses into its Rust type, except bridge lines the
/// conversation itself shows being rejected.
#[test]
fn examples_conform() {
    for (name, steps) in conversations() {
        for (i, s) in steps.iter().enumerate() {
            let Some(line) = &s.line else { continue };
            let ok = match s.from.as_deref() {
                Some("bridge") => serde_json::from_value::<FromBridge>(line.clone()).is_ok(),
                _ => serde_json::from_value::<FromKeyholder>(line.clone()).is_ok(),
            };
            let rejected = s.from.as_deref() == Some("bridge") && is_rejected(&steps, i);
            assert_eq!(ok, !rejected, "{name} step {i}: {line}");
        }
    }
}

/// A backend whose answers are taken from the conversation.
struct Scripted {
    identity: Identity,
    sends: HashMap<String, VecDeque<SendOutcome>>,
    statuses: VecDeque<StatusInfo>,
}

impl Scripted {
    fn from(steps: &[Step]) -> Self {
        let mut s = Scripted {
            identity: Identity {
                user_id: "@agent:example.org".into(),
                device_id: "KEYHOLDER1".into(),
                owner: "@owner:example.org".into(),
            },
            sends: HashMap::new(),
            statuses: VecDeque::new(),
        };
        for step in steps {
            let Some(l) = &step.line else { continue };
            match l["type"].as_str() {
                Some("welcome") => {
                    s.identity = Identity {
                        user_id: l["user_id"].as_str().unwrap().into(),
                        device_id: l["device_id"].as_str().unwrap().into(),
                        owner: l["owner"].as_str().unwrap().into(),
                    }
                }
                Some("sent") => s
                    .sends
                    .entry(l["request"].as_str().unwrap().into())
                    .or_default()
                    .push_back(SendOutcome::Sent {
                        event_id: l["event_id"].as_str().unwrap().into(),
                    }),
                Some("send_failed") => s
                    .sends
                    .entry(l["request"].as_str().unwrap().into())
                    .or_default()
                    .push_back(SendOutcome::Failed {
                        reason: l["reason"].as_str().unwrap().into(),
                        retry: l["retry"].as_bool().unwrap(),
                    }),
                Some("status") => s.statuses.push_back(StatusInfo {
                    synced: l["synced"].as_bool().unwrap(),
                    rooms: serde_json::from_value(l["rooms"].clone()).unwrap(),
                    held: l["held"].as_u64().unwrap(),
                }),
                _ => {}
            }
        }
        s
    }
}

impl Backend for Scripted {
    fn identity(&self) -> Identity {
        self.identity.clone()
    }
    async fn send(&mut self, r: SendRequest) -> SendOutcome {
        self.sends
            .get_mut(&r.request)
            .and_then(VecDeque::pop_front)
            .unwrap_or_else(|| panic!("unexpected send {r:?}"))
    }
    async fn send_file(&mut self, r: SendFileRequest) -> SendOutcome {
        self.sends
            .get_mut(&r.request)
            .and_then(VecDeque::pop_front)
            .unwrap_or_else(|| panic!("unexpected send_file {r:?}"))
    }
    async fn status(&mut self) -> StatusInfo {
        self.statuses.pop_front().expect("unexpected get_status")
    }
}

/// A key holder line as the Rust type sees it: fields it does not know are
/// dropped, as a receiver ignores them.
fn as_known(line: &Value) -> Value {
    serde_json::to_value(serde_json::from_value::<FromKeyholder>(line.clone()).unwrap()).unwrap()
}

/// Each conversation: a fake bridge plays the bridge's lines and checks the
/// key holder's, while the session runs over a backend scripted from the
/// same conversation.
#[tokio::test]
async fn conversations_replay() {
    for (name, steps) in conversations() {
        let (kh_end, bridge_end) = tokio::io::duplex(4 * MAX_LINE);
        let (kh_read, kh_write) = tokio::io::split(kh_end);
        let (br_read, mut br_write) = tokio::io::split(bridge_end);
        let bridge_steps: Vec<(Option<String>, Option<Value>, bool)> = steps
            .iter()
            .map(|s| (s.from.clone(), s.line.clone(), s.close))
            .collect();
        let name2 = name.clone();
        let bridge = tokio::spawn(async move {
            let mut lines = BufReader::new(br_read).lines();
            for (i, (from, line, close)) in bridge_steps.into_iter().enumerate() {
                if close {
                    let next = lines.next_line().await.unwrap();
                    assert!(
                        next.is_none(),
                        "{name2} step {i}: expected the key holder to close, got {next:?}"
                    );
                    return;
                }
                let line = line.unwrap();
                if from.as_deref() == Some("bridge") {
                    let mut text = serde_json::to_string(&line).unwrap();
                    text.push('\n');
                    br_write.write_all(text.as_bytes()).await.unwrap();
                } else {
                    let got = lines
                        .next_line()
                        .await
                        .unwrap()
                        .unwrap_or_else(|| panic!("{name2} step {i}: closed"));
                    let got: Value = serde_json::from_str(&got).unwrap();
                    assert_eq!(got, as_known(&line), "{name2} step {i}");
                }
            }
        });

        // The key holder's side: accept, then walk the conversation, serving
        // the bridge's requests and producing the key holder's own events.
        let mut backend = Scripted::from(&steps);
        match Session::accept(kh_read, kh_write, &backend).await {
            Err(Closed::Refused(_)) => {}
            Err(e) => panic!("{name}: {e:?}"),
            Ok(mut session) => {
                let mut i = 2; // after hello and welcome
                while i < steps.len() {
                    let s = &steps[i];
                    let Some(line) = &s.line else { break };
                    match (s.from.as_deref(), line["type"].as_str()) {
                        (Some("bridge"), _) => {
                            session.serve_one(&mut backend).await.unwrap();
                        }
                        (_, Some("message")) => {
                            let msg = match serde_json::from_value(line.clone()).unwrap() {
                                FromKeyholder::Message(m) => m,
                                _ => unreachable!(),
                            };
                            let id = msg.event_id.clone();
                            session.deliver(&mut backend, msg).await.unwrap();
                            // deliver served everything up to the ack.
                            i = (i..steps.len())
                                .find(|&j| {
                                    steps[j].from.as_deref() == Some("bridge")
                                        && steps[j].line.as_ref().is_some_and(|l| {
                                            l["type"] == "ack" && l["event_id"] == id
                                        })
                                })
                                .unwrap_or_else(|| panic!("{name}: no ack for {id}"));
                        }
                        (_, Some("owner_left")) => {
                            let id = line["event_id"].as_str().unwrap().to_string();
                            session
                                .deliver_left(&mut backend, line["room"].as_str().unwrap(), &id)
                                .await
                                .unwrap();
                            i = (i..steps.len())
                                .find(|&j| {
                                    steps[j].from.as_deref() == Some("bridge")
                                        && steps[j].line.as_ref().is_some_and(|l| {
                                            l["type"] == "ack" && l["event_id"] == id.as_str()
                                        })
                                })
                                .unwrap_or_else(|| panic!("{name}: no ack for {id}"));
                        }
                        (_, Some("held" | "lost" | "refused")) => {
                            session
                                .notify(&serde_json::from_value(line.clone()).unwrap())
                                .await
                                .unwrap();
                        }
                        _ => {} // a reply, written while serving the request before it
                    }
                    i += 1;
                }
            }
        }
        tokio::time::timeout(std::time::Duration::from_secs(10), bridge)
            .await
            .unwrap_or_else(|_| panic!("{name}: the fake bridge did not finish"))
            .unwrap_or_else(|e| panic!("{name}: {e}"));
    }
}

#[tokio::test]
async fn lines_longer_than_one_mebibyte_close_the_connection() {
    struct Id;
    impl Backend for Id {
        fn identity(&self) -> Identity {
            Identity {
                user_id: "@a:x".into(),
                device_id: "D".into(),
                owner: "@o:x".into(),
            }
        }
        async fn send(&mut self, _: SendRequest) -> SendOutcome {
            unreachable!()
        }
        async fn send_file(&mut self, _: SendFileRequest) -> SendOutcome {
            unreachable!()
        }
        async fn status(&mut self) -> StatusInfo {
            unreachable!()
        }
    }
    let (kh_end, bridge_end) = tokio::io::duplex(4 * MAX_LINE);
    let (kh_read, kh_write) = tokio::io::split(kh_end);
    let (br_read, mut br_write) = tokio::io::split(bridge_end);
    let writer = tokio::spawn(async move {
        br_write
            .write_all(b"{\"type\":\"hello\",\"versions\":[1]}\n")
            .await
            .unwrap();
        let mut long = vec![b'x'; MAX_LINE + 10];
        long.push(b'\n');
        let _ = br_write.write_all(&long).await;
    });
    let mut session = Session::accept(kh_read, kh_write, &Id).await.unwrap();
    assert!(matches!(
        session.serve_one(&mut Id).await,
        Err(Closed::Refused("line_too_long"))
    ));
    writer.await.unwrap();
    let mut lines = BufReader::new(br_read).lines();
    lines.next_line().await.unwrap(); // the welcome
    let err: Value = serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
    assert_eq!(err["code"], "line_too_long");
    assert!(
        lines.next_line().await.unwrap().is_none(),
        "the connection should be closed"
    );
}
