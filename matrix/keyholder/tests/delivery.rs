//! Failure tests for the key holder. Each test makes its own
//! owner, agent and room on the local test homeserver.

// matrix-sdk's futures are deep; its documentation asks for this.
#![recursion_limit = "256"]

mod common;
mod shared_rooms;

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

/// Each message says how many more of the owner's wait behind it, so that
/// the bridge can tell a backlog from its first message.
#[tokio::test(flavor = "multi_thread")]
async fn waiting_messages_are_counted() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, kh) = setup(&url, &url, &[]).await?;
    kh.kill().await?;
    let texts: Vec<String> = (0..4).map(|i| format!("waiting message {i}")).collect();
    for t in &texts {
        s.owner.send(&s.room, t).await?;
    }
    let mut kh = s.kh.start().await?;
    for (i, t) in texts.iter().enumerate() {
        let m = kh.take(t).await?;
        assert_eq!(
            m["waiting"].as_u64().unwrap_or(0),
            (texts.len() - 1 - i) as u64,
            "{t}: {m}"
        );
    }
    // A message that arrives with nothing behind it says nothing.
    s.owner.send(&s.room, "alone").await?;
    let m = kh.take("alone").await?;
    assert!(m.get("waiting").is_none(), "{m}");
    kh.quiet(QUICK).await
}

/// A file the owner sends is fetched, checked against its hash and
/// decrypted, and left where the bridge can take it; the message that goes
/// on carries the file's name, but neither its key nor its address.
#[tokio::test(flavor = "multi_thread")]
async fn a_file_is_fetched_checked_and_decrypted() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let files = tempfile::tempdir()?;
    let dir = files.path().to_str().unwrap();
    let (s, mut kh) = setup(&url, &url, &[("KEYHOLDER_FILES_DIR", dir)]).await?;
    let data: Vec<u8> = (0..70_000u32).map(|i| (i % 251) as u8).collect();
    s.owner
        .send_file(&s.room, "report.pdf", "application/pdf", data.clone())
        .await?;
    let m = kh.take("report.pdf").await?;
    assert_eq!(m["content"]["msgtype"], "m.file", "{m}");
    assert_eq!(m["content"]["info"]["mimetype"], "application/pdf", "{m}");
    assert!(m["content"].get("file").is_none(), "the key went on: {m}");
    assert_eq!(m["file"]["size"], data.len());
    let path = std::path::PathBuf::from(m["file"]["path"].as_str().unwrap());
    assert!(path.starts_with(files.path()), "{m}");
    assert_eq!(std::fs::read(&path)?, data);
    let mode = std::os::unix::fs::PermissionsExt::mode(&std::fs::metadata(&path)?.permissions());
    assert_eq!(mode & 0o777, 0o640);
    // Nothing else is left behind, and an ordinary message still carries
    // no file.
    assert_eq!(std::fs::read_dir(files.path())?.count(), 1);
    // A homeserver that sends the file's message again as a new event is
    // refused, as for any replay, and the file fetched for it is not kept.
    s.owner
        .replay(&s.room, &m["event_id"].as_str().unwrap().try_into()?)
        .await?;
    let r = kh.expect("refused").await?;
    assert!(
        r["reason"].as_str().unwrap().starts_with("replay of"),
        "{r}"
    );
    assert_eq!(std::fs::read_dir(files.path())?.count(), 1);
    s.owner.send(&s.room, "and some words").await?;
    let m = kh.take("and some words").await?;
    assert!(m.get("file").is_none(), "{m}");
    kh.quiet(QUICK).await
}

/// A file larger than the limit is refused: by the size its message gives,
/// and, if the message understates it, as soon as the download passes the
/// limit. Nothing of it is kept.
#[tokio::test(flavor = "multi_thread")]
async fn a_file_too_large_is_refused() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let files = tempfile::tempdir()?;
    let env = [
        ("KEYHOLDER_FILES_DIR", files.path().to_str().unwrap()),
        ("KEYHOLDER_MAX_FILE_BYTES", "1000"),
    ];
    let (s, mut kh) = setup(&url, &url, &env).await?;
    s.owner
        .send_file(
            &s.room,
            "big.bin",
            "application/octet-stream",
            vec![7; 5000],
        )
        .await?;
    let r = kh.expect("refused").await?;
    assert!(
        r["reason"]
            .as_str()
            .unwrap()
            .contains("larger than the limit of 1 MB"),
        "{r}"
    );
    let file = s.owner.upload_encrypted(&vec![7; 5000]).await?;
    s.owner
        .send_content(
            &s.room,
            json!({"msgtype": "m.file", "body": "small.bin", "file": file, "info": {"size": 10}}),
        )
        .await?;
    let r = kh.expect("refused").await?;
    assert!(
        r["reason"]
            .as_str()
            .unwrap()
            .contains("larger than the limit"),
        "{r}"
    );
    assert_eq!(std::fs::read_dir(files.path())?.count(), 0);
    // One within the limit still arrives.
    s.owner
        .send_file(&s.room, "small.txt", "text/plain", b"hello".to_vec())
        .await?;
    let m = kh.take("small.txt").await?;
    assert_eq!(
        std::fs::read(m["file"]["path"].as_str().unwrap())?,
        b"hello"
    );
    kh.quiet(QUICK).await
}

/// A file whose bytes are not those the owner's message vouches for, one
/// that was never encrypted, one whose address is not an address, and one
/// the homeserver does not have are all refused, each for its reason.
#[tokio::test(flavor = "multi_thread")]
async fn a_file_that_cannot_be_trusted_is_refused() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let files = tempfile::tempdir()?;
    let dir = files.path().to_str().unwrap();
    let (s, mut kh) = setup(&url, &url, &[("KEYHOLDER_FILES_DIR", dir)]).await?;
    let good = s.owner.upload_encrypted(b"the real bytes").await?;
    let other = s.owner.upload_encrypted(b"some other bytes").await?;

    // The homeserver gives other bytes than the message's hash vouches for.
    let mut swapped = good.clone();
    swapped["url"] = other["url"].clone();
    // The message names no encrypted file, only a plain address.
    let plain = json!({"msgtype": "m.file", "body": "plain.txt", "url": good["url"]});
    let mut odd = good.clone();
    odd["url"] = json!("mxc://example.org/../../etc/passwd");
    let mut gone = good.clone();
    let server = good["url"].as_str().unwrap().rsplit_once('/').unwrap().0;
    gone["url"] = json!(format!("{server}/doesnotexist"));
    for (content, want) in [
        (
            json!({"msgtype": "m.file", "body": "swapped.txt", "file": swapped}),
            "does not match the hash",
        ),
        (plain, "was not encrypted"),
        (
            json!({"msgtype": "m.image", "body": "odd.png", "file": odd}),
            "address cannot be read",
        ),
        (
            json!({"msgtype": "m.file", "body": "gone.txt", "file": gone}),
            "the homeserver does not have it",
        ),
    ] {
        s.owner.send_content(&s.room, content).await?;
        let r = kh.expect("refused").await?;
        assert!(r["reason"].as_str().unwrap().contains(want), "{want}: {r}");
    }
    assert_eq!(std::fs::read_dir(files.path())?.count(), 0);
    // The untouched file still arrives.
    s.owner
        .send_content(
            &s.room,
            json!({"msgtype": "m.file", "body": "good.txt", "file": good}),
        )
        .await?;
    let m = kh.take("good.txt").await?;
    assert_eq!(
        std::fs::read(m["file"]["path"].as_str().unwrap())?,
        b"the real bytes"
    );
    kh.quiet(QUICK).await
}

/// A file the bridge leaves for the key holder is encrypted, uploaded and
/// posted once for a request, to a granted room only, and then removed;
/// the owner can fetch and decrypt it. The file is named by one name in the
/// key holder's own folder, never by a path.
#[tokio::test(flavor = "multi_thread")]
async fn a_file_is_sent_encrypted_once() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let out = tempfile::tempdir()?;
    let env = [
        ("KEYHOLDER_SEND_DIR", out.path().to_str().unwrap()),
        ("KEYHOLDER_MAX_FILE_BYTES", "100000"),
    ];
    let (s, mut kh) = setup(&url, &url, &env).await?;
    let data: Vec<u8> = (0..50_000u32).map(|i| (i % 249) as u8).collect();
    std::fs::write(out.path().join("f1"), &data)?;
    let send = json!({"type": "send_file", "request": "file-1", "room": s.room, "file": "f1",
        "name": "results.csv", "mimetype": "text/csv", "caption": "The results you asked for."});
    kh.write(send.clone()).await?;
    let first = kh.expect("sent").await?;
    kh.write(send).await?;
    let second = kh.expect("sent").await?;
    assert_eq!(first["event_id"], second["event_id"]);
    assert!(!out.path().join("f1").exists(), "the sent file was left");
    let event = first["event_id"].as_str().unwrap().try_into()?;
    let content = s.owner.read(&s.room, &event).await?;
    assert_eq!(content["msgtype"], "m.file", "{content}");
    assert_eq!(content["filename"], "results.csv", "{content}");
    assert_eq!(content["body"], "The results you asked for.", "{content}");
    assert_eq!(content["info"]["mimetype"], "text/csv", "{content}");
    assert!(
        content["file"]["url"].is_string(),
        "not encrypted: {content}"
    );
    assert_eq!(s.owner.fetch_file(&content).await?, data);

    // Each of these is refused, and nothing is posted.
    std::fs::write(out.path().join("f2"), b"small")?;
    std::fs::write(out.path().join("big"), vec![1u8; 200_000])?;
    std::os::unix::fs::symlink("/etc/hostname", out.path().join("link"))?;
    let outside = out.path().parent().unwrap().join("outside-the-folder");
    std::fs::write(&outside, b"not for sending")?;
    let up = format!("../{}", outside.file_name().unwrap().to_str().unwrap());
    for (room, file, want) in [
        ("!other:localhost", "f2", "the room is not granted"),
        (
            s.room.as_str(),
            up.as_str(),
            "the file is not named by one plain name",
        ),
        (
            s.room.as_str(),
            outside.to_str().unwrap(),
            "the file is not named by one plain name",
        ),
        (s.room.as_str(), "link", "there is no such file to send"),
        (s.room.as_str(), "missing", "there is no such file to send"),
        (s.room.as_str(), "big", "the file is larger than the limit"),
    ] {
        kh.write(
            json!({"type": "send_file", "request": format!("bad-{file}-{}", room.len()),
            "room": room, "file": file, "name": "x.txt"}),
        )
        .await?;
        let r = kh.expect("send_failed").await?;
        assert_eq!(r["reason"], want, "{file}: {r}");
        assert_eq!(r["retry"], false, "{r}");
    }
    std::fs::remove_file(&outside)?;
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
        // The bridge posts the notice, which is then not given again.
        let request = format!("held-{}", held["event_id"].as_str().unwrap());
        let sent = send_as_agent(&mut kh, s.room.as_str(), &request, "held").await;
        assert_eq!(sent["type"], "sent", "{sent}");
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

/// Keeps every room key from the key holder: its requests for new events
/// fail, and it learns of messages from the rooms' history alone.
async fn keep_keys_out(proxy: &Proxy) -> anyhow::Result<()> {
    proxy.rules(json!([no_sync()])).await?;
    proxy.wait_for("/sync", "fail").await
}

fn no_sync() -> serde_json::Value {
    json!({"method": "GET", "path": "/sync$", "action": "fail", "status": 404})
}

/// Lets the keys in, and returns once the key holder has them: it asks for
/// new events one request at a time, so when the second is made, all that
/// the first brought is in its store. A request held back stays so.
async fn let_keys_in(proxy: &Proxy) -> anyhow::Result<()> {
    proxy
        .rules(json!([
            {"method": "GET", "path": "/sync$", "action": "delay", "delay_ms": 1, "times": 1},
            {"method": "GET", "path": "/sync$", "action": "hold", "times": 1},
        ]))
        .await?;
    proxy.wait_for("/sync", "hold").await
}

/// One key opens two held messages, and it arrives when the key holder has
/// tried the first again and not yet the second. They come in the order in
/// which they were sent.
#[tokio::test(flavor = "multi_thread")]
async fn held_messages_keep_their_order() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let proxy = Proxy::start(&url).await?;
    let env = [
        ("KEYHOLDER_RETRY_SECS", "1"),
        ("KEYHOLDER_HOLD_ALERT_SECS", "2"),
    ];
    let (s, mut kh) = setup(&url, &proxy.url, &env).await?;
    keep_keys_out(&proxy).await?;
    s.owner.send(&s.room, "one").await?;
    let two = s.owner.send(&s.room, "two").await?;
    kh.expect("held").await?;
    kh.expect("held").await?;

    let path = format!("/event/{}$", two.as_str().replace('$', "\\$"));
    proxy
        .rules(json!([no_sync(), {"method": "GET", "path": path, "action": "hold"}]))
        .await?;
    proxy.wait_for(two.as_str(), "hold").await?;
    let_keys_in(&proxy).await?;
    proxy.clear().await?;
    proxy.release().await?;

    kh.take("one").await?;
    kh.take("two").await?;
    kh.quiet(QUICK).await
}

/// The same, where the second message is a new one: its key arrives when
/// the key holder has tried the held message again and is reading what is
/// new in the room.
#[tokio::test(flavor = "multi_thread")]
async fn a_held_message_goes_before_a_new_one() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let proxy = Proxy::start(&url).await?;
    let env = [
        ("KEYHOLDER_RETRY_SECS", "1"),
        ("KEYHOLDER_HOLD_ALERT_SECS", "2"),
    ];
    let (s, mut kh) = setup(&url, &proxy.url, &env).await?;
    keep_keys_out(&proxy).await?;
    s.owner.send(&s.room, "one").await?;
    kh.expect("held").await?;

    proxy
        .rules(json!([no_sync(), {"method": "GET", "path": "/messages$", "action": "hold"}]))
        .await?;
    proxy.wait_for("/messages", "hold").await?;
    s.owner.send(&s.room, "two").await?;
    let_keys_in(&proxy).await?;
    proxy.clear().await?;
    proxy.release().await?;

    kh.take("one").await?;
    kh.take("two").await?;
    kh.quiet(QUICK).await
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
        pw.session = Some(info.session().to_owned());
    }
    handle.reset(uiaa::AuthData::Password(pw)).await?;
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
    s.owner.make_direct(&s.room).await?;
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

/// The owner resets their identity and compares emoji with another agent on
/// the machine. This one is handed the new identity's public key while it
/// runs, and delivers what it held, with no comparison of its own. Another
/// key changes nothing: only the one that the homeserver shows counts.
#[tokio::test(flavor = "multi_thread")]
async fn a_confirmed_identity_is_handed_on() -> anyhow::Result<()> {
    use matrix_sdk::ruma::api::client::uiaa;
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let dir = tempfile::tempdir()?;
    let file = dir.path().join("identity");
    let env = [
        ("KEYHOLDER_RETRY_SECS", "1"),
        ("KEYHOLDER_HOLD_ALERT_SECS", "2"),
        ("KEYHOLDER_IDENTITY_FILE", file.to_str().unwrap()),
    ];
    let (s, mut kh) = setup(&url, &url, &env).await?;
    let me = |out: String| -> anyhow::Result<serde_json::Value> {
        Ok(serde_json::from_str(out.lines().last().unwrap_or("{}"))?)
    };
    let master = async || -> anyhow::Result<String> {
        let id = s
            .owner
            .client
            .encryption()
            .request_user_identity(&s.owner.user)
            .await?
            .ok_or_else(|| anyhow::anyhow!("the owner has no identity"))?;
        Ok(id.master_key().get_first_key().unwrap().to_base64())
    };
    s.owner.send(&s.room, "before the reset").await?;
    kh.take("before the reset").await?;
    let old = master().await?;
    assert_eq!(
        me(s.kh.command_output(&["whoami"], &[]).await?)?["identity"],
        old.as_str(),
        "the identity confirmed by emoji is recorded"
    );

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
        pw.session = Some(info.session().to_owned());
    }
    handle.reset(uiaa::AuthData::Password(pw)).await?;
    let new = master().await?;
    assert_ne!(old, new);
    s.owner.send(&s.room, "after the reset").await?;
    let held = kh.expect("held").await?;
    assert!(
        held["reason"]
            .as_str()
            .unwrap()
            .contains("identity has changed"),
        "{held}"
    );
    // The old identity, a made-up one and an empty file change nothing.
    for wrong in [old.as_str(), &"A".repeat(43), ""] {
        std::fs::write(&file, wrong)?;
        kh.quiet(Duration::from_millis(2500)).await?;
    }
    assert_eq!(
        me(s.kh.command_output(&["whoami"], &[]).await?)?["identity"],
        old.as_str()
    );

    std::fs::write(&file, format!("{new}\n"))?;
    kh.take("after the reset").await?;
    assert_eq!(
        me(s.kh.command_output(&["whoami"], &[]).await?)?["identity"],
        new.as_str()
    );
    // It trusts the owner in the other direction too: its answers go out.
    let sent = send_as_agent(&mut kh, s.room.as_str(), "answer-1", "I hear you").await;
    assert_eq!(sent["type"], "sent", "{sent}");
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

/// A poll the bridge asks for is posted encrypted, and a vote in it comes
/// back as a message naming the choice, read from inside the encryption:
/// Element's form and the stable one alike. A vote with no choice, or one
/// not encrypted, is passed over. Ending the poll posts its end.
#[tokio::test(flavor = "multi_thread")]
async fn a_vote_in_a_poll_names_its_choice() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[]).await?;
    let secret = "0123456789abcdef0123456789abcdef";
    let (yes, no) = (format!("{secret}-yes"), format!("{secret}-no"));
    kh.write(
        json!({"type": "send_poll", "request": "poll-1", "room": s.room,
        "body": "Permission KX: answer yes KX or no KX.", "question": "Permission KX: shell ls",
        "answers": [{"id": yes, "text": "Allow once"}, {"id": no, "text": "Refuse"}]}),
    )
    .await?;
    let poll = kh.expect("sent").await?["event_id"]
        .as_str()
        .unwrap()
        .to_string();
    let start = s.owner.read(&s.room, &poll.as_str().try_into()?).await?;
    let block = &start["org.matrix.msc3381.poll.start"];
    assert_eq!(block["answers"][0]["id"], yes.as_str(), "{start}");
    assert_eq!(block["answers"][1]["org.matrix.msc1767.text"], "Refuse");
    assert_eq!(
        block["question"]["org.matrix.msc1767.text"],
        "Permission KX: shell ls"
    );
    assert_eq!(
        start["org.matrix.msc1767.text"],
        "Permission KX: answer yes KX or no KX."
    );

    // As Element Web and Element X vote, then as the stable form does.
    let relation = json!({"rel_type": "m.reference", "event_id": poll});
    s.owner
        .send_event(&s.room, "org.matrix.msc3381.poll.response",
            json!({"org.matrix.msc3381.poll.response": {"answers": [yes]}, "m.relates_to": relation}))
        .await?;
    let m = kh.expect("message").await?;
    assert_eq!(m["vote"], json!([yes]), "{m}");
    assert_eq!(m["device"], s.owner.device_id().as_str());
    kh.ack(&m["event_id"]).await?;
    s.owner
        .send_event(
            &s.room,
            "m.poll.response",
            json!({"m.selections": [no], "m.relates_to": relation}),
        )
        .await?;
    let m = kh.expect("message").await?;
    assert_eq!(m["vote"], json!([no]), "{m}");
    kh.ack(&m["event_id"]).await?;

    // A vote taken back, a choice that is not text, and a vote sent without
    // encryption are passed over; the next message comes through.
    s.owner
        .send_event(
            &s.room,
            "org.matrix.msc3381.poll.response",
            json!({"org.matrix.msc3381.poll.response": {"answers": []}, "m.relates_to": relation}),
        )
        .await?;
    s.owner
        .send_event(
            &s.room,
            "m.poll.response",
            json!({"m.selections": [7], "m.relates_to": relation}),
        )
        .await?;
    s.owner
        .send_unencrypted_event(&s.room, "org.matrix.msc3381.poll.response",
            json!({"org.matrix.msc3381.poll.response": {"answers": [yes]}, "m.relates_to": relation}))
        .await?;
    s.owner.send(&s.room, "after the votes").await?;
    kh.take("after the votes").await?;

    kh.write(
        json!({"type": "end_poll", "request": "endpoll-1", "room": s.room,
        "poll": poll, "body": "Permission KX: shell ls — allowed once."}),
    )
    .await?;
    let end = kh.expect("sent").await?["event_id"]
        .as_str()
        .unwrap()
        .to_string();
    let end = s.owner.read(&s.room, &end.as_str().try_into()?).await?;
    assert!(end.get("org.matrix.msc3381.poll.end").is_some(), "{end}");
    assert_eq!(end["m.relates_to"]["event_id"], poll.as_str());

    // A poll the library would not post is refused for good.
    for (answers, reason) in [
        (
            json!([{"id": yes, "text": "a"}, {"id": yes, "text": "b"}]),
            "a poll needs a question and choices with different ids",
        ),
        (
            json!(
                (0..21)
                    .map(|i| json!({"id": format!("c{i}"), "text": "c"}))
                    .collect::<Vec<_>>()
            ),
            "a poll has 1 to 20 choices",
        ),
    ] {
        kh.write(json!({"type": "send_poll", "request": format!("bad-{reason}").chars().take(60).collect::<String>(),
            "room": s.room, "body": "b", "question": "q", "answers": answers}))
            .await?;
        let failed = kh.expect("send_failed").await?;
        assert_eq!(failed["reason"], reason);
        assert_eq!(failed["retry"], false);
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

/// Sends as the agent and returns the key holder's answer, passing over
/// anything else it says meanwhile.
async fn send_as_agent(
    kh: &mut Running,
    room: &str,
    request: &str,
    body: &str,
) -> serde_json::Value {
    kh.write(json!({"type": "send", "request": request, "room": room, "body": body}))
        .await
        .unwrap();
    loop {
        let v = kh.next(WAIT).await.expect("an answer to the send");
        if v["request"] == request {
            return v;
        }
    }
}

/// A stranger joins the room and the homeserver does not answer GET /state:
/// the agent's words must not go to the stranger.
#[tokio::test(flavor = "multi_thread")]
async fn a_room_that_cannot_be_checked_gets_nothing() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let proxy = Proxy::start(&url).await?;
    let (s, mut kh) = setup(&url, &proxy.url, &[]).await?;
    s.owner.send(&s.room, "before").await?;
    kh.take("before").await?;
    let stranger = Owner::new(&url).await?;
    s.owner
        .client
        .get_room(&s.room)
        .unwrap()
        .invite_user_by_id(&stranger.user)
        .await?;
    stranger.client.join_room_by_id(&s.room).await?;
    s.owner.wait_joined(&s.room, &stranger.user).await?;
    tokio::time::sleep(Duration::from_secs(2)).await;
    // As now: the change is seen and the send refused.
    let v = send_as_agent(&mut kh, s.room.as_str(), "r-1", "for the owner only (1)").await;
    assert_eq!(v["type"], "send_failed", "{v}");
    let mut read = Vec::new();
    for (request, rule) in [
        // The connection fails, as by plain bad luck.
        (
            "r-2",
            json!({"path": "/rooms/[^/]+/state$", "action": "drop"}),
        ),
        // The homeserver answers with an error.
        (
            "r-3",
            json!({"path": "/rooms/[^/]+/state$", "action": "fail", "status": 403}),
        ),
    ] {
        proxy.rules(json!([rule])).await?;
        let body = format!("for the owner only ({request})");
        let v = send_as_agent(&mut kh, s.room.as_str(), request, &body).await;
        if v["type"] == "sent" {
            let id = v["event_id"].as_str().unwrap().try_into()?;
            read.push(stranger.read(&s.room, &id).await?["body"].clone());
        }
    }
    assert!(read.is_empty(), "the stranger decrypted {read:?}");
    Ok(())
}

/// The homeserver tells the library of a member (in /sync) and hides it from
/// GET /state, the only place the key holder looks.
#[tokio::test(flavor = "multi_thread")]
async fn a_member_hidden_from_the_check_gets_no_keys() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let proxy = Proxy::start(&url).await?;
    let (s, mut kh) = setup(&url, &proxy.url, &[]).await?;
    s.owner.send(&s.room, "before").await?;
    kh.take("before").await?;
    let stranger = Owner::new(&url).await?;
    // In the answer to GET /state the stranger's membership is given as the
    // agent's own, which the check leaves out.
    proxy
        .rules(json!([{"path": "/rooms/[^/]+/state$", "action": "rewrite",
            "find": format!("\"state_key\":\"{}\"", stranger.user),
            "replace": format!("\"state_key\":\"{}\"", s.agent)}]))
        .await?;
    s.owner
        .client
        .get_room(&s.room)
        .unwrap()
        .invite_user_by_id(&stranger.user)
        .await?;
    stranger.client.join_room_by_id(&s.room).await?;
    s.owner.wait_joined(&s.room, &stranger.user).await?;
    tokio::time::sleep(Duration::from_secs(2)).await;
    let v = send_as_agent(&mut kh, s.room.as_str(), "r-1", "for the owner only").await;
    if v["type"] == "sent" {
        let id = v["event_id"].as_str().unwrap().try_into()?;
        let read = stranger.read(&s.room, &id).await?;
        panic!("the hidden member decrypted: {}", read["body"]);
    }
    Ok(())
}

async fn reset_identity(owner: &Owner) -> anyhow::Result<()> {
    use matrix_sdk::ruma::api::client::uiaa;
    let handle = owner
        .client
        .encryption()
        .recovery()
        .reset_identity()
        .await?
        .ok_or_else(|| anyhow::anyhow!("no reset was needed"))?;
    let mut pw = uiaa::Password::new(
        uiaa::UserIdentifier::from(&owner.user),
        owner.password.clone(),
    );
    if let matrix_sdk::encryption::CrossSigningResetAuthType::Uiaa(info) = handle.auth_type() {
        pw.session = Some(info.session().to_owned());
    }
    handle.reset(uiaa::AuthData::Password(pw)).await?;
    Ok(())
}

/// The owner's identity is replaced; the owner compares emoji and says they
/// do not match. Nothing may then be encrypted to the refused identity.
#[tokio::test(flavor = "multi_thread")]
async fn a_failed_comparison_leaves_the_identity_refused() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[("KEYHOLDER_RETRY_SECS", "1")]).await?;
    s.owner.send(&s.room, "before").await?;
    kh.take("before").await?;
    // Stands for a homeserver that gives the owner a new identity of its own.
    reset_identity(&s.owner).await?;
    tokio::time::sleep(Duration::from_secs(3)).await;
    let v = send_as_agent(&mut kh, s.room.as_str(), "r-1", "secret (1)").await;
    assert_eq!(v["type"], "send_failed", "{v}");
    kh.kill().await?;
    s.owner.make_direct(&s.room).await?;
    let (mut child, mut stdin, mut lines) = s.kh.spawn(&["verify", s.owner.user.as_str()])?;
    let _ = s.owner.start_verification(&s.agent).await?;
    loop {
        let line = tokio::time::timeout(WAIT, lines.recv()).await?.unwrap();
        if line["type"] == "emoji" {
            break;
        }
    }
    stdin.write_all(b"no\n").await?;
    let status = tokio::time::timeout(WAIT, child.wait()).await??;
    assert!(!status.success());
    let mut kh = s.kh.start().await?;
    let v = send_as_agent(&mut kh, s.room.as_str(), "r-2", "secret (2)").await;
    if v["type"] == "sent" {
        let id = v["event_id"].as_str().unwrap().try_into()?;
        let read = s.owner.read(&s.room, &id).await?;
        panic!("the refused identity's device decrypted: {}", read["body"]);
    }
    Ok(())
}

/// A granted room that is not encrypted: nothing may be sent there.
#[tokio::test(flavor = "multi_thread")]
async fn nothing_is_sent_to_an_unencrypted_room() -> anyhow::Result<()> {
    use matrix_sdk::ruma::api::client::room::{create_room, get_room_event};
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[]).await?;
    let mut req = create_room::v3::Request::new();
    req.invite = vec![s.agent.clone()];
    let plain = s.owner.client.create_room(req).await?.room_id().to_owned();
    s.kh.grant(&plain)?;
    // Any event in a room makes the key holder look for invitations.
    s.owner.send(&s.room, "nudge").await?;
    kh.take("nudge").await?;
    s.owner.wait_joined(&plain, &s.agent).await?;
    tokio::time::sleep(Duration::from_secs(2)).await;
    let v = send_as_agent(&mut kh, plain.as_str(), "r-1", "the agent's secret words").await;
    if v["type"] == "sent" {
        let id: matrix_sdk::ruma::OwnedEventId = v["event_id"].as_str().unwrap().try_into()?;
        let raw = s
            .owner
            .client
            .send(get_room_event::v3::Request::new(plain.clone(), id))
            .await?
            .event;
        panic!("the homeserver holds in the clear: {}", raw.json().get());
    }
    Ok(())
}

/// An encrypted room, whose encryption the homeserver hides from the agent.
#[tokio::test(flavor = "multi_thread")]
async fn a_homeserver_hiding_encryption_gets_no_plain_text() -> anyhow::Result<()> {
    use matrix_sdk::ruma::api::client::room::get_room_event;
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let proxy = Proxy::start(&url).await?;
    let (s, mut kh) = setup(&url, &proxy.url, &[]).await?;
    proxy
        .rules(json!([
            // Asked for the setting alone, it says there is none.
            {"path": "/state/m\\.room\\.encryption", "action": "fail", "status": 404},
            // The first room is shown as it is.
            {"path": format!("/rooms/{}/state$", s.room), "action": "delay", "delay_ms": 0},
            {"path": "(/sync|/state|/messages)$", "action": "rewrite",
             "find": "\"m\\.room\\.encryption\"", "replace": "\"m.room.hidden\""},
        ]))
        .await?;
    let second = s.owner.create_room(&s.agent).await?;
    s.kh.grant(&second)?;
    s.owner.send(&s.room, "nudge").await?;
    kh.take("nudge").await?;
    s.owner.wait_joined(&second, &s.agent).await?;
    s.owner.send(&second, "an encrypted question").await?;
    kh.take("an encrypted question").await?;
    let v = send_as_agent(&mut kh, second.as_str(), "r-1", "the agent's secret answer").await;
    if v["type"] == "sent" {
        let id: matrix_sdk::ruma::OwnedEventId = v["event_id"].as_str().unwrap().try_into()?;
        let raw = s
            .owner
            .client
            .send(get_room_event::v3::Request::new(second.clone(), id))
            .await?
            .event;
        let kind: Option<String> = raw.get_field("type")?;
        assert_eq!(kind.as_deref(), Some("m.room.encrypted"));
    }
    Ok(())
}

/// An invitation to a room that is not encrypted must be shown as such, since
/// the command that makes an agent grants the room on this answer.
#[tokio::test(flavor = "multi_thread")]
async fn an_unencrypted_invitation_is_shown_as_such() -> anyhow::Result<()> {
    use matrix_sdk::ruma::api::client::room::create_room;
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, kh) = setup(&url, &url, &[]).await?;
    kh.kill().await?;
    let mut req = create_room::v3::Request::new();
    req.invite = vec![s.agent.clone()];
    let plain = s.owner.client.create_room(req).await?.room_id().to_owned();
    let encrypted = s.owner.create_room(&s.agent).await?;
    let out =
        s.kh.command_output(&["invites", s.owner.user.as_str()], &[])
            .await?;
    let mut said = Vec::new();
    for l in out.lines() {
        let v: serde_json::Value = serde_json::from_str(l)?;
        if v["room"] == plain.as_str() {
            said.push(("not encrypted", v["encrypted"].clone()));
        }
        if v["room"] == encrypted.as_str() {
            said.push(("encrypted", v["encrypted"].clone()));
        }
    }
    assert!(
        said.iter().any(|(k, v)| *k == "not encrypted" && v == "no"),
        "{said:?}"
    );
    Ok(())
}

/// The homeserver repeats an event the bridge has already acknowledged, under
/// the same event id: the owner's old "yes" or "!stop" must not come again.
#[tokio::test(flavor = "multi_thread")]
async fn a_message_dealt_with_is_not_delivered_again() -> anyhow::Result<()> {
    use matrix_sdk::ruma::api::client::room::get_room_event;
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let proxy = Proxy::start(&url).await?;
    let (s, mut kh) = setup(&url, &proxy.url, &[]).await?;
    let old = s.owner.send(&s.room, "yes KD").await?;
    let first = kh.take("yes KD").await?;
    s.owner.send(&s.room, "carry on").await?;
    kh.take("carry on").await?;
    let raw = s
        .owner
        .client
        .send(get_room_event::v3::Request::new(
            s.room.clone(),
            old.clone(),
        ))
        .await?
        .event;
    // The same event, with a new time, which is outside the encryption.
    let mut event: serde_json::Value = serde_json::from_str(raw.json().get())?;
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)?
        .as_millis() as u64;
    event["origin_server_ts"] = json!(now + 3_600_000);
    proxy
        .rules(
            json!([{"path": "/messages$", "query": "(^|&)dir=f(&|$)", "action": "rewrite",
            "find": r#""chunk":\[\{"#, "times": 1,
            "replace": format!(r#""chunk":[{},{{"#, event.to_string().replace('$', "$$"))}]),
        )
        .await?;
    s.owner.send(&s.room, "next").await?;
    let mut again = 0;
    while let Some(v) = kh.next(Duration::from_secs(8)).await {
        if v["type"] == "message" {
            if v["event_id"] == first["event_id"] {
                again += 1;
            }
            let id = v["event_id"].clone();
            kh.ack(&id).await?;
        }
    }
    assert_eq!(again, 0, "delivered again after its acknowledgement");
    Ok(())
}

/// What the owner must be told of a refused message survives the bridge
/// stopping before it could tell them.
#[tokio::test(flavor = "multi_thread")]
async fn a_refusal_survives_a_bridge_that_stops() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[("KEYHOLDER_AUDIT_SECS", "5")]).await?;
    s.owner.send(&s.room, "one").await?;
    kh.take("one").await?;
    s.owner.send_unencrypted(&s.room, "two").await?;
    // The key holder has written "refused"; the bridge is killed before it
    // reads it, and starts again.
    tokio::time::sleep(Duration::from_secs(3)).await;
    kh.reconnect().await?;
    let mut told = false;
    while let Some(v) = kh.next(Duration::from_secs(20)).await {
        told |= v["type"] == "refused";
    }
    assert!(told, "nothing says that the message was refused");
    Ok(())
}

/// A message the owner has been told was refused, or given up, must never be
/// passed on afterwards, whatever the homeserver sends again.
#[tokio::test(flavor = "multi_thread")]
async fn a_refused_message_is_not_obeyed_later() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let proxy = Proxy::start(&url).await?;
    let files = tempfile::tempdir()?;
    let env = [
        ("KEYHOLDER_FILES_DIR", files.path().to_str().unwrap()),
        ("KEYHOLDER_RETRY_SECS", "1"),
        ("KEYHOLDER_HOLD_ALERT_SECS", "1"),
        ("KEYHOLDER_GIVE_UP_SECS", "4"),
    ];
    let (s, mut kh) = setup(&url, &proxy.url, &env).await?;
    // The homeserver says at first that it does not have the file.
    proxy
        .rules(json!([{"path": "/media/", "action": "fail", "status": 404}]))
        .await?;
    let file = s.owner.upload_encrypted(b"instructions").await?;
    let event = s
        .owner
        .send_content(
            &s.room,
            json!({"msgtype": "m.file", "body": "instructions.txt", "file": file}),
        )
        .await?;
    kh.expect("refused").await?;
    proxy.clear().await?;
    let copy = s.owner.replay(&s.room, &event).await?;
    let mut obeyed = Vec::new();
    while let Some(v) = kh.next(Duration::from_secs(8)).await {
        if v["type"] == "message" {
            assert_eq!(v["event_id"], copy.as_str());
            obeyed.push("the refused file message");
            let id = v["event_id"].clone();
            kh.ack(&id).await?;
        }
    }
    // A message from a device not cross-signed yet is held, then given up;
    // the owner is told to send it again. Then the homeserver repeats it.
    let new = Owner::login(&url, &s.owner.user, &s.owner.password, false).await?;
    let old = {
        // The new device learns of the agent's device on its first send.
        tokio::time::sleep(Duration::from_secs(2)).await;
        new.send(&s.room, "deploy the release").await?
    };
    loop {
        let v = kh.next(WAIT).await.expect("held, then lost");
        if v["type"] == "lost" {
            break;
        }
    }
    s.owner.cross_sign(&new.device_id()).await?;
    tokio::time::sleep(Duration::from_secs(3)).await;
    s.owner.replay(&s.room, &old).await?;
    while let Some(v) = kh.next(Duration::from_secs(8)).await {
        if v["type"] == "message" {
            obeyed.push("the message given up as lost");
            let id = v["event_id"].clone();
            kh.ack(&id).await?;
        }
    }
    assert!(obeyed.is_empty(), "passed on after all: {obeyed:?}");
    Ok(())
}

/// A message held from a room is not passed on once the room is revoked.
#[tokio::test(flavor = "multi_thread")]
async fn a_revoked_room_delivers_nothing() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let env = [
        ("KEYHOLDER_RETRY_SECS", "1"),
        ("KEYHOLDER_HOLD_ALERT_SECS", "1"),
    ];
    let (s, mut kh) = setup(&url, &url, &env).await?;
    s.owner.send(&s.room, "before").await?;
    kh.take("before").await?;
    let new = Owner::login(&url, &s.owner.user, &s.owner.password, false).await?;
    tokio::time::sleep(Duration::from_secs(2)).await;
    new.send(&s.room, "from a room since revoked").await?;
    kh.expect("held").await?;
    // A revoke rewrites the list of granted rooms.
    let p = s.kh.dir.path().join("rooms");
    std::fs::write(&p, "")?;
    tokio::time::sleep(Duration::from_secs(2)).await;
    s.owner.cross_sign(&new.device_id()).await?;
    let mut got = false;
    while let Some(v) = kh.next(Duration::from_secs(10)).await {
        got |= v["type"] == "message";
        if v["type"] == "message" {
            let id = v["event_id"].clone();
            kh.ack(&id).await?;
        }
    }
    assert!(!got, "a message from a revoked room was passed on");
    Ok(())
}

/// The owner deletes a message that is held. Neither the messages after it
/// nor those that wait at the next start are held up by it.
#[tokio::test(flavor = "multi_thread")]
async fn a_deleted_message_holds_up_no_other() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let env = [
        ("KEYHOLDER_RETRY_SECS", "1"),
        ("KEYHOLDER_HOLD_ALERT_SECS", "1"),
    ];
    let (s, mut kh) = setup(&url, &url, &env).await?;
    s.owner.send(&s.room, "before").await?;
    kh.take("before").await?;
    let new = Owner::login(&url, &s.owner.user, &s.owner.password, false).await?;
    tokio::time::sleep(Duration::from_secs(2)).await;
    let held = new.send(&s.room, "from a device not verified").await?;
    kh.expect("held").await?;
    s.owner
        .client
        .get_room(&s.room)
        .unwrap()
        .redact(&held, None, None)
        .await?;
    tokio::time::sleep(Duration::from_secs(4)).await;
    s.owner.send(&s.room, "after the deletion").await?;
    kh.take("after the deletion").await?;
    assert_eq!(kh.stop().await?, Some(0));
    s.owner.send(&s.room, "while it was stopped").await?;
    let mut kh = s.kh.start().await?;
    kh.take("while it was stopped").await?;
    Ok(())
}

/// An agent moves to another machine, and takes with it the
/// state of its room as the owner accepted it. One stranger had joined
/// before the move, and the agent had stopped acting in the room; another
/// joined while it was on its way. The owner accepted neither, so the new
/// copy does not act in the room either: what it said there they would read.
/// Once the owner has accepted the change, it does.
#[tokio::test(flavor = "multi_thread")]
async fn a_move_accepts_no_stranger() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    for joined_before in [true, false] {
        let (s, mut kh) = setup(&url, &url, &[]).await?;
        s.owner.send(&s.room, "before the stranger").await?;
        kh.take("before the stranger").await?;
        let stranger = Owner::new(&url).await?;
        let room = s.owner.client.get_room(&s.room).unwrap();
        if joined_before {
            room.invite_user_by_id(&stranger.user).await?;
            stranger.client.join_room_by_id(&s.room).await?;
            s.owner.wait_joined(&s.room, &stranger.user).await?;
            tokio::time::sleep(Duration::from_secs(2)).await;
            let v = send_as_agent(&mut kh, s.room.as_str(), "r-1", "for the owner (1)").await;
            assert_eq!(v["type"], "send_failed", "the old copy went on: {v}");
        }
        assert_eq!(kh.stop().await?, Some(0));
        let rooms = s.kh.command_output(&["rooms"], &[]).await?;
        assert!(rooms.contains(s.owner.user.as_str()), "{rooms}");
        assert!(!rooms.contains(stranger.user.as_str()), "{rooms}");
        if !joined_before {
            room.invite_user_by_id(&stranger.user).await?;
            stranger.client.join_room_by_id(&s.room).await?;
            s.owner.wait_joined(&s.room, &stranger.user).await?;
        }

        // What an import does: another store, the same grants, the
        // recovery, and the rooms as they were accepted.
        let new = KeyHolder::new(&url)?;
        new.grant(&s.room)?;
        let out = new
            .command_output(
                &[
                    "recover",
                    s.agent.as_str(),
                    "test agent (moved)",
                    s.owner.user.as_str(),
                ],
                &[
                    s.kh.password.as_deref().unwrap(),
                    s.kh.recovery_key.as_deref().unwrap(),
                ],
            )
            .await?;
        let device: serde_json::Value = serde_json::from_str(out.trim())?;
        let out = new.command_output(&["adopt"], &[rooms.trim()]).await?;
        assert!(out.contains(s.room.as_str()), "{out}");
        // A second time it changes nothing.
        let out = new.command_output(&["adopt"], &[rooms.trim()]).await?;
        assert!(out.contains("\"adopted\":[]"), "{out}");
        let mut kh = new.start().await?;
        s.owner
            .wait_for_device(&s.agent, device["device_id"].as_str().unwrap())
            .await?;
        tokio::time::sleep(Duration::from_secs(2)).await;
        let v = send_as_agent(&mut kh, s.room.as_str(), "r-2", "for the owner (2)").await;
        assert_eq!(
            v["type"], "send_failed",
            "after the move the agent speaks to a stranger (joined before it: {joined_before}): {v}"
        );
        let stopped = std::fs::read_to_string(new.dir.path().join("state/suspended.json"))?;
        assert!(stopped.contains(stranger.user.as_str()), "{stopped}");
        let stopped: serde_json::Value = serde_json::from_str(&stopped)?;
        let digest = stopped[s.room.as_str()]["digest"].as_str().unwrap();
        std::fs::write(
            new.dir.path().join("state/accepted"),
            format!("{} {digest}\n", s.room),
        )?;
        let v = send_as_agent(&mut kh, s.room.as_str(), "r-3", "for both (3)").await;
        assert_eq!(v["type"], "sent", "the owner accepted the change: {v}");
        assert_eq!(kh.stop().await?, Some(0));
    }
    Ok(())
}
