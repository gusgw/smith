//! Setting up an agent with its owner: the invitation, and the
//! emoji comparison, with the scripted owner in place of Element.

// matrix-sdk's futures are deep; its documentation asks for this.
#![recursion_limit = "256"]

mod common;

use common::*;
use std::time::Duration;
use tokio::io::AsyncWriteExt;

#[tokio::test(flavor = "multi_thread")]
async fn invitation_then_emoji_then_delivery() -> anyhow::Result<()> {
    let Some(url) = homeserver() else {
        return Ok(());
    };
    let owner = Owner::new(&url).await?;
    let mut kh = KeyHolder::new(&url)?;
    kh.login().await?;
    let agent = kh.user.clone().unwrap();
    let room = owner.create_dm(&agent).await?;

    // The command line shows the invitation before the room is granted.
    let out = kh
        .command_output(&["invites", owner.user.as_str()], &[])
        .await?;
    let invite: serde_json::Value = serde_json::from_str(out.lines().next().unwrap_or("{}"))?;
    assert_eq!(invite["room"], room.as_str(), "{out}");
    assert_eq!(invite["from_owner"], true);
    assert!(
        invite["encrypted"] == "yes" || invite["encrypted"] == "unknown",
        "{invite}"
    );

    eprintln!("step: grant and verify");
    kh.grant(&room)?;
    let (mut child, mut stdin, mut lines) = kh.spawn(&["verify", owner.user.as_str()])?;
    let waiting = tokio::time::timeout(WAIT, lines.recv()).await?.unwrap();
    assert_eq!(waiting["type"], "waiting");
    eprintln!("step: waiting for the agent to join");
    owner.wait_joined(&room, &agent).await?;
    eprintln!("step: the owner starts the comparison");
    let (owner_emoji, sas) = owner.start_verification(&agent).await?;
    eprintln!("step: waiting for the agent's emoji");
    // The agent reports its power in the room after joining: a direct
    // chat gives it the creator's, as Element's does.
    let mut power = None;
    let shown = loop {
        let line = tokio::time::timeout(WAIT, lines.recv()).await?.unwrap();
        if line["type"] == "power" {
            power = Some(line);
            continue;
        }
        break line;
    };
    let power = power.expect("no power level reported");
    assert_eq!(power["room"], room.as_str(), "{power}");
    assert!(
        power["level"] == 100 || power["level"] == "creator",
        "{power}"
    );
    assert_eq!(shown["type"], "emoji");
    let agent_emoji: Vec<String> = shown["emoji"]
        .as_array()
        .unwrap()
        .iter()
        .map(|e| e["symbol"].as_str().unwrap().to_string())
        .collect();
    assert_eq!(
        agent_emoji, owner_emoji,
        "the two sides show different emoji"
    );
    sas.confirm().await?;
    stdin.write_all(b"yes\n").await?;
    let done = tokio::time::timeout(WAIT, lines.recv()).await?.unwrap();
    assert_eq!(done["type"], "verified", "{done}");
    assert!(tokio::time::timeout(WAIT, child.wait()).await??.success());

    // The agent now runs, and the owner's messages arrive verified.
    let mut run = kh.start().await?;
    owner.send(&room, "hello after verifying").await?;
    let m = run.take("hello after verifying").await?;
    assert_eq!(m["trust"], "verified");
    run.quiet(Duration::from_secs(3)).await
}
