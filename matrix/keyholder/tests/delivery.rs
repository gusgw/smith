//! Failure tests for the key holder. Each test makes its own
//! owner, agent and room on the local test homeserver.

// matrix-sdk's futures are deep; its documentation asks for this.
#![recursion_limit = "256"]

mod common;

use common::*;
use serde_json::json;
use std::time::Duration;
use tokio::io::AsyncWriteExt;

const QUICK: Duration = Duration::from_secs(3);

async fn delivers_in_order_and_sends_once(trust: &str) -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[("KEYHOLDER_TRUST", trust)]).await?;
    for text in ["one", "two", "three"] {
        s.owner.send(&s.room, text).await?;
    }
    for text in ["one", "two", "three"] {
        let m = kh.take(text).await?;
        assert_eq!(m["trust"], "verified");
        assert_eq!(m["sender"], s.owner.user.as_str());
        assert_eq!(m["device"], s.owner.device_id().as_str());
    }

    // A reply, sent twice under one request id, is posted once.
    let send = json!({"type": "send", "request": "reply-1", "room": s.room, "body": "hello owner"});
    kh.write(send.clone()).await?;
    let first = kh.expect("sent").await?;
    kh.write(send).await?;
    let second = kh.expect("sent").await?;
    assert_eq!(first["event_id"], second["event_id"]);
    let event = first["event_id"].as_str().unwrap().try_into()?;
    assert_eq!(s.owner.read(&s.room, &event).await?["body"], "hello owner");

    // A room that is not granted is refused.
    kh.write(
        json!({"type": "send", "request": "reply-2", "room": "!other:localhost", "body": "x"}),
    )
    .await?;
    assert_eq!(
        kh.expect("send_failed").await?["reason"],
        "the room is not granted"
    );

    eprintln!("key holder memory ({trust}): {:?} KiB", kh.memory_kib());
    kh.quiet(QUICK).await
}

#[tokio::test(flavor = "multi_thread")]
async fn delivers_in_order_and_sends_once_check() -> anyhow::Result<()> {
    delivers_in_order_and_sends_once("check").await
}

#[tokio::test(flavor = "multi_thread")]
async fn delivers_in_order_and_sends_once_strict() -> anyhow::Result<()> {
    delivers_in_order_and_sends_once("strict").await
}

/// More messages arrive while the key holder is stopped than one page of
/// history holds.
#[tokio::test(flavor = "multi_thread")]
async fn no_loss_across_a_long_gap() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, kh) = setup(&url, &url, &[("KEYHOLDER_PAGE", "7")]).await?;
    kh.kill().await?;
    let texts: Vec<String> = (0..25).map(|i| format!("gap message {i}")).collect();
    for t in &texts {
        s.owner.send(&s.room, t).await?;
    }
    let mut kh = s.kh.start().await?;
    for t in &texts {
        kh.take(t).await?;
    }
    kh.quiet(QUICK).await
}

/// Killed after handing a message over but before the acknowledgement:
/// the message comes again once, with the same event id, and nothing else
/// is lost or doubled.
#[tokio::test(flavor = "multi_thread")]
async fn killed_before_acknowledging() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[]).await?;
    s.owner.send(&s.room, "first").await?;
    s.owner.send(&s.room, "second").await?;
    let m = kh.expect("message").await?;
    assert_eq!(m["content"]["body"], "first");
    kh.kill().await?; // no acknowledgement

    let mut kh = s.kh.start().await?;
    let again = kh.take("first").await?;
    assert_eq!(again["event_id"], m["event_id"]);
    kh.take("second").await?;

    // Acknowledged, then killed at once: nothing comes again.
    s.owner.send(&s.room, "third").await?;
    kh.take("third").await?;
    tokio::time::sleep(Duration::from_millis(500)).await;
    kh.kill().await?;
    let mut kh = s.kh.start().await?;
    s.owner.send(&s.room, "fourth").await?;
    kh.take("fourth").await?;
    kh.quiet(QUICK).await
}

/// The room key reaches the key holder late: its requests for new events
/// fail, so it sees the message in the room's history without the key. It
/// holds the message, survives a restart, and delivers it once the key
/// arrives. Set KEYHOLDER_SLOW_TESTS=1 for the delays of 1, 5 and 60 minutes.
#[tokio::test(flavor = "multi_thread")]
async fn late_keys() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let delays: Vec<u64> = if std::env::var("KEYHOLDER_SLOW_TESTS").is_ok() {
        vec![60, 300, 3600]
    } else {
        vec![4]
    };
    for delay in delays {
        let proxy = Proxy::start(&url).await?;
        let env = [
            ("KEYHOLDER_RETRY_SECS", "1"),
            ("KEYHOLDER_HOLD_ALERT_SECS", "2"),
        ];
        let (s, mut kh) = setup(&url, &proxy.url, &env).await?;
        proxy
            .rules(json!([{"method": "GET", "path": "/sync$", "action": "fail", "status": 404}]))
            .await?;
        // A sync already waiting at the homeserver would still bring the
        // key, so wait until the proxy has refused one: the key holder syncs
        // one request at a time.
        proxy.wait_for("/sync", "fail").await?;

        s.owner.send(&s.room, "sent before the key").await?;
        let held = kh.expect("held").await?;
        eprintln!("late keys, {delay} s: held because {}", held["reason"]);
        tokio::time::sleep(Duration::from_secs(delay / 2)).await;
        kh.kill().await?;
        let mut kh = s.kh.start().await?;
        kh.quiet(Duration::from_secs(delay - delay / 2)).await?;

        proxy.clear().await?;
        kh.take("sent before the key").await?;
        kh.quiet(QUICK).await?;
    }
    Ok(())
}

/// A message from a new device of the owner is held until the owner
/// cross-signs that device; then it is delivered. A device that is never
/// cross-signed is never obeyed.
async fn new_device_held_until_cross_signed(trust: &str) -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let env = [
        ("KEYHOLDER_TRUST", trust),
        ("KEYHOLDER_RETRY_SECS", "1"),
        ("KEYHOLDER_HOLD_ALERT_SECS", "2"),
    ];
    let (s, mut kh) = setup(&url, &url, &env).await?;
    let second = Owner::login(&url, &s.owner.user, &s.owner.password, false).await?;
    second.send(&s.room, "from the new device").await?;
    let held = kh.expect("held").await?;
    eprintln!("new device ({trust}): held because {}", held["reason"]);
    kh.quiet(QUICK).await?;

    s.owner.cross_sign(&second.device_id()).await?;
    let m = kh.take("from the new device").await?;
    assert_eq!(m["device"], second.device_id().as_str());
    kh.quiet(QUICK).await
}

#[tokio::test(flavor = "multi_thread")]
async fn new_device_held_until_cross_signed_check() -> anyhow::Result<()> {
    new_device_held_until_cross_signed("check").await
}

#[tokio::test(flavor = "multi_thread")]
async fn new_device_held_until_cross_signed_strict() -> anyhow::Result<()> {
    new_device_held_until_cross_signed("strict").await
}

/// A hostile homeserver resends an old encrypted message as a new event.
#[tokio::test(flavor = "multi_thread")]
async fn replayed_message_is_refused() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[]).await?;
    let original = s.owner.send(&s.room, "approve abcdef").await?;
    kh.take("approve abcdef").await?;
    s.owner.replay(&s.room, &original).await?;
    let r = kh.expect("refused").await?;
    assert!(
        r["reason"].as_str().unwrap().starts_with("replay of"),
        "{r}"
    );
    kh.quiet(QUICK).await
}

#[tokio::test(flavor = "multi_thread")]
async fn unencrypted_message_is_refused() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[]).await?;
    s.owner.send_unencrypted(&s.room, "plain").await?;
    assert_eq!(
        kh.expect("refused").await?["reason"],
        "the message was not encrypted"
    );
    // Element sends its request to verify unencrypted: it is passed over
    // quietly, neither refused nor delivered.
    s.owner
        .send_unencrypted_content(
            &s.room,
            json!({"msgtype": "m.key.verification.request", "body": "verify",
                   "from_device": "D", "methods": ["m.sas.v1"], "to": s.agent}),
        )
        .await?;
    s.owner.send(&s.room, "encrypted").await?;
    kh.take("encrypted").await?;
    kh.quiet(QUICK).await
}

/// The agent joined, and the owner wrote, before the key holder first
/// recorded where to start in the room: delivery starts at the join, so
/// nothing is lost.
#[tokio::test(flavor = "multi_thread")]
async fn messages_between_join_and_first_run() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let owner = Owner::new(&url).await?;
    let mut kh = KeyHolder::new(&url)?;
    kh.set("KEYHOLDER_HOLD_ALERT_SECS", "1");
    kh.set("KEYHOLDER_RETRY_SECS", "1");
    kh.login().await?;
    let agent = kh.user.clone().unwrap();
    kh.trust(&owner.user).await?;
    owner.verify(&agent).await?;
    let room = owner.create_room(&agent).await?;
    owner.send(&room, "before the join").await?;
    kh.join_directly(&room).await?;
    owner.wait_joined(&room, &agent).await?;
    for t in ["early 1", "early 2", "early 3"] {
        owner.send(&room, t).await?;
    }
    kh.grant(&room)?;
    let mut run = kh.start().await?;
    for t in ["early 1", "early 2", "early 3"] {
        run.take(t).await?;
    }
    run.quiet(QUICK).await
}

/// The owner writes before the agent has verified the owner. The room key
/// arrives while the owner is unverified, which the library never revisits;
/// the key holder's own check must deliver these messages once the owner is
/// verified, including later ones encrypted with the same key.
#[tokio::test(flavor = "multi_thread")]
async fn messages_before_the_owner_is_verified() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let owner = Owner::new(&url).await?;
    let mut kh = KeyHolder::new(&url)?;
    kh.set("KEYHOLDER_HOLD_ALERT_SECS", "1");
    kh.set("KEYHOLDER_RETRY_SECS", "1");
    kh.login().await?;
    let agent = kh.user.clone().unwrap();
    owner.verify(&agent).await?;
    let room = owner.create_room(&agent).await?;
    kh.grant(&room)?;
    kh.set_owner_unverified(&owner.user)?;
    let mut run = kh.start().await?;
    owner.wait_joined(&room, &agent).await?;
    owner.send(&room, "before verification").await?;
    let held = run.expect("held").await?;
    assert_eq!(held["reason"], "the owner's identity is not verified");
    run.kill().await?;

    kh.trust(&owner.user).await?;
    let mut run = kh.start().await?;
    run.take("before verification").await?;
    owner.send(&room, "after verification").await?;
    run.take("after verification").await?;
    run.quiet(QUICK).await
}

/// A send is retried after the key holder crashed straight after posting
/// it: the retry, under the same request id, posts nothing new.
#[tokio::test(flavor = "multi_thread")]
async fn a_send_retried_after_a_crash() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[]).await?;
    let send =
        json!({"type": "send", "request": "reply-crash", "room": s.room, "body": "posted once"});
    kh.write(send.clone()).await?;
    // Killed as soon as the request is written: whether the post went out
    // or not, the retry must leave one copy.
    kh.kill().await?;
    let mut kh = s.kh.start().await?;
    kh.write(send.clone()).await?;
    let sent = kh.expect("sent").await?;
    kh.write(send).await?;
    assert_eq!(kh.expect("sent").await?["event_id"], sent["event_id"]);
    tokio::time::sleep(Duration::from_secs(2)).await;
    assert_eq!(s.owner.count(&s.room, "posted once").await?, 1);
    kh.quiet(QUICK).await
}

/// Others claim every one-time key of the agent's device: a new device of
/// the owner still reaches it, through its fallback key, and the key
/// holder uploads new one-time keys.
#[tokio::test(flavor = "multi_thread")]
async fn one_time_keys_running_out() -> anyhow::Result<()> {
    use matrix_sdk::ruma::{OneTimeKeyAlgorithm, api::client::keys::claim_keys};
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[]).await?;
    let device: matrix_sdk::ruma::OwnedDeviceId = s.kh.device.clone().unwrap().into();
    let claim = || async {
        let req = claim_keys::v3::Request::new(
            [(
                s.agent.clone(),
                [(device.clone(), OneTimeKeyAlgorithm::SignedCurve25519)].into(),
            )]
            .into(),
        );
        let resp = s.owner.client.send(req).await?;
        let keys = resp
            .one_time_keys
            .get(&s.agent)
            .and_then(|d| d.get(&device))
            .cloned()
            .unwrap_or_default();
        let fallback = keys.values().any(|k| {
            k.deserialize_as::<serde_json::Value>()
                .map(|v| v["fallback"] == true)
                .unwrap_or(false)
        });
        anyhow::Ok((keys.len(), fallback))
    };
    let mut claimed = 0;
    loop {
        let (n, fallback) = claim().await?;
        assert!(n > 0, "the agent's device has no keys to claim at all");
        if fallback {
            break;
        }
        claimed += 1;
        assert!(claimed < 500, "never reached the fallback key");
    }
    eprintln!("one-time keys: claimed {claimed}, then the fallback key");
    let second = Owner::login(&url, &s.owner.user, &s.owner.password, false).await?;
    s.owner.cross_sign(&second.device_id()).await?;
    second.wait_for_device(&s.agent, device.as_str()).await?;
    second.send(&s.room, "after the keys ran out").await?;
    kh.take("after the keys ran out").await?;
    // The key holder notices and uploads new one-time keys.
    let mut replenished = false;
    for _ in 0..60 {
        if !claim().await?.1 {
            replenished = true;
            break;
        }
        tokio::time::sleep(Duration::from_secs(1)).await;
    }
    assert!(replenished, "no new one-time keys were uploaded");
    kh.quiet(QUICK).await
}

/// The owner resets their identity, as after losing every device and the
/// recovery key: messages from the new identity are not obeyed, and the
/// owner is told why.
#[tokio::test(flavor = "multi_thread")]
async fn the_owners_identity_reset() -> anyhow::Result<()> {
    use matrix_sdk::ruma::api::client::uiaa;
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let env = [
        ("KEYHOLDER_RETRY_SECS", "1"),
        ("KEYHOLDER_HOLD_ALERT_SECS", "2"),
    ];
    let (s, mut kh) = setup(&url, &url, &env).await?;
    s.owner.send(&s.room, "before the reset").await?;
    kh.take("before the reset").await?;
    let handle = s
        .owner
        .client
        .encryption()
        .recovery()
        .reset_identity()
        .await?
        .ok_or_else(|| anyhow::anyhow!("no reset was needed"))?;
    let mut pw = uiaa::Password::new(
        uiaa::UserIdentifier::from(&s.owner.user),
        s.owner.password.clone(),
    );
    if let matrix_sdk::encryption::CrossSigningResetAuthType::Uiaa(info) = handle.auth_type() {
        pw.session = info.session.clone();
    }
    handle.reset(Some(uiaa::AuthData::Password(pw))).await?;
    eprintln!("identity reset");
    s.owner.send(&s.room, "after the reset").await?;
    let held = kh.expect("held").await?;
    eprintln!("after the reset: held because {}", held["reason"]);
    assert!(
        held["reason"]
            .as_str()
            .unwrap()
            .contains("identity has changed"),
        "{held}"
    );
    kh.quiet(QUICK).await?;
    kh.kill().await?;

    // The owner compares emoji with the agent again, in their direct chat as
    // Element would; then the held message is delivered.
    s.owner
        .client
        .get_room(&s.room)
        .unwrap()
        .set_is_direct(true)
        .await?;
    let (mut child, mut stdin, mut lines) = s.kh.spawn(&["verify", s.owner.user.as_str()])?;
    let (owner_emoji, sas) = s.owner.start_verification(&s.agent).await?;
    let shown = loop {
        let line = tokio::time::timeout(WAIT, lines.recv()).await?.unwrap();
        if line["type"] == "emoji" {
            break line;
        }
    };
    let agent_emoji: Vec<String> = shown["emoji"]
        .as_array()
        .unwrap()
        .iter()
        .map(|e| e["symbol"].as_str().unwrap().to_string())
        .collect();
    assert_eq!(agent_emoji, owner_emoji);
    sas.confirm().await?;
    stdin.write_all(b"yes\n").await?;
    loop {
        let line = tokio::time::timeout(WAIT, lines.recv()).await?.unwrap();
        if line["type"] == "verified" {
            break;
        }
    }
    assert!(tokio::time::timeout(WAIT, child.wait()).await??.success());
    let mut kh = s.kh.start().await?;
    kh.take("after the reset").await?;
    kh.quiet(QUICK).await
}

/// The owner's client shares room keys only with devices their owners have
/// cross-signed, as Element does with "exclude insecure devices" on: the
/// agent's device is cross-signed, so it still receives them.
#[tokio::test(flavor = "multi_thread")]
async fn an_owner_sharing_only_with_cross_signed_devices() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let owner = Owner::new_strict(&url).await?;
    let mut kh = KeyHolder::new(&url)?;
    kh.login().await?;
    let agent = kh.user.clone().unwrap();
    kh.trust(&owner.user).await?;
    owner.verify(&agent).await?;
    let room = owner.create_room(&agent).await?;
    kh.grant(&room)?;
    let mut run = kh.start().await?;
    owner.wait_joined(&room, &agent).await?;
    owner.send(&room, "to cross-signed devices only").await?;
    run.take("to cross-signed devices only").await?;
    run.quiet(QUICK).await
}

/// A stranger joins the agent's room: the key holder holds the owner's
/// messages there and refuses the agent's sends, until the owner accepts
/// that exact change; a further change needs accepting again.
#[tokio::test(flavor = "multi_thread")]
async fn an_unexpected_member_stops_the_room() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let env = [
        ("KEYHOLDER_RETRY_SECS", "1"),
        ("KEYHOLDER_HOLD_ALERT_SECS", "2"),
    ];
    let (s, mut kh) = setup(&url, &url, &env).await?;
    s.owner.send(&s.room, "before the stranger").await?;
    kh.take("before the stranger").await?;

    let stranger = Owner::new(&url).await?;
    s.owner
        .client
        .get_room(&s.room)
        .unwrap()
        .invite_user_by_id(&stranger.user)
        .await?;
    stranger.client.join_room_by_id(&s.room).await?;
    s.owner.wait_joined(&s.room, &stranger.user).await?;
    s.owner.send(&s.room, "after the stranger").await?;
    let held = kh.expect("held").await?;
    let reason = held["reason"].as_str().unwrap().to_string();
    assert!(reason.contains("new members"), "{reason}");
    assert!(reason.contains(stranger.user.as_str()), "{reason}");
    kh.write(json!({"type": "send", "request": "reply-x", "room": s.room, "body": "to whom?"}))
        .await?;
    let refused = kh.expect("send_failed").await?;
    assert!(
        refused["reason"]
            .as_str()
            .unwrap()
            .contains("the room has changed"),
        "{refused}"
    );

    // The root service shows the owner the change and its digest; the owner
    // accepts it, and the held message is delivered.
    let suspended: serde_json::Value = serde_json::from_str(&std::fs::read_to_string(
        s.kh.dir.path().join("state").join("suspended.json"),
    )?)?;
    let digest = suspended[s.room.as_str()]["digest"]
        .as_str()
        .unwrap()
        .to_string();
    std::fs::write(
        s.kh.dir.path().join("state").join("accepted"),
        format!("{} {digest}\n", s.room),
    )?;
    kh.take("after the stranger").await?;
    kh.write(json!({"type": "send", "request": "reply-y", "room": s.room, "body": "accepted"}))
        .await?;
    kh.expect("sent").await?;

    // Raising the stranger's power is a further change, not accepted yet.
    let room = s.owner.client.get_room(&s.room).unwrap();
    room.update_power_levels(vec![(&stranger.user, 50.into())])
        .await?;
    tokio::time::sleep(Duration::from_secs(2)).await;
    s.owner.send(&s.room, "after the promotion").await?;
    let held = kh.expect("held").await?;
    assert!(
        held["reason"].as_str().unwrap().contains("power levels"),
        "{held}"
    );
    kh.quiet(QUICK).await
}

/// A hostile homeserver. It cannot read or change the
/// encrypted part of a message, but it can change the rest, and invent
/// unencrypted events in the owner's name. Through the proxy, which rewrites
/// the room history the key holder reads, it adds a forged reaction from the owner
/// and a forged unencrypted "yes" reply in a thread, and then gives genuine
/// encrypted messages a forged reply, thread or edit relation. The reaction
/// is passed over, the forged message refused, and each genuine message
/// reaches the bridge once, with its own text.
#[tokio::test(flavor = "multi_thread")]
async fn forged_relations_and_reactions_from_the_homeserver() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let proxy = Proxy::start(&url).await?;
    let (s, mut kh) = setup(&url, &proxy.url, &[]).await?;
    s.owner.send(&s.room, "first").await?;
    let target = kh.take("first").await?["event_id"]
        .as_str()
        .unwrap()
        .to_string();
    // The proxy expands $ in its replacements, and event ids begin with one.
    let esc = |v: serde_json::Value| v.to_string().replace('$', "$$");
    let owner = s.owner.user.to_string();
    let reaction = json!({"type": "m.reaction", "sender": owner, "event_id": "$forgedreaction",
        "origin_server_ts": 1, "unsigned": {"age": 1},
        "content": {"m.relates_to": {"rel_type": "m.annotation", "event_id": target, "key": "yes"}}});
    let reply = json!({"type": "m.room.message", "sender": owner, "event_id": "$forgedreply",
        "origin_server_ts": 1, "unsigned": {"age": 1},
        "content": {"msgtype": "m.text", "body": "yes AB", "m.relates_to": {"rel_type": "m.thread",
            "event_id": target, "is_falling_back": true, "m.in_reply_to": {"event_id": target}}}});
    proxy
        .rules(json!([{"path": "/messages$", "action": "rewrite",
            "find": r#""chunk":\[\{"#,
            "replace": format!(r#""chunk":[{},{},{{"#, esc(reaction), esc(reply))}]))
        .await?;
    s.owner.send(&s.room, "second").await?;
    // The forged events come before the genuine one, perhaps more than once.
    let mut refused = 0;
    loop {
        let v = kh
            .next(Duration::from_secs(60))
            .await
            .ok_or_else(|| anyhow::anyhow!("nothing"))?;
        match v["type"].as_str() {
            Some("refused") => {
                assert_eq!(v["event_id"], "$forgedreply", "{v}");
                assert_eq!(v["reason"], "the message was not encrypted");
                refused += 1;
            }
            Some("message") => {
                assert_eq!(v["content"]["body"], "second", "{v}");
                kh.ack(&v["event_id"]).await?;
                break;
            }
            _ => anyhow::bail!("unexpected line {v}"),
        }
    }
    assert!(refused >= 1, "the forged message was not refused");
    proxy.clear().await?;
    while let Some(v) = kh.next(QUICK).await {
        assert!(
            v["type"] == "refused" && v["event_id"] == "$forgedreply",
            "{v}"
        );
    }
    // The relation of a genuine encrypted message is outside its encryption.
    for (text, relation) in [
        (
            "third",
            json!({"rel_type": "m.thread", "event_id": target,
            "is_falling_back": true, "m.in_reply_to": {"event_id": target}}),
        ),
        (
            "fourth",
            json!({"rel_type": "m.replace", "event_id": target}),
        ),
    ] {
        proxy
            .rules(json!([{"path": "/messages$", "action": "rewrite",
                "find": r#""content":\{"algorithm":"m\.megolm\.v1\.aes-sha2","ciphertext""#,
                "replace": format!(r#""content":{{"m.relates_to":{},"algorithm":"m.megolm.v1.aes-sha2","ciphertext""#,
                    esc(relation.clone()))}]))
            .await?;
        s.owner.send(&s.room, text).await?;
        // The forged relation reaches the bridge, which never reads it; the
        // text is the owner's own.
        let m = kh.take(text).await?;
        assert_eq!(
            m["content"]["m.relates_to"]["rel_type"], relation["rel_type"],
            "{m}"
        );
        proxy.clear().await?;
    }
    kh.quiet(QUICK).await
}

/// The self-check's report beside the store (audit.rs).
fn audit_report(s: &Setup) -> anyhow::Result<serde_json::Value> {
    let text = std::fs::read_to_string(s.kh.dir.path().join("state").join("audit.json"))?;
    Ok(serde_json::from_str(&text)?)
}

/// The self-check. The homeserver hides a message from
/// delivery, which reads the room forwards, by giving it another type there,
/// as a fault or a hostile server might; the self-check, which reads the room
/// backwards, finds it missing, tells the owner, and has it passed on.
#[tokio::test(flavor = "multi_thread")]
async fn the_self_check_finds_a_missed_message() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let proxy = Proxy::start(&url).await?;
    let (s, mut kh) = setup(
        &url,
        &proxy.url,
        &[("KEYHOLDER_AUDIT_SECS", "2"), ("KEYHOLDER_RETRY_SECS", "1")],
    )
    .await?;
    s.owner.send(&s.room, "one").await?;
    kh.take("one").await?;
    proxy
        .rules(
            json!([{"path": "/messages$", "query": "(^|&)dir=f(&|$)", "action": "rewrite",
            "find": r#""type":"m\.room\.encrypted""#, "replace": r#""type":"m.room.hidden""#}]),
        )
        .await?;
    let two = s.owner.send(&s.room, "two").await?;
    proxy.wait_for("/messages", "rewrite").await?;
    tokio::time::sleep(Duration::from_secs(1)).await;
    proxy.clear().await?;
    s.owner.send(&s.room, "three").await?;
    let (mut told, mut delivered) = (false, Vec::new());
    while delivered.len() < 2 {
        let v = kh
            .next(Duration::from_secs(60))
            .await
            .ok_or_else(|| anyhow::anyhow!("nothing more; delivered {delivered:?}"))?;
        match v["type"].as_str() {
            Some("held") => {
                assert_eq!(v["event_id"], two.as_str(), "{v}");
                assert!(
                    v["reason"]
                        .as_str()
                        .unwrap()
                        .starts_with("the self-check found")
                );
                told = true;
            }
            Some("message") => {
                if v["content"]["body"] == "two" {
                    assert!(told, "passed on before the owner was told");
                }
                delivered.push(v["content"]["body"].as_str().unwrap().to_string());
                kh.ack(&v["event_id"]).await?;
            }
            _ => anyhow::bail!("unexpected line {v}"),
        }
    }
    delivered.sort();
    assert_eq!(delivered, ["three", "two"]);
    tokio::time::sleep(Duration::from_secs(3)).await;
    let report = audit_report(&s)?;
    assert_eq!(report["missing_total"], 1, "{report}");
    assert_eq!(report["missing"], json!([]), "{report}");
    assert_eq!(report["rooms"], 1, "{report}");
    kh.quiet(QUICK).await
}

/// A delivery stuck beyond the limit: the bridge never acknowledges a
/// message. The self-check goes on while delivery waits, and its report
/// names the message; once it is acknowledged, the owner is not told it was
/// stuck, and the next report is clear.
#[tokio::test(flavor = "multi_thread")]
async fn the_self_check_flags_a_stuck_delivery() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(
        &url,
        &url,
        &[("KEYHOLDER_AUDIT_SECS", "1"), ("KEYHOLDER_STUCK_SECS", "2")],
    )
    .await?;
    let id = s.owner.send(&s.room, "waits").await?;
    let m = kh.expect("message").await?;
    let mut stuck = json!([]);
    for _ in 0..20 {
        tokio::time::sleep(Duration::from_secs(1)).await;
        if let Ok(report) = audit_report(&s) {
            stuck = report["stuck"].clone();
            if stuck.as_array().is_some_and(|a| !a.is_empty()) {
                break;
            }
        }
    }
    assert_eq!(stuck[0]["event_id"], id.as_str(), "{stuck}");
    kh.ack(&m["event_id"]).await?;
    kh.quiet(QUICK).await?;
    assert_eq!(audit_report(&s)?["stuck"], json!([]));
    Ok(())
}
