//! The key holder as a service: the lock, the checks at start,
//! the socket, invitations, formatted sends and edits, devices and recovery.

// matrix-sdk's futures are deep; its documentation asks for this.
#![recursion_limit = "256"]

mod common;

use common::*;
use serde_json::json;
use std::time::Duration;

const QUICK: Duration = Duration::from_secs(3);

#[tokio::test(flavor = "multi_thread")]
async fn a_passphrase_others_can_read_is_refused() -> anyhow::Result<()> {
    let kh = KeyHolder::new("http://127.0.0.1:9")?;
    std::fs::set_permissions(
        kh.dir.path().join("passphrase"),
        std::os::unix::fs::PermissionsExt::from_mode(0o644),
    )?;
    assert_eq!(kh.run_expecting_exit().await?, 78);
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn a_second_copy_is_refused_and_a_second_bridge_told_busy() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[]).await?;
    assert_eq!(s.kh.run_expecting_exit().await?, 75);
    let second = Bridge::connect(&s.kh.socket()).await;
    let err = second
        .err()
        .expect("a second bridge was accepted")
        .to_string();
    assert!(err.contains("busy"), "{err}");
    // The first bridge still works.
    kh.write(json!({"type": "get_status", "request": "q1"}))
        .await?;
    let st = kh.expect("status").await?;
    assert_eq!(st["rooms"], json!([s.room.as_str()]));
    assert_eq!(st["held"], 0);
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn invitations_from_anyone_but_the_owner_are_not_joined() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[("KEYHOLDER_RETRY_SECS", "1")]).await?;
    let stranger = Owner::new(&url).await?;
    let room = stranger.create_room(&s.agent).await?;
    s.kh.grant(&room)?;
    tokio::time::sleep(Duration::from_secs(5)).await;
    kh.write(json!({"type": "get_status", "request": "q"}))
        .await?;
    let st = kh.expect("status").await?;
    assert_eq!(
        st["rooms"],
        json!([s.room.as_str()]),
        "joined a stranger's room"
    );
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn formatted_messages_and_edits() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[]).await?;
    kh.write(json!({"type": "send", "request": "f1", "room": s.room,
        "body": "Permission needed: rm -rf build", "html": "Permission needed: <code>rm -rf build</code>"}))
        .await?;
    let first = kh.expect("sent").await?;
    let first_id = first["event_id"].as_str().unwrap().to_string();
    let content = s
        .owner
        .read(&s.room, &first_id.as_str().try_into()?)
        .await?;
    assert_eq!(content["format"], "org.matrix.custom.html");
    assert_eq!(
        content["formatted_body"],
        "Permission needed: <code>rm -rf build</code>"
    );

    kh.write(json!({"type": "send", "request": "f2", "room": s.room,
        "body": "Answered at the terminal: allowed once.", "replaces": first_id}))
        .await?;
    let edit = kh.expect("sent").await?;
    let content = s
        .owner
        .read(&s.room, &edit["event_id"].as_str().unwrap().try_into()?)
        .await?;
    assert_eq!(content["m.relates_to"]["rel_type"], "m.replace");
    assert_eq!(content["m.relates_to"]["event_id"], first_id.as_str());
    assert_eq!(
        content["m.new_content"]["body"],
        "Answered at the terminal: allowed once."
    );
    Ok(())
}

#[tokio::test(flavor = "multi_thread")]
async fn devices_are_listed_with_their_names() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, kh) = setup(&url, &url, &[]).await?;
    kh.kill().await?;
    let out = s.kh.command_output(&["devices"], &[]).await?;
    let devices: Vec<serde_json::Value> = out
        .lines()
        .map(serde_json::from_str)
        .collect::<Result<_, _>>()?;
    // Registering a test account leaves the registration's own login,
    // which has no name; the key holder's device is the named one.
    let this: Vec<_> = devices.iter().filter(|d| d["this"] == true).collect();
    assert_eq!(this.len(), 1, "{out}");
    assert_eq!(this[0]["name"], "test agent", "{out}");
    Ok(())
}

/// An account that has an identity already, as when the agent is made
/// again after being removed, is not logged in afresh: login signs its new
/// device out again, keeps nothing, and says so; recover then restores the
/// identity with the recovery key into the same, empty, state folder.
#[tokio::test(flavor = "multi_thread")]
async fn a_second_login_finds_the_identity_and_keeps_nothing() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, kh) = setup(&url, &url, &[]).await?;
    assert_eq!(kh.stop().await?, Some(0));
    std::fs::remove_dir_all(s.kh.dir.path().join("state"))?;
    let user = s.agent.to_string();
    let password = s.kh.password.as_deref().unwrap();
    let (code, out) =
        s.kh.command_status(&["login", &user, "test agent (again)"], &[password])
            .await?;
    assert_ne!(code, Some(0), "{out}");
    assert!(out.contains("\"has_identity\":true"), "{out}");
    assert!(
        !s.kh.dir.path().join("state").join("sdk").exists(),
        "the new device's store was kept"
    );
    let out =
        s.kh.command_output(
            &[
                "recover",
                &user,
                "test agent (again)",
                s.owner.user.as_str(),
            ],
            &[password, s.kh.recovery_key.as_deref().unwrap()],
        )
        .await?;
    assert!(out.contains("\"recovered\":true"), "{out}");
    Ok(())
}

/// The store is lost after a clean stop, which uploaded the room keys to
/// key backup. recover logs in again and restores the keys with the
/// recovery key. The earlier message decrypts again from backup, but a key
/// from backup cannot show who sent the message, so it is reported as
/// refused rather than obeyed; new messages arrive as before.
#[tokio::test(flavor = "multi_thread")]
async fn a_lost_store_is_recovered_from_key_backup() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[]).await?;
    s.owner.send(&s.room, "before the loss").await?;
    kh.take("before the loss").await?;
    assert_eq!(kh.stop().await?, Some(0));

    std::fs::remove_dir_all(s.kh.dir.path().join("state"))?;
    let user = s.agent.to_string();
    let out =
        s.kh.command_output(
            &[
                "recover",
                &user,
                "test agent (recovered)",
                s.owner.user.as_str(),
            ],
            &[
                s.kh.password.as_deref().unwrap(),
                s.kh.recovery_key.as_deref().unwrap(),
            ],
        )
        .await?;
    assert!(out.contains("\"recovered\":true"), "{out}");
    let device: serde_json::Value = serde_json::from_str(out.trim())?;
    // The owner trusts the new device through the agent's cross-signing.
    let mut kh = s.kh.start().await?;
    let refused = kh.expect("refused").await?;
    assert!(
        refused["reason"]
            .as_str()
            .unwrap()
            .contains("before the agent was recovered"),
        "{refused}"
    );
    // Once the owner's client knows the new device, it sends the room key
    // itself, so the next message is delivered.
    s.owner
        .wait_for_device(&s.agent, device["device_id"].as_str().unwrap())
        .await?;
    s.owner.send(&s.room, "after the recovery").await?;
    kh.take("after the recovery").await?;
    kh.quiet(QUICK).await
}

/// Log-in is cut short after the device is made and before the recovery key
/// is shown: it must not count as done.
#[tokio::test(flavor = "multi_thread")]
async fn a_login_cut_short_does_not_count_as_done() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let proxy = Proxy::start(&url).await?;
    proxy
        .rules(serde_json::json!([{"method": "PUT", "path": "/account_data/m.secret_storage", "action": "drop"}]))
        .await?;
    let mut kh = KeyHolder::new(&proxy.url)?;
    let first = kh.login().await;
    assert!(first.is_err());
    proxy.clear().await?;
    let who = kh.command_output(&["whoami"], &[]).await?;
    let who: serde_json::Value = serde_json::from_str(who.trim())?;
    assert_eq!(who["logged_in"], false, "no recovery key was ever shown");
    // The same command again goes on from there, with the same device, and
    // shows the key.
    let (user, password) = (kh.user.clone().unwrap(), kh.password.clone().unwrap());
    let args = ["login", user.as_str(), "test agent"];
    let (code, out) = kh.command_status(&args, &[&password]).await?;
    assert_eq!(code, Some(0), "{out}");
    let done: serde_json::Value = serde_json::from_str(out.trim())?;
    assert!(done["recovery_key"].as_str().is_some_and(|k| k.len() > 40));
    let who = kh.command_output(&["whoami"], &[]).await?;
    let who: serde_json::Value = serde_json::from_str(who.trim())?;
    assert_eq!(who["logged_in"], true);
    assert_eq!(who["device_id"], done["device_id"]);
    let devices = kh.command_output(&["devices"], &[]).await?;
    assert_eq!(devices.matches("test agent").count(), 1, "{devices}");
    // The key is the one that recovers the agent.
    std::fs::remove_dir_all(kh.dir.path().join("state"))?;
    let key = done["recovery_key"].as_str().unwrap();
    let args = ["recover", user.as_str(), "again", "@owner:localhost"];
    let (code, out) = kh.command_status(&args, &[&password, key]).await?;
    assert_eq!(code, Some(0), "{out}");
    Ok(())
}

/// A mistyped recovery key must not make the right one useless.
#[tokio::test(flavor = "multi_thread")]
async fn a_wrong_recovery_key_can_be_corrected() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, kh) = setup(&url, &url, &[]).await?;
    assert_eq!(kh.stop().await?, Some(0));
    std::fs::remove_dir_all(s.kh.dir.path().join("state"))?;
    let user = s.agent.to_string();
    let args = ["recover", user.as_str(), "again", s.owner.user.as_str()];
    let password = s.kh.password.as_deref().unwrap();
    let right = s.kh.recovery_key.as_deref().unwrap();
    let (code, _) =
        s.kh.command_status(&args, &[password, "EsTx wrong key"])
            .await?;
    assert_ne!(code, Some(0));
    let who = s.kh.command_output(&["whoami"], &[]).await?;
    assert!(who.contains("\"logged_in\":false"), "{who}");
    let (code, out) = s.kh.command_status(&args, &[password, right]).await?;
    assert_eq!(
        code,
        Some(0),
        "the right recovery key is refused after a wrong one: {out}"
    );
    Ok(())
}

/// After the store is lost and recovered, a message the agent has already
/// obeyed must not be delivered again, even if the owner writes before the
/// recovered key holder first runs.
#[tokio::test(flavor = "multi_thread")]
async fn recovery_does_not_deliver_an_old_message_again() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[]).await?;
    s.owner.send(&s.room, "delete the old branch").await?;
    kh.take("delete the old branch").await?;
    assert_eq!(kh.stop().await?, Some(0));
    std::fs::remove_dir_all(s.kh.dir.path().join("state"))?;
    let user = s.agent.to_string();
    let out =
        s.kh.command_output(
            &[
                "recover",
                &user,
                "test agent (recovered)",
                s.owner.user.as_str(),
            ],
            &[
                s.kh.password.as_deref().unwrap(),
                s.kh.recovery_key.as_deref().unwrap(),
            ],
        )
        .await?;
    let device: serde_json::Value = serde_json::from_str(out.trim())?;
    s.owner
        .wait_for_device(&s.agent, device["device_id"].as_str().unwrap())
        .await?;
    // The one difference from a_lost_store_is_recovered_from_key_backup: the
    // owner writes before the recovered key holder starts, not after.
    s.owner.send(&s.room, "are you back?").await?;
    let mut kh = s.kh.start().await?;
    let mut again = false;
    while let Some(v) = kh.next(Duration::from_secs(15)).await {
        if v["type"] == "message" {
            again |= v["content"]["body"] == "delete the old branch";
            let id = v["event_id"].clone();
            kh.ack(&id).await?;
        }
    }
    assert!(
        !again,
        "a message obeyed before the loss was delivered again"
    );
    Ok(())
}

/// A recovered key holder refuses twenty-five old messages with one notice,
/// and gives it again at each connection until the bridge has posted it.
#[tokio::test(flavor = "multi_thread")]
async fn recovery_gives_one_notice_for_many_old_messages() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let (s, mut kh) = setup(&url, &url, &[]).await?;
    for i in 0..25 {
        s.owner.send(&s.room, &format!("old {i}")).await?;
        kh.take(&format!("old {i}")).await?;
    }
    assert_eq!(kh.stop().await?, Some(0));
    std::fs::remove_dir_all(s.kh.dir.path().join("state"))?;
    let user = s.agent.to_string();
    let out =
        s.kh.command_output(
            &[
                "recover",
                &user,
                "test agent (recovered)",
                s.owner.user.as_str(),
            ],
            &[
                s.kh.password.as_deref().unwrap(),
                s.kh.recovery_key.as_deref().unwrap(),
            ],
        )
        .await?;
    let device: serde_json::Value = serde_json::from_str(out.trim())?;
    s.owner
        .wait_for_device(&s.agent, device["device_id"].as_str().unwrap())
        .await?;
    let mut kh = s.kh.start().await?;
    let first = kh.expect("refused").await?;
    let reason = first["reason"].as_str().unwrap();
    assert!(reason.contains("as were the 24 before it"), "{reason}");
    assert!(
        kh.next(Duration::from_secs(5)).await.is_none(),
        "more notices"
    );
    kh.reconnect().await?;
    let again = kh.expect("refused").await?;
    assert_eq!(again["event_id"], first["event_id"]);
    let request = format!("refused-{}", first["event_id"].as_str().unwrap());
    kh.write(serde_json::json!({"type": "send", "request": request, "room": s.room, "body": "Old messages were refused."}))
        .await?;
    kh.expect("sent").await?;
    kh.reconnect().await?;
    assert!(
        kh.next(Duration::from_secs(5)).await.is_none(),
        "told again"
    );
    Ok(())
}
