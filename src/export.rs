use crate::store::{BlobInfo, Compaction, Message, Part, Session, Store};
use anyhow::{Context, Result, bail};
use base64::{Engine as _, prelude::BASE64_STANDARD as B64};
use serde::{Deserialize, Serialize};
use std::io::{Read, Write};

#[derive(Serialize, Deserialize)]
struct Bundle {
    lostra: u32,
    session: Session,
    messages: Vec<Message>,
    compactions: Vec<Compaction>,
    blobs: Vec<(BlobInfo, String)>,
}

pub fn markdown(s: &Session, path: &[Message]) -> String {
    let mut out = format!("# {}\n", s.title);
    for m in path {
        out.push_str(&format!("\n## {}\n", ["You", "Lostra", "Tool"][m.role as usize]));
        for part in &m.parts {
            match part {
                Part::Text { text } => out.push_str(&format!("\n{text}\n")),
                Part::Reasoning { .. } => {}
                Part::Image { name, .. } => out.push_str(&format!("\n*[image: {name}]*\n")),
                Part::Document { name, text } => out.push_str(&format!("\n**{name}**\n\n{}\n", fence(text))),
                Part::ToolCall { name, args, .. } => out.push_str(&format!("\n`{name}`\n\n{}\n", fence(args))),
                Part::ToolResult { text, .. } => out.push_str(&format!("\n{}\n", fence(text))),
            }
        }
    }
    out
}

fn fence(text: &str) -> String {
    let mut ticks = "```".to_string();
    while text.contains(&ticks) {
        ticks.push('`');
    }
    format!("{ticks}\n{text}\n{ticks}")
}

/// The whole session, or only the active branch, as JSON with its attachments.
pub fn json(store: &Store, session: &str, branch: bool) -> Result<Vec<u8>> {
    let s = store.session(session)?;
    let messages = if branch { store.path(session, s.leaf.as_deref())? } else { store.tree(session)? };
    let kept = |id: &str| messages.iter().any(|m| m.id == id);
    let compactions = store.compactions(session)?.into_iter().filter(|c| kept(&c.upto)).collect();
    let mut blobs: Vec<(BlobInfo, String)> = Vec::new();
    for part in messages.iter().flat_map(|m| &m.parts) {
        let (Part::Image { blob: id, .. } | Part::ToolResult { handle: Some(id), .. }) = part else { continue };
        if !blobs.iter().any(|b| b.0.id == *id) {
            blobs.push((store.blob_info(id)?, B64.encode(store.blob(id)?)));
        }
    }
    Ok(serde_json::to_vec_pretty(&Bundle { lostra: 1, session: s, messages, compactions, blobs })?)
}

pub fn seal(data: &[u8], passphrase: &str) -> Result<Vec<u8>> {
    if passphrase.is_empty() {
        bail!("an encrypted export needs a passphrase");
    }
    let mut out = Vec::new();
    let mut w = age::Encryptor::with_user_passphrase(passphrase.to_owned().into()).wrap_output(&mut out)?;
    w.write_all(data)?;
    w.finish()?;
    Ok(out)
}

pub fn import(store: &Store, data: &[u8], passphrase: &str) -> Result<Session> {
    let plain = if data.starts_with(b"age-encryption.org") {
        let mut out = Vec::new();
        let identity = age::scrypt::Identity::new(passphrase.to_owned().into());
        let reader = age::Decryptor::new(data)?.decrypt(std::iter::once(&identity as &dyn age::Identity)).context("wrong passphrase")?;
        reader.take(4 << 30).read_to_end(&mut out)?;
        out
    } else {
        data.to_vec()
    };
    let b: Bundle = serde_json::from_slice(&plain).context("not a Lostra bundle")?;
    if b.lostra != 1 {
        bail!("the bundle was written by a newer Lostra");
    }
    let blobs = b.blobs.into_iter().map(|(info, data)| Ok((info, B64.decode(data)?))).collect::<Result<_>>()?;
    store.import(b.session, b.messages, b.compactions, blobs)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::store::Role;
    use crate::vault::Key;

    #[test]
    fn bundle_round_trips_to_another_vault() {
        let (a, b) = (tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap());
        let (from, to) = (Store::open(a.path(), &Key::random()).unwrap(), Store::open(b.path(), &Key::random()).unwrap());
        let s = from.create_session("p", "high", true).unwrap();
        let blob = from.put_blob(&s.id, "image", "x.png", b"IMG").unwrap();
        let q = Message::new(&s.id, None, Role::User, vec![Part::Image { blob, name: "x.png".into(), w: 1, h: 1 }]);
        let r = Message::new(&s.id, Some(q.id.clone()), Role::Assistant, vec![Part::Text { text: "a ``` fence".into() }]);
        from.add_message(&q).unwrap();
        from.add_message(&r).unwrap();
        let sealed = seal(&json(&from, &s.id, false).unwrap(), "pw").unwrap();
        assert!(import(&to, &sealed, "nope").is_err());
        let got = import(&to, &sealed, "pw").unwrap();
        let path = to.path(&got.id, got.leaf.as_deref()).unwrap();
        assert_eq!((path.len(), path[1].text()), (2, r.text()));
        let Part::Image { blob, .. } = &path[0].parts[0] else { panic!() };
        assert_eq!(to.blob(blob).unwrap(), b"IMG");
        import(&to, &sealed, "pw").unwrap(); // a second import is a copy, not a clash
        assert!(fence("a ``` b").starts_with("````\n"));
    }
}
