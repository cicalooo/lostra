//! Sessions as message trees in one SQLCipher database, media as separately encrypted files.
use crate::config::private_dir;
use crate::vault::{Key, decrypt_blob, encrypt_blob, keyed_id};
use anyhow::{Context, Result, bail};
use rusqlite::{Connection, OptionalExtension, Row, params};
use serde::{Deserialize, Serialize};
use std::collections::{HashMap, HashSet};
use std::path::{Path, PathBuf};
use zeroize::Zeroizing;

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Role {
    User,
    Assistant,
    Tool,
}

impl Role {
    pub fn name(self) -> &'static str {
        match self {
            Role::User => "user",
            Role::Assistant => "assistant",
            Role::Tool => "tool",
        }
    }
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum Part {
    Text {
        text: String,
    },
    Reasoning {
        text: String,
        secs: f32,
    },
    Image {
        blob: String,
        name: String,
        w: u32,
        h: u32,
    },
    Document {
        name: String,
        text: String,
    },
    ToolCall {
        id: String,
        name: String,
        args: String,
    },
    ToolResult {
        id: String,
        name: String,
        text: String,
        ok: bool,
        handle: Option<String>,
    },
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct Stats {
    pub prompt_tokens: u64,
    pub output_tokens: u64,
    pub tps: f64,
    pub secs: f32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub draft_n: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub draft_accepted: Option<u64>,
}

impl Stats {
    pub fn draft_pct(&self) -> Option<f64> {
        let total = self.draft_n.filter(|n| *n > 0)?;
        let accepted = self.draft_accepted.unwrap_or(0);
        Some((accepted as f64 / total as f64 * 100.0).clamp(0.0, 100.0))
    }
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct Message {
    pub id: String,
    pub session: String,
    pub parent: Option<String>,
    pub role: Role,
    pub parts: Vec<Part>,
    pub tokens: usize,
    pub model: String,
    pub stats: Option<Stats>,
    pub created: i64,
    pub pinned: bool,
}

impl Message {
    pub fn new(session: &str, parent: Option<String>, role: Role, parts: Vec<Part>) -> Self {
        Self {
            id: new_id(),
            session: session.into(),
            parent,
            role,
            parts,
            tokens: 0,
            model: String::new(),
            stats: None,
            created: now(),
            pinned: false,
        }
    }
    /// The visible text: no reasoning, no tool arguments.
    pub fn text(&self) -> String {
        let mut out = String::new();
        for part in &self.parts {
            if let Part::Text { text }
            | Part::Document { text, .. }
            | Part::ToolResult { text, .. } = part
            {
                if !out.is_empty() {
                    out.push('\n');
                }
                out.push_str(text);
            }
        }
        out
    }
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct Session {
    pub id: String,
    pub title: String,
    pub profile: String,
    pub created: i64,
    pub updated: i64,
    pub tags: Vec<String>,
    pub pinned: bool,
    pub archived: bool,
    pub leaf: Option<String>,
    pub draft: String,
    /// "high", "low" or "off"
    pub think: String,
    pub auto_compact: bool,
    pub ctx_tokens: usize,
    pub notes: String,
    #[serde(default)]
    pub system_prompt: String,
    /// A name from personalities/, or empty.
    #[serde(default)]
    pub personality: String,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct BlobInfo {
    pub id: String,
    pub kind: String,
    pub name: String,
    pub size: usize,
    pub caption: String,
}

/// `cut`: older tool output and images are stubbed up to `upto`. `summary`: a summary replaces them.
/// `draft`: a summary written ahead of time and not in use yet.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct Compaction {
    pub id: String,
    pub session: String,
    pub kind: String,
    pub upto: String,
    pub summary: String,
    pub turns: usize,
    pub saved: usize,
    pub created: i64,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct Hit {
    pub session: String,
    pub title: String,
    pub message: String,
    pub snippet: String,
}

pub fn now() -> i64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_or(0, |d| d.as_secs() as i64)
}
pub fn new_id() -> String {
    uuid::Uuid::now_v7().simple().to_string()
}

const SCHEMA: &str = "
CREATE TABLE IF NOT EXISTS sessions(id TEXT PRIMARY KEY, title TEXT NOT NULL, profile TEXT NOT NULL, created INTEGER NOT NULL,
  updated INTEGER NOT NULL, tags TEXT NOT NULL DEFAULT '[]', pinned INTEGER NOT NULL DEFAULT 0, archived INTEGER NOT NULL DEFAULT 0,
  leaf TEXT, draft TEXT NOT NULL DEFAULT '', think TEXT NOT NULL DEFAULT 'high', auto_compact INTEGER NOT NULL DEFAULT 1,
  ctx_tokens INTEGER NOT NULL DEFAULT 0, notes TEXT NOT NULL DEFAULT '', system_prompt TEXT NOT NULL DEFAULT '',
  personality TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS messages(seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE,
  session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE, parent TEXT, role TEXT NOT NULL, parts TEXT NOT NULL,
  tokens INTEGER NOT NULL, model TEXT NOT NULL, stats TEXT, created INTEGER NOT NULL, pinned INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS messages_session ON messages(session);
CREATE TABLE IF NOT EXISTS blobs(id TEXT PRIMARY KEY, session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  kind TEXT NOT NULL, name TEXT NOT NULL, size INTEGER NOT NULL, caption TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS blobs_session ON blobs(session);
CREATE TABLE IF NOT EXISTS compactions(id TEXT PRIMARY KEY, session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  kind TEXT NOT NULL, upto TEXT NOT NULL, summary TEXT NOT NULL, turns INTEGER NOT NULL, saved INTEGER NOT NULL, created INTEGER NOT NULL);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(text, message UNINDEXED, session UNINDEXED);
PRAGMA user_version = 3;";

pub struct Store {
    db: Connection,
    blobs: PathBuf,
    blob_key: Key,
    id_key: Key,
}

fn json<T: serde::de::DeserializeOwned>(text: String) -> rusqlite::Result<T> {
    serde_json::from_str(&text).map_err(|e| {
        rusqlite::Error::FromSqlConversionFailure(0, rusqlite::types::Type::Text, Box::new(e))
    })
}

fn message(row: &Row) -> rusqlite::Result<Message> {
    let role: String = row.get("role")?;
    Ok(Message {
        id: row.get("id")?,
        session: row.get("session")?,
        parent: row.get("parent")?,
        role: json(format!("\"{role}\""))?,
        parts: json(row.get("parts")?)?,
        tokens: row.get::<_, i64>("tokens")? as usize,
        model: row.get("model")?,
        stats: row
            .get::<_, Option<String>>("stats")?
            .map(json)
            .transpose()?,
        created: row.get("created")?,
        pinned: row.get("pinned")?,
    })
}

fn session(row: &Row) -> rusqlite::Result<Session> {
    Ok(Session {
        id: row.get("id")?,
        title: row.get("title")?,
        profile: row.get("profile")?,
        created: row.get("created")?,
        updated: row.get("updated")?,
        tags: json(row.get("tags")?)?,
        pinned: row.get("pinned")?,
        archived: row.get("archived")?,
        leaf: row.get("leaf")?,
        draft: row.get("draft")?,
        think: row.get("think")?,
        auto_compact: row.get("auto_compact")?,
        ctx_tokens: row.get::<_, i64>("ctx_tokens")? as usize,
        notes: row.get("notes")?,
        system_prompt: row.get("system_prompt")?,
        personality: row.get("personality")?,
    })
}

impl Store {
    pub fn open(data: &Path, master: &Key) -> Result<Self> {
        private_dir(data)?;
        let blobs = data.join("blobs");
        private_dir(&blobs)?;
        let db = Connection::open(data.join("store.db"))?;
        let key = master.derive("db");
        let hex = Zeroizing::new(
            key.bytes()
                .iter()
                .map(|b| format!("{b:02x}"))
                .collect::<String>(),
        );
        db.execute_batch(&Zeroizing::new(format!(
            "PRAGMA key = \"x'{}'\";",
            hex.as_str()
        )))?;
        let cipher: Option<String> = db
            .query_row("PRAGMA cipher_version", [], |r| r.get(0))
            .optional()?;
        if cipher.is_none_or(|v| v.is_empty()) {
            bail!("this build has no SQLCipher; refusing to write an unencrypted store");
        }
        db.query_row("SELECT count(*) FROM sqlite_master", [], |r| {
            r.get::<_, i64>(0)
        })
        .context("the store does not open with this key")?;
        db.execute_batch("PRAGMA journal_mode = WAL; PRAGMA foreign_keys = ON; PRAGMA temp_store = MEMORY; PRAGMA secure_delete = ON;")?;
        let version: i64 = db.query_row("PRAGMA user_version", [], |r| r.get(0))?;
        if version > 3 {
            bail!("the store was written by a newer Lostra");
        }
        // Each step is one transaction: a crash in between must not leave a column that the next start adds again.
        for (from, column) in [(1, "system_prompt"), (2, "personality")] {
            if (1..=from).contains(&version) {
                db.execute_batch(&format!("BEGIN; ALTER TABLE sessions ADD COLUMN {column} TEXT NOT NULL DEFAULT ''; PRAGMA user_version = {}; COMMIT;", from + 1))?;
            }
        }
        db.execute_batch(SCHEMA)?;
        Ok(Self {
            db,
            blobs,
            blob_key: master.derive("blob"),
            id_key: master.derive("id"),
        })
    }

    // Sessions

    pub fn create_session(
        &self,
        profile: &str,
        think: &str,
        auto_compact: bool,
    ) -> Result<Session> {
        let s = Session {
            id: new_id(),
            title: "New chat".into(),
            profile: profile.into(),
            created: now(),
            updated: now(),
            think: think.into(),
            auto_compact,
            ..Default::default()
        };
        self.save_session(&s)?;
        Ok(s)
    }

    pub fn save_session(&self, s: &Session) -> Result<()> {
        self.db.execute(
            "INSERT INTO sessions(id,title,profile,created,updated,tags,pinned,archived,leaf,draft,think,auto_compact,ctx_tokens,notes,system_prompt,personality)
             VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13,?14,?15,?16)
             ON CONFLICT(id) DO UPDATE SET title=?2,profile=?3,updated=?5,tags=?6,pinned=?7,archived=?8,leaf=?9,draft=?10,think=?11,
             auto_compact=?12,ctx_tokens=?13,notes=?14,system_prompt=?15,personality=?16",
            params![
                s.id, s.title, s.profile, s.created, s.updated, serde_json::to_string(&s.tags)?, s.pinned, s.archived, s.leaf,
                s.draft, s.think, s.auto_compact, s.ctx_tokens as i64, s.notes, s.system_prompt, s.personality
            ],
        )?;
        Ok(())
    }

    /// Change a session through a closure, so callers never write back a stale copy.
    pub fn update_session(&self, id: &str, change: impl FnOnce(&mut Session)) -> Result<Session> {
        let mut s = self.session(id)?;
        change(&mut s);
        self.save_session(&s)?;
        Ok(s)
    }

    pub fn session(&self, id: &str) -> Result<Session> {
        self.db
            .query_row("SELECT * FROM sessions WHERE id=?1", [id], session)
            .optional()?
            .context("no such session")
    }

    pub fn sessions(&self) -> Result<Vec<Session>> {
        let mut q = self
            .db
            .prepare("SELECT * FROM sessions ORDER BY pinned DESC, updated DESC, id DESC")?;
        Ok(q.query_map([], session)?.collect::<rusqlite::Result<_>>()?)
    }

    pub fn delete_session(&self, id: &str) -> Result<()> {
        self.delete_sessions(&[id.to_string()])?;
        Ok(())
    }

    pub fn delete_sessions(&self, ids: &[String]) -> Result<usize> {
        if ids.is_empty() {
            return Ok(0);
        }
        let mut q = self.db.prepare("SELECT id FROM blobs WHERE session=?1")?;
        let mut files = Vec::new();
        for id in ids {
            let found = q
                .query_map([id], |r| r.get::<_, String>(0))?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            files.extend(found);
        }
        drop(q);
        let tx = self.db.unchecked_transaction()?;
        let mut deleted = 0usize;
        for id in ids {
            tx.execute("DELETE FROM messages_fts WHERE session=?1", [id])?;
            deleted += tx.execute("DELETE FROM sessions WHERE id=?1", [id])?;
        }
        tx.commit()?;
        for file in files {
            let _ = std::fs::remove_file(self.blobs.join(file));
        }
        Ok(deleted)
    }

    // Messages

    /// Store a message and make it the session's active leaf.
    pub fn add_message(&self, m: &Message) -> Result<()> {
        let tx = self.db.unchecked_transaction()?;
        self.insert_message(m)?;
        tx.execute(
            "UPDATE sessions SET leaf=?2, updated=?3 WHERE id=?1",
            params![m.session, m.id, now()],
        )?;
        tx.commit()?;
        Ok(())
    }

    fn insert_message(&self, m: &Message) -> Result<()> {
        self.db.execute(
            "INSERT INTO messages(id,session,parent,role,parts,tokens,model,stats,created,pinned) VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?9,?10)",
            params![
                m.id, m.session, m.parent, m.role.name(), serde_json::to_string(&m.parts)?, m.tokens as i64, m.model,
                m.stats.as_ref().map(serde_json::to_string).transpose()?, m.created, m.pinned
            ],
        )?;
        self.db.execute(
            "INSERT INTO messages_fts(text,message,session) VALUES(?1,?2,?3)",
            params![m.text(), m.id, m.session],
        )?;
        Ok(())
    }

    pub fn message(&self, id: &str) -> Result<Message> {
        self.db
            .query_row("SELECT * FROM messages WHERE id=?1", [id], message)
            .optional()?
            .context("no such message")
    }

    pub fn set_tokens(&self, id: &str, tokens: usize) -> Result<()> {
        self.db.execute(
            "UPDATE messages SET tokens=?2 WHERE id=?1",
            params![id, tokens as i64],
        )?;
        Ok(())
    }

    pub fn set_pinned(&self, id: &str, pinned: bool) -> Result<()> {
        self.db.execute(
            "UPDATE messages SET pinned=?2 WHERE id=?1",
            params![id, pinned],
        )?;
        Ok(())
    }

    /// Every message of a session, oldest first.
    pub fn tree(&self, session: &str) -> Result<Vec<Message>> {
        let mut q = self
            .db
            .prepare("SELECT * FROM messages WHERE session=?1 ORDER BY seq")?;
        Ok(q.query_map([session], message)?
            .collect::<rusqlite::Result<_>>()?)
    }

    /// Clear a deleted personality from every session that referenced it.
    pub fn clear_personality(&self, name: &str) -> Result<usize> {
        Ok(self.db.execute(
            "UPDATE sessions SET personality='' WHERE personality=?1",
            [name],
        )?)
    }

    /// The branch that ends at `leaf`, oldest first.
    pub fn path(&self, session: &str, leaf: Option<&str>) -> Result<Vec<Message>> {
        let mut q = self.db.prepare(
            "WITH RECURSIVE up(id, parent, depth) AS (
               SELECT id, parent, 0 FROM messages WHERE id=?2 AND session=?1
               UNION ALL SELECT m.id, m.parent, up.depth+1 FROM messages m JOIN up ON m.id=up.parent WHERE m.session=?1 AND up.depth < 100000)
             SELECT messages.* FROM up JOIN messages ON messages.id=up.id ORDER BY up.depth DESC",
        )?;
        Ok(q.query_map(params![session, leaf], message)?
            .collect::<rusqlite::Result<_>>()?)
    }

    /// Follow the newest child down from a message, so stepping to a sibling shows its latest continuation.
    pub fn newest_leaf(&self, session: &str, from: &str) -> Result<String> {
        let exists: Option<i64> = self
            .db
            .query_row(
                "SELECT 1 FROM messages WHERE id=?1 AND session=?2",
                params![from, session],
                |r| r.get(0),
            )
            .optional()?;
        if exists.is_none() {
            bail!("no such message in this session");
        }
        let mut newest: HashMap<String, String> = HashMap::new();
        for m in self.tree(session)? {
            if let Some(parent) = m.parent {
                newest.insert(parent, m.id);
            }
        }
        let mut id = from.to_string();
        let mut seen = HashSet::new();
        while seen.insert(id.clone())
            && let Some(next) = newest.get(&id)
        {
            id = next.clone();
        }
        Ok(id)
    }

    pub fn search(&self, query: &str, session: Option<&str>, limit: usize) -> Result<Vec<Hit>> {
        let terms: Vec<String> = query
            .split_whitespace()
            .map(|t| format!("\"{}\"*", t.replace('"', "\"\"")))
            .collect();
        if terms.is_empty() {
            return Ok(vec![]);
        }
        let mut q = self.db.prepare(
            "SELECT f.session, s.title, f.message, snippet(messages_fts, 0, '', '', ' … ', 16) FROM messages_fts f
             JOIN sessions s ON s.id=f.session WHERE messages_fts MATCH ?1 AND (?2 IS NULL OR f.session=?2) ORDER BY rank LIMIT ?3",
        )?;
        let rows = q.query_map(params![terms.join(" "), session, limit as i64], |r| {
            Ok(Hit {
                session: r.get(0)?,
                title: r.get(1)?,
                message: r.get(2)?,
                snippet: r.get(3)?,
            })
        })?;
        let mut out: Vec<Hit> = Vec::new();
        if session.is_none() {
            let needle = query.to_lowercase();
            for s in self
                .sessions()?
                .into_iter()
                .filter(|s| s.title.to_lowercase().contains(&needle))
            {
                if let Some(leaf) = s.leaf {
                    out.push(Hit {
                        session: s.id,
                        snippet: s.title.clone(),
                        title: s.title,
                        message: leaf,
                    });
                }
            }
        }
        for hit in rows.collect::<rusqlite::Result<Vec<_>>>()? {
            if !out
                .iter()
                .any(|h| h.session == hit.session && h.message == hit.message)
            {
                out.push(hit);
            }
        }
        out.truncate(limit);
        Ok(out)
    }

    // Blobs

    pub fn put_blob(&self, session: &str, kind: &str, name: &str, data: &[u8]) -> Result<String> {
        let id = keyed_id(&self.id_key, &[session.as_bytes(), data]);
        let path = self.blobs.join(&id);
        if !path.exists() {
            crate::config::write_private(&path, &encrypt_blob(&self.blob_key, &id, data)?)?;
        }
        self.db.execute(
            "INSERT INTO blobs(id,session,kind,name,size) VALUES(?1,?2,?3,?4,?5) ON CONFLICT(id) DO NOTHING",
            params![id, session, kind, name, data.len() as i64],
        )?;
        Ok(id)
    }

    pub fn blob(&self, id: &str) -> Result<Vec<u8>> {
        let info = self.blob_info(id)?;
        decrypt_blob(
            &self.blob_key,
            &info.id,
            &std::fs::read(self.blobs.join(&info.id))?,
        )
    }

    pub fn blob_info(&self, id: &str) -> Result<BlobInfo> {
        self.db
            .query_row(
                "SELECT id,kind,name,size,caption FROM blobs WHERE id=?1",
                [id],
                |r| {
                    Ok(BlobInfo {
                        id: r.get(0)?,
                        kind: r.get(1)?,
                        name: r.get(2)?,
                        size: r.get::<_, i64>(3)? as usize,
                        caption: r.get(4)?,
                    })
                },
            )
            .optional()?
            .context("no such blob")
    }

    pub fn blob_in_session(&self, id: &str, session: &str) -> Result<bool> {
        Ok(self
            .db
            .query_row(
                "SELECT 1 FROM blobs WHERE id=?1 AND session=?2",
                [id, session],
                |_| Ok(()),
            )
            .optional()?
            .is_some())
    }

    pub fn set_caption(&self, id: &str, caption: &str) -> Result<()> {
        self.db
            .execute("UPDATE blobs SET caption=?2 WHERE id=?1", [id, caption])?;
        Ok(())
    }

    pub fn uncaptioned(&self, session: &str) -> Result<Vec<BlobInfo>> {
        let mut q = self.db.prepare("SELECT id,kind,name,size,caption FROM blobs WHERE session=?1 AND kind='image' AND caption='' LIMIT 8")?;
        let rows = q.query_map([session], |r| {
            Ok(BlobInfo {
                id: r.get(0)?,
                kind: r.get(1)?,
                name: r.get(2)?,
                size: r.get::<_, i64>(3)? as usize,
                caption: r.get(4)?,
            })
        })?;
        Ok(rows.collect::<rusqlite::Result<_>>()?)
    }

    // Compactions

    pub fn add_compaction(&self, c: &Compaction) -> Result<()> {
        let tx = self.db.unchecked_transaction()?;
        if c.kind == "draft" {
            tx.execute(
                "DELETE FROM compactions WHERE session=?1 AND kind='draft'",
                [&c.session],
            )?;
        }
        tx.execute(
            "INSERT INTO compactions(id,session,kind,upto,summary,turns,saved,created) VALUES(?1,?2,?3,?4,?5,?6,?7,?8)",
            params![c.id, c.session, c.kind, c.upto, c.summary, c.turns as i64, c.saved as i64, c.created],
        )?;
        tx.commit()?;
        Ok(())
    }

    /// Oldest first.
    pub fn compactions(&self, session: &str) -> Result<Vec<Compaction>> {
        let mut q = self
            .db
            .prepare("SELECT * FROM compactions WHERE session=?1 ORDER BY created, id")?;
        let rows = q.query_map([session], |r| {
            Ok(Compaction {
                id: r.get("id")?,
                session: r.get("session")?,
                kind: r.get("kind")?,
                upto: r.get("upto")?,
                summary: r.get("summary")?,
                turns: r.get::<_, i64>("turns")? as usize,
                saved: r.get::<_, i64>("saved")? as usize,
                created: r.get("created")?,
            })
        })?;
        Ok(rows.collect::<rusqlite::Result<_>>()?)
    }

    /// Import a whole session under fresh ids. `blobs` maps old blob ids to (info, bytes).
    pub fn import(
        &self,
        mut s: Session,
        messages: Vec<Message>,
        compactions: Vec<Compaction>,
        blobs: Vec<(BlobInfo, Vec<u8>)>,
    ) -> Result<Session> {
        let mut parents: HashMap<&str, Option<&str>> = HashMap::new();
        for m in &messages {
            if parents.insert(m.id.as_str(), m.parent.as_deref()).is_some() {
                bail!("the bundle contains duplicate message ids");
            }
        }
        for m in &messages {
            let mut seen = HashSet::new();
            let mut cur = Some(m.id.as_str());
            while let Some(id) = cur {
                if !seen.insert(id) {
                    bail!("the bundle contains a message cycle");
                }
                cur = *parents
                    .get(id)
                    .context("the bundle refers to a missing item")?;
            }
        }
        let mut msg_ids: HashMap<String, String> = HashMap::new();
        let mut blob_ids: HashMap<String, String> = HashMap::new();
        for m in &messages {
            msg_ids.insert(m.id.clone(), new_id());
        }
        let map = |ids: &HashMap<String, String>, id: &str| {
            ids.get(id)
                .cloned()
                .context("the bundle refers to a missing item")
        };
        s.id = new_id();
        let leaf = s.leaf.take();
        let mut written = Vec::new();
        let res = (|| -> Result<Session> {
            let tx = self.db.unchecked_transaction()?;
            self.save_session(&s)?;
            for (info, data) in blobs {
                let id = self.put_blob(&s.id, &info.kind, &info.name, &data)?;
                written.push(id.clone());
                self.set_caption(&id, &info.caption)?;
                blob_ids.insert(info.id, id);
            }
            for mut m in messages {
                m.id = map(&msg_ids, &m.id)?;
                m.session = s.id.clone();
                m.parent = m.parent.map(|p| map(&msg_ids, &p)).transpose()?;
                for part in &mut m.parts {
                    match part {
                        Part::Image { blob, .. } => *blob = map(&blob_ids, blob)?,
                        Part::ToolResult {
                            handle: Some(h),
                            text,
                            ..
                        } => {
                            let old = h.clone();
                            let new_h = msg_ids
                                .get(&old)
                                .or_else(|| blob_ids.get(&old))
                                .cloned()
                                .context("the bundle refers to a missing item")?;
                            let old_needle = format!("read_result handle=\"{old}\"");
                            if text.contains(&old_needle) {
                                *text = text.replace(
                                    &old_needle,
                                    &format!("read_result handle=\"{new_h}\""),
                                );
                            }
                            *h = new_h;
                        }
                        Part::ToolResult { text, .. } => {
                            for (old, new_id) in &msg_ids {
                                let needle = format!("read_result handle=\"{old}\"");
                                if text.contains(&needle) {
                                    *text = text.replace(
                                        &needle,
                                        &format!("read_result handle=\"{new_id}\""),
                                    );
                                }
                            }
                        }
                        _ => {}
                    }
                }
                self.insert_message(&m)?;
            }
            for mut c in compactions {
                (c.id, c.session, c.upto) = (new_id(), s.id.clone(), map(&msg_ids, &c.upto)?);
                self.db.execute(
                    "INSERT INTO compactions(id,session,kind,upto,summary,turns,saved,created) VALUES(?1,?2,?3,?4,?5,?6,?7,?8)",
                    params![c.id, c.session, c.kind, c.upto, c.summary, c.turns as i64, c.saved as i64, c.created],
                )?;
            }
            s.leaf = leaf.map(|l| map(&msg_ids, &l)).transpose()?;
            self.save_session(&s)?;
            tx.commit()?;
            Ok(s)
        })();
        if res.is_err() {
            for id in written {
                let _ = std::fs::remove_file(self.blobs.join(id));
            }
        }
        res
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn text(s: &Session, parent: Option<String>, role: Role, t: &str) -> Message {
        Message::new(&s.id, parent, role, vec![Part::Text { text: t.into() }])
    }

    #[test]
    fn nothing_readable_on_disk_and_wrong_key_fails() {
        let dir = tempfile::tempdir().unwrap();
        let key = Key::random();
        let store = Store::open(dir.path(), &key).unwrap();
        let s = store.create_session("p", "high", true).unwrap();
        store
            .add_message(&text(&s, None, Role::User, "PLAINTEXTNEEDLE"))
            .unwrap();
        let blob = store
            .put_blob(&s.id, "image", "a.png", b"PLAINTEXTNEEDLE blob")
            .unwrap();
        assert_eq!(store.blob(&blob).unwrap(), b"PLAINTEXTNEEDLE blob");
        for entry in std::fs::read_dir(dir.path())
            .unwrap()
            .chain(std::fs::read_dir(dir.path().join("blobs")).unwrap())
        {
            let path = entry.unwrap().path();
            if path.is_file() {
                let raw = std::fs::read(&path).unwrap();
                assert!(
                    !raw.windows(15).any(|w| w == b"PLAINTEXTNEEDLE"),
                    "{path:?} leaks text"
                );
                assert!(
                    !raw.starts_with(b"SQLite format 3"),
                    "{path:?} is not encrypted"
                );
            }
        }
        drop(store);
        assert!(Store::open(dir.path(), &Key::random()).is_err());
        assert_eq!(
            Store::open(dir.path(), &key)
                .unwrap()
                .sessions()
                .unwrap()
                .len(),
            1
        );
    }

    #[test]
    fn branches_search_and_delete() {
        let dir = tempfile::tempdir().unwrap();
        let store = Store::open(dir.path(), &Key::random()).unwrap();
        let s = store.create_session("p", "high", true).unwrap();
        let q = text(&s, None, Role::User, "what is a zebra");
        let a1 = text(&s, Some(q.id.clone()), Role::Assistant, "an animal");
        let a2 = text(&s, Some(q.id.clone()), Role::Assistant, "a striped animal");
        let next = text(&s, Some(a1.id.clone()), Role::User, "thanks");
        for m in [&q, &a1, &a2, &next] {
            store.add_message(m).unwrap();
        }
        let path = store.path(&s.id, Some(&next.id)).unwrap();
        assert_eq!(
            path.iter().map(|m| &m.id).collect::<Vec<_>>(),
            [&q.id, &a1.id, &next.id]
        );
        assert_eq!(store.newest_leaf(&s.id, &a1.id).unwrap(), next.id);
        assert_eq!(store.search("stri", None, 5).unwrap()[0].message, a2.id);
        assert!(
            store.search("\" OR (", None, 5).is_ok(),
            "query syntax must not reach FTS5"
        );
        let blob = store.put_blob(&s.id, "image", "a", b"x").unwrap();
        store.delete_session(&s.id).unwrap();
        assert!(store.search("zebra", None, 5).unwrap().is_empty());
        assert!(!dir.path().join("blobs").join(blob).exists());
        assert!(store.tree(&s.id).unwrap().is_empty());

        let s1 = store.create_session("p", "high", true).unwrap();
        let s2 = store.create_session("p", "high", true).unwrap();
        let s3 = store.create_session("p", "high", true).unwrap();
        let b1 = store.put_blob(&s1.id, "image", "a", b"a").unwrap();
        let b2 = store.put_blob(&s2.id, "image", "b", b"b").unwrap();
        let b3 = store.put_blob(&s3.id, "image", "c", b"c").unwrap();
        store
            .add_message(&text(&s1, None, Role::User, "alpha bulk"))
            .unwrap();
        store
            .add_message(&text(&s2, None, Role::User, "beta bulk"))
            .unwrap();
        store
            .add_message(&text(&s3, None, Role::User, "gamma keep"))
            .unwrap();
        assert_eq!(
            store
                .delete_sessions(&[s1.id.clone(), s2.id.clone()])
                .unwrap(),
            2
        );
        let left = store.sessions().unwrap();
        assert_eq!(left.len(), 1);
        assert_eq!(left[0].id, s3.id);
        let blobs = dir.path().join("blobs");
        assert!(!blobs.join(&b1).exists() && !blobs.join(&b2).exists() && blobs.join(&b3).exists());
        assert!(store.search("alpha", None, 10).unwrap().is_empty());
        assert_eq!(store.search("gamma", None, 10).unwrap().len(), 1);
    }

    #[test]
    fn import_rejects_cycles_and_cleans_blobs() {
        let dir = tempfile::tempdir().unwrap();
        let store = Store::open(dir.path(), &Key::random()).unwrap();
        let s = store.create_session("p", "high", true).unwrap();
        let a = Message {
            id: "a".into(),
            parent: Some("b".into()),
            ..text(&s, None, Role::User, "hi")
        };
        let b = Message {
            id: "b".into(),
            parent: Some("a".into()),
            ..text(&s, None, Role::Assistant, "yo")
        };
        let blob = BlobInfo {
            id: "b1".into(),
            kind: "image".into(),
            name: "x.png".into(),
            size: 3,
            caption: String::new(),
        };
        assert!(
            store
                .import(s, vec![a, b], vec![], vec![(blob, b"IMG".to_vec())])
                .is_err()
        );
        assert_eq!(
            std::fs::read_dir(dir.path().join("blobs")).unwrap().count(),
            0
        );
    }

    #[test]
    fn search_respects_limit_and_deduplicates_title_hits() {
        let dir = tempfile::tempdir().unwrap();
        let store = Store::open(dir.path(), &Key::random()).unwrap();
        for i in 0..5 {
            let s = store.create_session("p", "high", true).unwrap();
            let s = store
                .update_session(&s.id, |s| s.title = format!("alpha {i}"))
                .unwrap();
            store
                .add_message(&text(&s, None, Role::User, "alpha body"))
                .unwrap();
        }
        let hits = store.search("alpha", None, 3).unwrap();
        assert_eq!(hits.len(), 3);
        let all = store.search("alpha", None, 10).unwrap();
        assert_eq!(
            all.len(),
            5,
            "title hit and leaf message hit must not duplicate"
        );
    }

    #[test]
    fn migrates_v1_sessions_and_encrypts_system_prompt() {
        let dir = tempfile::tempdir().unwrap();
        let key = Key::random();
        let db = Connection::open(dir.path().join("store.db")).unwrap();
        let db_key = key.derive("db");
        let hex = Zeroizing::new(
            db_key
                .bytes()
                .iter()
                .map(|b| format!("{b:02x}"))
                .collect::<String>(),
        );
        db.execute_batch(&format!(
            "PRAGMA key = \"x'{}'\";
             CREATE TABLE sessions(id TEXT PRIMARY KEY, title TEXT NOT NULL, profile TEXT NOT NULL, created INTEGER NOT NULL,
               updated INTEGER NOT NULL, tags TEXT NOT NULL DEFAULT '[]', pinned INTEGER NOT NULL DEFAULT 0, archived INTEGER NOT NULL DEFAULT 0,
               leaf TEXT, draft TEXT NOT NULL DEFAULT '', think TEXT NOT NULL DEFAULT 'high', auto_compact INTEGER NOT NULL DEFAULT 1,
               ctx_tokens INTEGER NOT NULL DEFAULT 0, notes TEXT NOT NULL DEFAULT '');
             INSERT INTO sessions(id,title,profile,created,updated) VALUES('old1','Old chat','p',1,1);
             PRAGMA user_version = 1;",
            hex.as_str()
        ))
        .unwrap();
        drop(db);

        let store = Store::open(dir.path(), &key).unwrap();
        let s = store.session("old1").unwrap();
        assert_eq!(
            (
                s.title.as_str(),
                s.system_prompt.as_str(),
                s.personality.as_str()
            ),
            ("Old chat", "", "")
        );
        store
            .update_session("old1", |s| {
                (s.system_prompt, s.personality) = ("SECRET_CHAT_PROMPT".into(), "pirate".into())
            })
            .unwrap();
        drop(store);
        let raw = std::fs::read(dir.path().join("store.db")).unwrap();
        assert!(!raw.windows(18).any(|w| w == b"SECRET_CHAT_PROMPT"));
        let s = Store::open(dir.path(), &key)
            .unwrap()
            .session("old1")
            .unwrap();
        assert_eq!(
            (s.system_prompt.as_str(), s.personality.as_str()),
            ("SECRET_CHAT_PROMPT", "pirate")
        );
    }

    #[test]
    fn cross_session_isolation_clear_personality_and_import_id_maps() {
        let dir = tempfile::tempdir().unwrap();
        let key = Key::random();
        let store = Store::open(dir.path(), &key).unwrap();
        let s1 = store.create_session("p", "high", true).unwrap();
        let s2 = store.create_session("p", "high", true).unwrap();
        let m1 = text(&s1, None, Role::User, "one");
        store.add_message(&m1).unwrap();
        assert!(
            store.newest_leaf(&s2.id, &m1.id).is_err(),
            "cross-session leaf must fail"
        );
        assert!(store.path(&s2.id, Some(&m1.id)).unwrap().is_empty());

        store
            .update_session(&s1.id, |s| s.personality = "ghost".into())
            .unwrap();
        assert_eq!(store.clear_personality("ghost").unwrap(), 1);
        assert!(store.session(&s1.id).unwrap().personality.is_empty());

        let tr = Message::new(
            &s1.id,
            Some(m1.id.clone()),
            Role::Tool,
            vec![Part::ToolResult {
                id: "c1".into(),
                name: "shell".into(),
                text: format!("[cut; read_result handle=\"{}\"]", m1.id),
                ok: true,
                handle: Some(m1.id.clone()),
            }],
        );
        let blob_info = BlobInfo {
            id: m1.id.clone(),
            kind: "image".into(),
            name: "img.png".into(),
            size: 3,
            caption: String::new(),
        };
        let mut imp_s = s1.clone();
        imp_s.leaf = Some(tr.id.clone());
        let imported = store
            .import(
                imp_s,
                vec![m1.clone(), tr],
                vec![],
                vec![(blob_info, b"xyz".to_vec())],
            )
            .unwrap();
        let path = store.path(&imported.id, imported.leaf.as_deref()).unwrap();
        assert_eq!(path.len(), 2);
        let Part::ToolResult {
            handle: Some(h),
            text,
            ..
        } = &path[1].parts[0]
        else {
            panic!("expected tool result")
        };
        assert_eq!(h, &path[0].id);
        assert!(text.contains(&format!("read_result handle=\"{}\"", path[0].id)));
    }
}
