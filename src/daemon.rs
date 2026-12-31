//! lostrad: the one process that holds keys, writes the store, starts engines and runs tools.
use crate::config::{
    Config, McpServer, Mode, Paths, Permission, Profile, Scope, private_dir, write_private,
};
use crate::context::{self, Active, SUMMARY_TOKENS, View};
use crate::engine::{self, Delta, Reply, Supervisor};
use crate::mcp::Mcp;
use crate::proto::{self, Approval, Event};
use crate::store::{Compaction, Message, Part, Role, Session, Stats, Store, new_id, now};
use crate::vault::{Cost, Key, Vault};
use crate::{export, media, skills, tools};
use anyhow::{Context, Result, anyhow, bail};
use base64::{Engine as _, prelude::BASE64_STANDARD as B64};
use futures_util::future::join_all;
use serde_json::{Value, json};
use std::collections::{BTreeMap, HashMap, HashSet};
use std::os::fd::FromRawFd;
use std::path::PathBuf;
use std::sync::{Arc, Mutex, MutexGuard};
use std::time::{Duration, Instant};
use tokio::net::{UnixListener, UnixStream};
use tokio::sync::{broadcast, mpsc, oneshot};
use tokio_util::sync::CancellationToken;

type Db = Arc<Mutex<Store>>;
type McpState = (BTreeMap<String, McpServer>, Arc<Mcp>);

struct Decision {
    allow: bool,
    always: bool,
    args: Option<Value>,
}

#[derive(Default)]
struct Turn {
    cancel: CancellationToken,
    partial: Arc<Mutex<(String, String)>>,
    scope: Arc<Mutex<Scope>>,
}

/// Open connections, and whether the engine should stop when the last one closes.
#[derive(Default)]
struct Clients {
    open: usize,
    unload: bool,
}

#[derive(Clone)]
struct FileUndo {
    path: PathBuf,
    before: Option<(Vec<u8>, std::fs::Permissions)>,
    call_id: String,
}

pub struct Daemon {
    paths: Paths,
    open: Mutex<Option<(Key, Db)>>,
    engine: Supervisor,
    /// One model request at a time: the engines serve a single lane, and another profile would swap the engine away.
    gpu: tokio::sync::Mutex<()>,
    events: broadcast::Sender<Event>,
    turns: Mutex<HashMap<String, Turn>>,
    approvals: Mutex<HashMap<String, (Approval, oneshot::Sender<Decision>)>>,
    always: Mutex<HashSet<(String, String)>>,
    /// Folders the user opened for one chat.
    opened: Mutex<HashMap<String, Vec<PathBuf>>>,
    undos: Mutex<HashMap<String, Vec<FileUndo>>>,
    clients: Mutex<Clients>,
    background: Mutex<CancellationToken>,
    mcp: tokio::sync::Mutex<Option<McpState>>,
    active: Mutex<Instant>,
    unlocking: tokio::sync::Mutex<()>,
}

fn lock<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(|e| e.into_inner())
}

fn text_param<'a>(p: &'a Value, name: &str) -> Result<&'a str> {
    p[name].as_str().with_context(|| format!("missing {name}"))
}

pub async fn serve(paths: Paths) -> Result<()> {
    unsafe {
        libc::umask(0o077);
        // No core dumps and no debugger access for a process that holds keys.
        libc::prctl(libc::PR_SET_DUMPABLE, 0);
    }
    private_dir(&paths.runtime)?;
    let guard = std::fs::File::create(paths.runtime.join("lostrad.lock"))?;
    guard
        .try_lock()
        .map_err(|_| anyhow!("lostrad is already running"))?;
    let _ = std::fs::remove_dir_all(paths.runtime.join("frames"));
    let listener = match std::env::var("LISTEN_PID") {
        Ok(pid) if pid == std::process::id().to_string() => {
            // systemd hands the socket over without close-on-exec; engines and tools must not inherit it.
            unsafe { libc::fcntl(3, libc::F_SETFD, libc::FD_CLOEXEC) };
            let l = unsafe { std::os::unix::net::UnixListener::from_raw_fd(3) };
            l.set_nonblocking(true)?;
            UnixListener::from_std(l)?
        }
        _ => {
            let _ = std::fs::remove_file(paths.socket());
            UnixListener::bind(paths.socket())?
        }
    };
    let (events, _) = broadcast::channel(4096);
    let sender = events.clone();
    let daemon = Arc::new(Daemon {
        engine: Supervisor::new(paths.clone(), move |state| {
            let _ = sender.send(Event::Engine { state });
        }),
        paths,
        open: Mutex::default(),
        gpu: Default::default(),
        events,
        turns: Mutex::default(),
        approvals: Mutex::default(),
        always: Mutex::default(),
        opened: Mutex::default(),
        undos: Mutex::default(),
        clients: Mutex::default(),
        background: Mutex::default(),
        mcp: tokio::sync::Mutex::new(None),
        active: Mutex::new(Instant::now()),
        unlocking: Default::default(),
    });
    let idle = daemon.clone();
    tokio::spawn(async move {
        loop {
            tokio::time::sleep(Duration::from_secs(20)).await;
            let minutes = Config::load(&idle.paths).map_or(30, |c| c.security.idle_lock_minutes);
            let quiet =
                lock(&idle.active).elapsed() > Duration::from_secs(minutes.saturating_mul(60));
            // A turn that only waits for an answer must not keep the keys in memory for ever.
            let waiting: HashSet<String> = lock(&idle.approvals)
                .values()
                .map(|a| a.0.session.clone())
                .collect();
            let working = lock(&idle.turns).keys().any(|id| !waiting.contains(id));
            if minutes > 0 && quiet && !working && lock(&idle.open).is_some() {
                idle.lock_now();
            }
        }
    });
    let mut term = tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate())?;
    loop {
        tokio::select! {
            accepted = listener.accept() => {
                let (stream, _) = match accepted {
                    Ok(conn) => conn,
                    Err(e) => {
                        eprintln!("lostrad: accept failed: {e}");
                        tokio::time::sleep(Duration::from_millis(50)).await;
                        continue;
                    }
                };
                tokio::spawn(daemon.clone().connection(stream));
            }
            _ = term.recv() => break,
            _ = tokio::signal::ctrl_c() => break,
        }
    }
    daemon.lock_now();
    daemon.engine.stop().await;
    Ok(())
}

impl Daemon {
    async fn connection(self: Arc<Self>, stream: UnixStream) {
        let (mut read, mut write) = stream.into_split();
        let (out, mut outgoing) = mpsc::unbounded_channel::<Value>();
        let mut events = self.events.subscribe();
        let writer = tokio::spawn(async move {
            loop {
                let frame = tokio::select! {
                    v = outgoing.recv() => match v { Some(v) => v, None => break },
                    e = events.recv() => match e {
                        Ok(e) => proto::event(&e),
                        Err(broadcast::error::RecvError::Lagged(_)) => proto::event(&Event::Resync),
                        Err(_) => break,
                    },
                };
                if proto::write(&mut write, &frame).await.is_err() {
                    break;
                }
            }
        });
        lock(&self.clients).open += 1;
        let mut window = false;
        while let Ok(Some(v)) = proto::read(&mut read).await {
            // A chat window owns the engine's memory: the model goes when the last window does, however it ends.
            if let Some(on) = v["method"]
                .as_str()
                .and_then(|m| Some(m == "window.open").filter(|on| *on || m == "window.detach"))
            {
                window = on;
                if !on {
                    lock(&self.clients).unload = false;
                }
                let _ = out.send(proto::response(&v["id"], Ok(Value::Null)));
                continue;
            }
            let (this, out) = (self.clone(), out.clone());
            tokio::spawn(async move {
                let method = v["method"].as_str().unwrap_or("").to_string();
                let result = this.handle(&method, &v["params"]).await;
                let _ = out.send(proto::response(&v["id"], result));
            });
        }
        drop(out);
        writer.abort();
        let unload = {
            let mut clients = lock(&self.clients);
            clients.open -= 1;
            clients.unload |= window;
            clients.open == 0 && std::mem::take(&mut clients.unload)
        };
        if unload {
            // Re-check briefly so a fast reconnect does not get stopped by the closing window.
            tokio::time::sleep(Duration::from_millis(50)).await;
            if lock(&self.clients).open == 0 {
                self.unload().await;
            }
        }
    }

    /// Stop every reply and free the engine's memory.
    async fn unload(&self) {
        lock(&self.background).cancel();
        for turn in lock(&self.turns).values() {
            turn.cancel.cancel();
        }
        self.engine.stop().await;
    }

    fn emit(&self, e: Event) {
        let _ = self.events.send(e);
    }

    fn db(&self) -> Result<Db> {
        lock(&self.open)
            .as_ref()
            .map(|o| o.1.clone())
            .context("locked")
    }

    fn lock_now(self: &Arc<Self>) {
        lock(&self.background).cancel();
        for turn in lock(&self.turns).values() {
            turn.cancel.cancel();
        }
        lock(&self.approvals).clear();
        lock(&self.always).clear();
        lock(&self.opened).clear();
        lock(&self.undos).clear();
        // Running tasks drop their own handle to the store as they stop.
        if lock(&self.open).take().is_some() {
            self.emit(Event::Locked);
        }
        if let Ok(rt) = tokio::runtime::Handle::try_current() {
            let this = self.clone();
            rt.spawn(async move {
                this.engine.stop().await;
            });
        }
    }

    fn opened(&self, key: Key) -> Result<()> {
        let store = Store::open(&self.paths.data, &key)?;
        *lock(&self.open) = Some((key, Arc::new(Mutex::new(store))));
        self.emit(Event::Unlocked);
        Ok(())
    }

    fn idle_session(&self, id: &str) -> Result<()> {
        if lock(&self.turns).contains_key(id) {
            bail!("wait for the current reply, or stop it first");
        }
        Ok(())
    }

    fn changed(&self, s: Session) -> Result<Value> {
        let v = json!(s);
        self.emit(Event::Session { data: s });
        Ok(v)
    }

    async fn handle(self: &Arc<Self>, method: &str, p: &Value) -> Result<Value> {
        if method != "status" {
            *lock(&self.active) = Instant::now();
        }
        let vault = Vault::new(&self.paths.data);
        match method {
            "status" => {
                let unlocked = lock(&self.open).is_some();
                return Ok(
                    json!({"version": env!("CARGO_PKG_VERSION"), "vault": vault.exists(), "unlocked": unlocked,
                    "has_keyring": vault.has_keyring(), "has_passphrase": vault.has_passphrase(),
                    "engine": self.engine.state(), "busy": lock(&self.turns).keys().collect::<Vec<_>>()}),
                );
            }
            "vault.create" => {
                let _one = self.unlocking.lock().await;
                let passphrase = p["passphrase"]
                    .as_str()
                    .filter(|s| !s.is_empty())
                    .map(str::to_string);
                let allow_keyring = Config::load(&self.paths)?
                    .security
                    .unlock
                    .iter()
                    .any(|u| u == "keyring");
                let enroll_keyring =
                    p["keyring"].as_bool().unwrap_or(allow_keyring) || passphrase.is_none();
                if self.paths.data.join("store.db").exists() {
                    bail!(
                        "a store exists without its vault file; restore vault.toml from a backup instead of making a new one"
                    );
                }
                private_dir(&self.paths.data)?;
                let light = cfg!(debug_assertions); // argon2 is far too slow to tune in a debug build
                let (key, code, keyring, keyring_error) = tokio::task::spawn_blocking(move || {
                    vault.create_auto(
                        passphrase.as_deref(),
                        enroll_keyring,
                        if light {
                            Cost {
                                m_kib: 1024,
                                passes: 1,
                            }
                        } else {
                            Cost::tuned()?
                        },
                    )
                })
                .await??;
                self.opened(key)?;
                return Ok(
                    json!({"recovery": code, "keyring": keyring, "keyring_error": keyring_error}),
                );
            }
            "unlock" => {
                let _one = self.unlocking.lock().await;
                if lock(&self.open).is_some() {
                    return Ok(Value::Null);
                }
                let secret = p["passphrase"].as_str().map(str::to_string);
                let cfg_unlock = Config::load(&self.paths)?.security.unlock;
                let allow_keyring = cfg_unlock.iter().any(|u| u == "keyring");
                let allow_passphrase =
                    cfg_unlock.is_empty() || cfg_unlock.iter().any(|u| u == "passphrase");
                let key = tokio::task::spawn_blocking(move || match secret {
                    Some(s) => {
                        let hex_len = s.chars().filter(char::is_ascii_hexdigit).count();
                        if !allow_passphrase && vault.has_keyring() && hex_len != 32 {
                            bail!("passphrase unlock is disabled in security.unlock (use keyring or recovery code)");
                        }
                        vault.unlock(&s)
                    }
                    None if allow_keyring => vault.unlock_keyring(),
                    None => Err(anyhow!("a passphrase is needed")),
                })
                .await??;
                self.opened(key)?;
                return Ok(Value::Null);
            }
            "lock" => {
                self.lock_now();
                return Ok(Value::Null);
            }
            "vault.reset" => {
                let _one = self.unlocking.lock().await;
                self.lock_now();
                self.engine.stop().await;
                let data = self.paths.data.clone();
                tokio::task::spawn_blocking(move || Vault::reset_files(&data)).await??;
                return Ok(Value::Null);
            }
            "engine.stop" => {
                self.unload().await;
                return Ok(Value::Null);
            }
            _ => {}
        }
        let db = self.db()?;
        let id = p["session"].as_str().unwrap_or("");
        match method {
            "vault.passphrase" => {
                let _one = self.unlocking.lock().await;
                let new = text_param(p, "new")?.to_string();
                let old = text_param(p, "old")?.to_string();
                tokio::task::spawn_blocking(move || {
                    vault.change_passphrase(&vault.unlock(&old)?, &new, Cost::tuned()?)
                })
                .await??;
                Ok(Value::Null)
            }
            "vault.keyring" => {
                let _one = self.unlocking.lock().await;
                let master =
                    Key::from_bytes(*lock(&self.open).as_ref().context("locked")?.0.bytes());
                tokio::task::spawn_blocking(move || vault.add_keyring(&master)).await??;
                Ok(Value::Null)
            }
            "vault.keyring.remove" => {
                let _one = self.unlocking.lock().await;
                tokio::task::spawn_blocking(move || vault.remove_keyring()).await??;
                Ok(Value::Null)
            }
            "sessions" => Ok(json!(lock(&db).sessions()?)),
            "session.create" => {
                let cfg = Config::load(&self.paths)?;
                let profile = p["profile"]
                    .as_str()
                    .filter(|s| !s.is_empty())
                    .map(str::to_string)
                    .unwrap_or_else(|| {
                        Config::resolve_profile(&self.paths, &cfg.session.default_profile)
                    });
                if profile.is_empty() {
                    bail!("no model profile yet; press Ctrl+P to add one from a model file");
                }
                Config::profile(&self.paths, &profile)?;
                let store = lock(&db);
                let s = store.create_session(&profile, "high", cfg.session.auto_compact)?;
                self.changed(
                    store.update_session(&s.id, |s| {
                        s.personality = cfg.session.default_personality
                    })?,
                )
            }
            "session.get" => {
                let store = lock(&db);
                let s = store.session(id)?;
                let path = store.path(id, s.leaf.as_deref())?;
                let tree = store.tree(id)?;
                let mut siblings = serde_json::Map::new();
                for m in path.iter().filter(|m| m.role != Role::Tool) {
                    let same: Vec<&Message> = tree
                        .iter()
                        .filter(|o| o.parent == m.parent && o.role == m.role)
                        .collect();
                    if same.len() > 1 {
                        let at = same.iter().position(|o| o.id == m.id).unwrap_or(0);
                        siblings.insert(m.id.clone(), json!([at + 1, same.len()]));
                    }
                }
                let turns = lock(&self.turns);
                let partial = turns.get(id).map(|t| lock(&t.partial).clone());
                let approvals: Vec<Approval> = lock(&self.approvals)
                    .values()
                    .map(|a| a.0.clone())
                    .filter(|a| a.session == id)
                    .collect();
                Ok(
                    json!({"session": s, "messages": path, "siblings": siblings, "compactions": store.compactions(id)?,
                    "busy": turns.contains_key(id), "partial": partial, "approvals": approvals}),
                )
            }
            "session.tree" => Ok(json!(lock(&db).tree(id)?)),
            "session.update" => {
                let (title, profile, think) = (
                    p["title"].as_str(),
                    p["profile"].as_str(),
                    p["think"].as_str(),
                );
                if let Some(profile) = profile {
                    Config::profile(&self.paths, profile)?;
                }
                let personality = p["personality"].as_str();
                if let Some(name) = personality.filter(|n| !n.is_empty()) {
                    Config::personality(&self.paths, name)?;
                }
                if think.is_some_and(|t| !["high", "low", "off"].contains(&t)) {
                    bail!("thinking is high, low or off");
                }
                let tags = p["tags"].as_array().map(|t| {
                    t.iter()
                        .filter_map(|t| t.as_str().map(str::to_string))
                        .collect::<Vec<_>>()
                });
                let s = lock(&db).update_session(id, |s| {
                    let set = |slot: &mut String, v: Option<&str>| v.map(|v| *slot = v.to_string());
                    set(&mut s.title, title);
                    set(&mut s.profile, profile);
                    set(&mut s.think, think);
                    set(&mut s.personality, personality);
                    set(&mut s.notes, p["notes"].as_str());
                    set(&mut s.system_prompt, p["system_prompt"].as_str());
                    s.tags = tags.unwrap_or(std::mem::take(&mut s.tags));
                    s.pinned = p["pinned"].as_bool().unwrap_or(s.pinned);
                    s.archived = p["archived"].as_bool().unwrap_or(s.archived);
                    s.auto_compact = p["auto_compact"].as_bool().unwrap_or(s.auto_compact);
                })?;
                self.changed(s)
            }
            "session.draft" => {
                lock(&db)
                    .update_session(id, |s| s.draft = p["text"].as_str().unwrap_or("").into())?;
                Ok(Value::Null)
            }
            "personality.clear" => {
                let name = text_param(p, "name")?;
                let affected = lock(&db).clear_personality(name)?;
                if affected > 0 {
                    for s in lock(&db).sessions()? {
                        if s.personality.is_empty() {
                            self.emit(Event::Session { data: s });
                        }
                    }
                }
                Ok(json!({"cleared": affected}))
            }
            "session.delete" => {
                self.idle_session(id)?;
                lock(&self.background).cancel();
                lock(&self.undos).remove(id);
                lock(&db).delete_session(id)?;
                self.emit(Event::Deleted { session: id.into() });
                Ok(Value::Null)
            }
            "sessions.delete" => {
                let ids: Vec<String> = p["ids"]
                    .as_array()
                    .context("ids must be a list")?
                    .iter()
                    .map(|v| {
                        v.as_str()
                            .map(str::to_string)
                            .context("session id must be text")
                    })
                    .collect::<Result<_>>()?;
                for sid in &ids {
                    self.idle_session(sid)?;
                }
                lock(&self.background).cancel();
                {
                    let mut undos = lock(&self.undos);
                    for sid in &ids {
                        undos.remove(sid);
                    }
                }
                let deleted = lock(&db).delete_sessions(&ids)?;
                for sid in ids {
                    self.emit(Event::Deleted { session: sid });
                }
                Ok(json!({"deleted": deleted}))
            }
            "session.goto" => {
                self.idle_session(id)?;
                let store = lock(&db);
                let msg_id = text_param(p, "message")?;
                let m = store.message(msg_id)?;
                if m.session != id {
                    bail!("no such message");
                }
                let leaf = store.newest_leaf(id, msg_id)?;
                self.changed(store.update_session(id, |s| s.leaf = Some(leaf))?)
            }
            // Make one message the end of the branch, so the next message starts a new one there.
            "session.branch" => {
                self.idle_session(id)?;
                let store = lock(&db);
                let m = store.message(text_param(p, "message")?)?;
                if m.session != id {
                    bail!("no such message");
                }
                self.changed(store.update_session(id, |s| s.leaf = Some(m.id))?)
            }
            "session.sibling" => {
                self.idle_session(id)?;
                let store = lock(&db);
                let m = store.message(text_param(p, "message")?)?;
                let same: Vec<Message> = store
                    .tree(id)?
                    .into_iter()
                    .filter(|o| o.parent == m.parent && o.role == m.role)
                    .collect();
                let at = same
                    .iter()
                    .position(|o| o.id == m.id)
                    .context("no such message")? as i64;
                let to =
                    (at + p["step"].as_i64().unwrap_or(1)).clamp(0, same.len() as i64 - 1) as usize;
                let leaf = store.newest_leaf(id, &same[to].id)?;
                self.changed(store.update_session(id, |s| s.leaf = Some(leaf))?)
            }
            "message.pin" => {
                lock(&db).set_pinned(
                    text_param(p, "message")?,
                    p["pinned"].as_bool().unwrap_or(true),
                )?;
                Ok(Value::Null)
            }
            "search" => Ok(json!(lock(&db).search(
                text_param(p, "query")?,
                None,
                40
            )?)),
            "blob" => Ok(json!(B64.encode(lock(&db).blob(text_param(p, "id")?)?))),
            "attach" => self.attach(db, id, p).await,
            "send" => {
                let mut parts: Vec<Part> =
                    serde_json::from_value(p["parts"].clone()).unwrap_or_default();
                if let Some(text) = p["text"].as_str().filter(|t| !t.trim().is_empty()) {
                    parts.push(Part::Text { text: text.into() });
                }
                if parts.is_empty() {
                    bail!("the message is empty");
                }
                let cancel = self.claim(id, scope(p))?;
                let m = {
                    let res = (|| -> Result<Message> {
                        let store = lock(&db);
                        let is_edit = p["edit"].as_str().is_some();
                        let parent = match p["edit"].as_str() {
                            Some(old) => {
                                let prev = store.message(old)?;
                                if prev.session != id {
                                    bail!("no such message");
                                }
                                prev.parent
                            }
                            None => store.session(id)?.leaf,
                        };
                        let m = Message::new(id, parent, Role::User, parts);
                        store.add_message(&m)?;
                        self.changed(store.update_session(id, |s| {
                            s.draft.clear();
                            if !is_edit
                                && s.title == "New chat"
                                && let Some(t) = quick_title(&m.parts)
                            {
                                s.title = t;
                            }
                        })?)?;
                        Ok(m)
                    })();
                    match res {
                        Ok(m) => m,
                        Err(e) => {
                            self.release(id, Some(format!("{e:#}")));
                            return Err(e);
                        }
                    }
                };
                self.emit(Event::Message {
                    session: id.into(),
                    data: m,
                });
                self.spawn_claimed_turn(db, id, cancel, None)
            }
            "regenerate" => {
                let prof = p["profile"]
                    .as_str()
                    .filter(|s| !s.is_empty())
                    .map(str::to_string);
                if let Some(ref name) = prof {
                    Config::profile(&self.paths, name)?;
                }
                let cancel = self.claim(id, scope(p))?;
                let res = (|| -> Result<()> {
                    let store = lock(&db);
                    let mut m = store.message(text_param(p, "message")?)?;
                    if m.session != id {
                        bail!("no such message");
                    }
                    let mut seen = HashSet::new();
                    while m.role != Role::User {
                        if !seen.insert(m.id.clone()) {
                            bail!("message history contains a cycle");
                        }
                        m = store.message(
                            m.parent
                                .as_deref()
                                .context("no request before this reply")?,
                        )?;
                        if m.session != id {
                            bail!("no such message");
                        }
                    }
                    self.changed(store.update_session(id, |s| s.leaf = Some(m.id))?)?;
                    Ok(())
                })();
                if let Err(e) = res {
                    self.release(id, Some(format!("{e:#}")));
                    return Err(e);
                }
                self.spawn_claimed_turn(db, id, cancel, prof)
            }
            "undo" => {
                self.idle_session(id)?;
                let (idx, entry) = {
                    let map = lock(&self.undos);
                    let list = map
                        .get(id)
                        .context("there is no file edit to undo in this chat")?;
                    let idx = match p["call_id"].as_str().filter(|s| !s.is_empty()) {
                        Some(cid) => list
                            .iter()
                            .rposition(|u| u.call_id == cid)
                            .context("no recorded snapshot for that edit")?,
                        None => list
                            .len()
                            .checked_sub(1)
                            .context("there is no file edit to undo in this chat")?,
                    };
                    (idx, list[idx].clone())
                };
                let action = match entry.before {
                    Some((bytes, perms)) => {
                        if let Some(parent) = entry.path.parent() {
                            std::fs::create_dir_all(parent)?;
                        }
                        write_private(&entry.path, &bytes)?;
                        std::fs::set_permissions(&entry.path, perms)?;
                        "restored"
                    }
                    None => {
                        if entry.path.exists() {
                            std::fs::remove_file(&entry.path)?;
                        }
                        "removed"
                    }
                };
                if let Some(list) = lock(&self.undos).get_mut(id)
                    && idx < list.len()
                    && list[idx].call_id == entry.call_id
                {
                    list.remove(idx);
                }
                Ok(json!({"path": entry.path, "action": action}))
            }
            "context" => self.context_breakdown(&db, id, p).await,
            // Takes effect at the next tool call of a running reply.
            "mode" => {
                if let Some(t) = lock(&self.turns).get(id) {
                    lock(&t.scope).mode = scope(p).mode;
                }
                Ok(Value::Null)
            }
            "folder.open" => {
                let path = PathBuf::from(text_param(p, "path")?)
                    .canonicalize()
                    .context("there is no such folder")?;
                let mut opened = lock(&self.opened);
                let list = opened.entry(id.into()).or_default();
                if !list.contains(&path) {
                    list.push(path.clone());
                }
                Ok(json!(path))
            }
            "cancel" => {
                if let Some(t) = lock(&self.turns).get(id) {
                    t.cancel.cancel();
                }
                Ok(Value::Null)
            }
            "approve" => {
                let key = text_param(p, "id")?;
                let (_, tx) = lock(&self.approvals)
                    .remove(key)
                    .context("that request is gone")?;
                let _ = tx.send(Decision {
                    allow: p["allow"].as_bool().unwrap_or(false),
                    always: p["always"].as_bool().unwrap_or(false),
                    args: Some(p["args"].clone()).filter(Value::is_object),
                });
                self.emit(Event::ApprovalDone { id: key.into() });
                Ok(Value::Null)
            }
            "compact" => {
                self.idle_session(id)?;
                let cancel = self.claim(id, Scope::default())?;
                let this = self.clone();
                let id = id.to_string();
                tokio::spawn(async move {
                    let result = tokio::select! {
                        r = this.compact_now(&db, &id) => r,
                        _ = cancel.cancelled() => Err(anyhow!("stopped")),
                    };
                    this.release(&id, result.err().map(|e| format!("{e:#}")));
                });
                Ok(Value::Null)
            }
            "tools" => {
                let cfg = Config::load(&self.paths)?;
                let mcp = self.mcp(&cfg).await;
                let now = scope(p);
                let mode = now.mode;
                let skills = skills::offered(
                    &tools::scoped(&cfg, &now, &[]),
                    &self.paths,
                    now.cwd.as_deref(),
                );
                let names: Vec<Value> = tools::specs(&cfg, true, &mcp, &skills, mode)
                    .iter()
                    .map(|t| &t["function"])
                    .map(|f| json!({"name": f["name"], "about": f["description"], "permission": tools::permission(&cfg, mode, f["name"].as_str().unwrap_or(""), &Value::Null)}))
                    .collect();
                Ok(json!(names))
            }
            "export" => {
                let path = PathBuf::from(text_param(p, "path")?);
                let (format, branch) = (
                    text_param(p, "format")?.to_string(),
                    p["branch"].as_bool().unwrap_or(false),
                );
                if !matches!(format.as_str(), "age" | "json" | "markdown") {
                    bail!("unknown export format {format:?}; use age, json or markdown");
                }
                let passphrase = p["passphrase"].as_str().unwrap_or("").to_string();
                if path.exists() {
                    bail!("{} already exists", path.display());
                }
                let id = id.to_string();
                tokio::task::spawn_blocking(move || {
                    let data = {
                        let store = lock(&db);
                        if format == "markdown" {
                            let s = store.session(&id)?;
                            export::markdown(&s, &store.path(&id, s.leaf.as_deref())?).into_bytes()
                        } else {
                            export::json(&store, &id, branch)?
                        }
                    };
                    write_private(
                        &path,
                        &if format == "age" {
                            export::seal(&data, &passphrase)?
                        } else {
                            data
                        },
                    )
                })
                .await??;
                Ok(Value::Null)
            }
            "import" => {
                let data = std::fs::read(text_param(p, "path")?)?;
                let passphrase = p["passphrase"].as_str().unwrap_or("").to_string();
                let s = tokio::task::spawn_blocking(move || {
                    export::import(&lock(&db), &data, &passphrase)
                })
                .await??;
                self.changed(s)
            }
            "bench" => self.bench(p).await,
            _ => bail!("unknown method {method:?}"),
        }
    }

    async fn attach(&self, db: Db, id: &str, p: &Value) -> Result<Value> {
        let cfg = Config::load(&self.paths)?;
        let s = lock(&db).session(id)?;
        let profile = Config::profile(&self.paths, &s.profile)?;
        let room = profile.ctx.saturating_sub(s.ctx_tokens) / cfg.media.tokens_per_frame.max(1);
        let full = p["full"].as_bool().unwrap_or(false);
        let target = media::Target {
            cfg: &cfg,
            runtime: &self.paths.runtime,
            store: &db,
            session: &s.id,
            budget_px: profile.image_budget_px,
            vision: profile.vision,
            // Leave at least half of the remaining window for the conversation.
            max_frames: (room / 2).max(1),
        };
        let parts = match p["data"].as_str() {
            Some(data) => vec![
                media::image_part(
                    &target,
                    p["name"].as_str().unwrap_or("clipboard.png"),
                    &B64.decode(data)?,
                    full,
                )
                .await?,
            ],
            None => {
                let path = PathBuf::from(text_param(p, "path")?);
                let pages = p["pages"].as_str().unwrap_or("");
                if media::kind(&path) == "pdf" && pages.is_empty() {
                    let count = media::pdf_count(&path).await?;
                    if count > 20 {
                        return Ok(json!({"choose_pages": count}));
                    }
                }
                media::file_parts(&target, &path, pages, full).await?
            }
        };
        Ok(json!({"tokens": media::parts_tokens(&parts), "parts": parts}))
    }

    async fn mcp(&self, cfg: &Config) -> Arc<Mcp> {
        let (desired, mut problems) = crate::rea::effective_mcp(cfg);
        let mut slot = self.mcp.lock().await;
        if let Some((current, mcp)) = slot.as_ref()
            && *current == desired
        {
            return mcp.clone();
        }
        // Drop old servers before starting replacements.
        *slot = None;
        let mcp = Mcp::connect_servers(&desired).await;
        problems.extend(mcp.problems.iter().cloned());
        for problem in problems {
            self.emit(Event::Notice { text: problem });
        }
        let mcp = Arc::new(mcp);
        *slot = Some((desired, mcp.clone()));
        mcp
    }

    // Turns

    fn claim(&self, id: &str, scope: Scope) -> Result<CancellationToken> {
        let mut turns = lock(&self.turns);
        if turns.contains_key(id) {
            bail!("wait for the current reply, or stop it first");
        }
        lock(&self.background).cancel();
        let turn = Turn {
            scope: Arc::new(Mutex::new(scope)),
            ..Default::default()
        };
        let cancel = turn.cancel.clone();
        turns.insert(id.into(), turn);
        self.emit(Event::TurnStart { session: id.into() });
        Ok(cancel)
    }

    fn release(&self, id: &str, error: Option<String>) {
        lock(&self.turns).remove(id);
        let gone: Vec<String> = lock(&self.approvals)
            .values()
            .filter(|a| a.0.session == id)
            .map(|a| a.0.id.clone())
            .collect();
        for approval in gone {
            lock(&self.approvals).remove(&approval);
            self.emit(Event::ApprovalDone { id: approval });
        }
        *lock(&self.active) = Instant::now();
        self.emit(Event::TurnEnd {
            session: id.into(),
            error,
        });
    }

    fn spawn_claimed_turn(
        self: &Arc<Self>,
        db: Db,
        id: &str,
        cancel: CancellationToken,
        profile_override: Option<String>,
    ) -> Result<Value> {
        let (this, id) = (self.clone(), id.to_string());
        tokio::spawn(async move {
            let result = tokio::select! {
                r = this.turn(&db, &id, profile_override) => r,
                _ = cancel.cancelled() => Err(anyhow!("stopped")),
            };
            // Keep what was already written when a reply is stopped or the engine fails, unless the vault locked.
            let unlocked = lock(&this.open).is_some();
            let partial = lock(&this.turns)
                .get(&id)
                .map(|t| std::mem::take(&mut *lock(&t.partial)));
            if unlocked && let Some((reasoning, text)) = partial.filter(|p| !p.1.is_empty()) {
                let mut parts = vec![Part::Text { text }];
                if !reasoning.is_empty() {
                    parts.insert(
                        0,
                        Part::Reasoning {
                            text: reasoning,
                            secs: 0.0,
                        },
                    );
                }
                let _ = this.append(&db, &id, Role::Assistant, parts, |_| ());
            }
            let ok = result.is_ok();
            this.release(&id, result.err().map(|e| format!("{e:#}")));
            if ok && lock(&this.open).is_some() {
                let token = CancellationToken::new();
                std::mem::replace(&mut *lock(&this.background), token.clone()).cancel();
                tokio::select! {
                    r = this.after_turn(&db, &id) => if let Err(e) = r {
                        this.emit(Event::Notice { text: format!("background job: {e:#}") });
                    },
                    _ = token.cancelled() => {}
                }
            }
        });
        Ok(Value::Null)
    }

    fn append(
        &self,
        db: &Db,
        id: &str,
        role: Role,
        parts: Vec<Part>,
        set: impl FnOnce(&mut Message),
    ) -> Result<Message> {
        let store = lock(db);
        let mut m = Message::new(id, store.session(id)?.leaf, role, parts);
        set(&mut m);
        store.add_message(&m)?;
        drop(store);
        self.emit(Event::Message {
            session: id.into(),
            data: m.clone(),
        });
        Ok(m)
    }

    async fn turn(&self, db: &Db, id: &str, profile_override: Option<String>) -> Result<()> {
        let cfg = Config::load(&self.paths)?;
        let mcp = self.mcp(&cfg).await;
        let (partial, scope) = lock(&self.turns)
            .get(id)
            .map(|t| (t.partial.clone(), t.scope.clone()))
            .context("stopped")?;
        let mut rounds = 0;
        loop {
            // Each round again: the user can switch the mode or edit the chat prompt while the model works.
            let sess = lock(db).session(id)?;
            let name = profile_override
                .clone()
                .unwrap_or_else(|| sess.profile.clone());
            let profile = Config::profile(&self.paths, &name)?;
            let now = lock(&scope).clone();
            let opened = lock(&self.opened).get(id).cloned().unwrap_or_default();
            let scoped = tools::scoped(&cfg, &now, &opened);
            let skills = Arc::new(skills::offered(&scoped, &self.paths, now.cwd.as_deref()));
            let specs = tools::specs(&cfg, profile.vision, &mcp, &skills, now.mode);
            let rea = mcp
                .has_server("rea")
                .then(|| crate::rea::prompt_guidance(&cfg.rea, mcp.instructions("rea")));
            let system = context::system_prompt(
                &scoped,
                &self.paths,
                &profile,
                &sess,
                now.cwd.as_deref(),
                now.mode,
                rea.as_deref(),
            )?;
            let reply = {
                let _gpu = self.gpu.lock().await;
                let mut retried = false;
                loop {
                    let client = self.engine.ensure(&cfg, &name, &profile).await?;
                    let body = self
                        .prepare(db, id, &cfg, &profile, &client, &system, &specs)
                        .await?;
                    let mut last_metrics: Option<Instant> = None;
                    let result = client
                        .chat(body, |delta| {
                            let session = id.to_string();
                            let event = match delta {
                                Delta::Text(text) => {
                                    lock(&partial).1.push_str(&text);
                                    Event::Text { session, text }
                                }
                                Delta::Reasoning(text) => {
                                    lock(&partial).0.push_str(&text);
                                    Event::Reasoning { session, text }
                                }
                                Delta::Progress { done, total } => Event::Progress {
                                    session,
                                    done,
                                    total,
                                },
                                Delta::Metrics {
                                    tokens,
                                    tps,
                                    draft_n,
                                    draft_accepted,
                                } => {
                                    let now = Instant::now();
                                    let due = last_metrics.is_none_or(|t| {
                                        now.duration_since(t) >= Duration::from_millis(120)
                                    });
                                    if !due {
                                        return;
                                    }
                                    last_metrics = Some(now);
                                    Event::Metrics {
                                        session,
                                        tokens,
                                        tps,
                                        draft_n,
                                        draft_accepted,
                                    }
                                }
                                Delta::Tool(name) => Event::ToolName { session, name },
                            };
                            self.emit(event);
                        })
                        .await;
                    match result {
                        Ok(reply) => break reply,
                        Err(e) => {
                            tokio::time::sleep(Duration::from_millis(200)).await;
                            let silent = {
                                let p = lock(&partial);
                                p.0.is_empty() && p.1.is_empty()
                            };
                            if self.engine.check_dead().await && silent && !retried {
                                retried = true; // the engine crashed before it said anything: start it again once
                                continue;
                            }
                            return Err(e);
                        }
                    }
                }
            };
            *lock(&partial) = Default::default();
            let calls = self.save_reply(db, id, &name, &reply)?;
            if calls.is_empty() {
                if reply.text.trim().is_empty() {
                    bail!(
                        "the model sent no answer ({})",
                        if reply.finish == "length" {
                            "it ran out of room"
                        } else {
                            "empty reply"
                        }
                    );
                }
                return Ok(());
            }
            rounds += 1;
            // Yeet mode asks nothing, but an endless loop still has to end somewhere.
            if rounds >= cfg.tools.max_rounds * if now.mode == Mode::Yeet { 8 } else { 1 } {
                let question =
                    format!("The model has used tools {rounds} times in this turn. Keep going?");
                if !self
                    .ask(id, "continue", json!({}), question, &[])
                    .await?
                    .allow
                {
                    bail!("stopped after {rounds} tool rounds");
                }
                rounds = 0;
            }
            let room = profile
                .ctx
                .saturating_sub((reply.prompt_tokens + reply.output_tokens) as usize);
            let ctx = tools::Ctx {
                cfg: Arc::new(cfg.clone()),
                runtime: self.paths.runtime.clone(),
                store: db.clone(),
                session: id.into(),
                mcp: mcp.clone(),
                skills,
                budget_px: profile.image_budget_px,
                vision: profile.vision,
                max_frames: (room / cfg.media.tokens_per_frame.max(1) / 2).max(1),
                scope: now,
            };
            self.run_tools(db, &ctx, &scope, &calls).await?;
        }
    }

    fn save_reply(
        &self,
        db: &Db,
        id: &str,
        profile: &str,
        reply: &Reply,
    ) -> Result<Vec<engine::ToolCall>> {
        let mut parts = Vec::new();
        if !reply.reasoning.is_empty() {
            parts.push(Part::Reasoning {
                text: reply.reasoning.clone(),
                secs: reply.reasoning_secs,
            });
        }
        if !reply.text.is_empty() {
            parts.push(Part::Text {
                text: reply.text.clone(),
            });
        }
        for c in &reply.tools {
            parts.push(Part::ToolCall {
                id: c.id.clone(),
                name: c.name.clone(),
                args: c.args.clone(),
            });
        }
        if !parts.is_empty() {
            self.append(db, id, Role::Assistant, parts, |m| {
                m.model = profile.into();
                m.stats = Some(Stats {
                    prompt_tokens: reply.prompt_tokens,
                    output_tokens: reply.output_tokens,
                    tps: reply.tps(),
                    secs: reply.secs as f32,
                    draft_n: (reply.timings.draft_n > 0).then_some(reply.timings.draft_n),
                    draft_accepted: (reply.timings.draft_n > 0)
                        .then_some(reply.timings.draft_n_accepted),
                });
            })?;
        }
        let s = lock(db).update_session(id, |s| {
            let total = (reply.prompt_tokens + reply.output_tokens) as usize;
            if reply.prompt_tokens > 0 {
                s.ctx_tokens = total;
            }
        })?;
        self.changed(s)?;
        Ok(reply.tools.clone())
    }

    async fn ask(
        &self,
        session: &str,
        tool: &str,
        args: Value,
        preview: String,
        folders: &[PathBuf],
    ) -> Result<Decision> {
        let (tx, rx) = oneshot::channel();
        let data = Approval {
            id: new_id(),
            session: session.into(),
            tool: tool.into(),
            args,
            preview,
            folders: folders.iter().map(|f| f.display().to_string()).collect(),
        };
        lock(&self.approvals).insert(data.id.clone(), (data.clone(), tx));
        self.emit(Event::Approval { data });
        rx.await.context("stopped")
    }

    /// The call's context as it is now: the mode may have changed and folders may have been opened since the last call.
    fn current(&self, base: &tools::Ctx, scope: &Mutex<Scope>) -> tools::Ctx {
        let scope = lock(scope).clone();
        let opened = lock(&self.opened)
            .get(&base.session)
            .cloned()
            .unwrap_or_default();
        tools::Ctx {
            cfg: Arc::new(tools::scoped(&base.cfg, &scope, &opened)),
            scope,
            ..base.clone()
        }
    }

    async fn run_tools(
        &self,
        db: &Db,
        base: &tools::Ctx,
        scope: &Mutex<Scope>,
        calls: &[engine::ToolCall],
    ) -> Result<()> {
        let parsed: Vec<Result<Value, String>> = calls
            .iter()
            .map(|c| {
                match serde_json::from_str(if c.args.trim().is_empty() {
                    "{}"
                } else {
                    &c.args
                }) {
                    Ok(v @ Value::Object(_)) => Ok(v),
                    _ => Err("Error: the arguments are not a JSON object".to_string()),
                }
            })
            .collect();
        // Read-only calls next to each other run together; anything that writes, runs MCP, or asks runs alone, in order.
        let together = |ctx: &tools::Ctx, i: usize| {
            parsed[i].is_ok()
                && !calls[i].name.contains("__")
                && !["write_file", "edit_file", "shell", "notes"].contains(&calls[i].name.as_str())
                && self.allowed(ctx, &calls[i].name, parsed[i].as_ref().unwrap())
                    == Permission::Allow
        };
        let mut i = 0;
        while i < calls.len() {
            let ctx = &self.current(base, scope);
            let end = (i..calls.len())
                .find(|j| !together(ctx, *j))
                .unwrap_or(calls.len());
            if end > i {
                let outputs = join_all(
                    (i..end).map(|j| tools::run(ctx, &calls[j].name, parsed[j].as_ref().unwrap())),
                )
                .await;
                for (call, out) in calls[i..end].iter().zip(outputs) {
                    self.save_result(db, &ctx.session, call, out)?;
                }
                i = end;
                continue;
            }
            let out = match &parsed[i] {
                Ok(args) => {
                    self.run_one(ctx, &calls[i].id, &calls[i].name, args)
                        .await?
                }
                Err(e) => failed(e.clone()),
            };
            self.save_result(db, &ctx.session, &calls[i], out)?;
            i += 1;
        }
        Ok(())
    }

    /// "Always" covers a tool for this session, but only one exact command for the shell.
    fn always_key(tool: &str, args: &Value) -> String {
        if tool == "shell" {
            format!("shell {args}")
        } else {
            tool.into()
        }
    }

    fn allowed(&self, ctx: &tools::Ctx, tool: &str, args: &Value) -> Permission {
        match tools::permission(&ctx.cfg, ctx.scope.mode, tool, args) {
            Permission::Deny => Permission::Deny,
            _ if !tools::outside(&ctx.cfg, tool, args).is_empty() => Permission::Ask,
            Permission::Ask if ctx.scope.mode == Mode::Plan && tool.contains("__") => {
                Permission::Ask
            }
            Permission::Ask
                if lock(&self.always)
                    .contains(&(ctx.session.clone(), Self::always_key(tool, args))) =>
            {
                Permission::Allow
            }
            p => p,
        }
    }

    async fn run_one(
        &self,
        ctx: &tools::Ctx,
        call_id: &str,
        tool: &str,
        args: &Value,
    ) -> Result<tools::Output> {
        let mut args = args.clone();
        let mut note = String::new();
        let mut ctx = ctx.clone();
        let widen = |ctx: &mut tools::Ctx, folders: &[PathBuf]| {
            Arc::make_mut(&mut ctx.cfg)
                .tools
                .roots
                .extend(folders.iter().map(|f| f.display().to_string()));
        };
        match self.allowed(&ctx, tool, &args) {
            Permission::Deny if ctx.scope.mode == Mode::Plan => {
                return Ok(failed(format!(
                    "Error: {tool} is not available in plan mode; describe the change in your plan instead"
                )));
            }
            Permission::Deny => {
                return Ok(failed(format!("Error: the user has turned {tool} off")));
            }
            Permission::Allow => {}
            Permission::Ask => {
                let folders = tools::outside(&ctx.cfg, tool, &args);
                widen(&mut ctx, &folders);
                let preview = match tools::preview(&ctx.cfg, tool, &args) {
                    Ok(p) => p,
                    Err(e) => return Ok(failed(format!("Error: {e:#}"))),
                };
                let decision = self
                    .ask(&ctx.session, tool, args.clone(), preview, &folders)
                    .await?;
                if !decision.allow {
                    return Ok(failed("The user declined this call. Ask what they want instead of trying it again.".into()));
                }
                if let Some(edited) = decision.args.filter(|a| *a != args) {
                    note = format!("[the user changed the arguments to {edited}]\n");
                    args = edited;
                    let more = tools::outside(&ctx.cfg, tool, &args);
                    widen(&mut ctx, &more);
                }
                if decision.always && !folders.is_empty() {
                    lock(&self.opened)
                        .entry(ctx.session.clone())
                        .or_default()
                        .extend(folders);
                } else if decision.always {
                    lock(&self.always).insert((ctx.session.clone(), Self::always_key(tool, &args)));
                }
            }
        }
        let snapshot = if matches!(tool, "write_file" | "edit_file") {
            tools::target_path(&ctx.cfg, tool, &args)
                .ok()
                .and_then(|path| {
                    if !path.exists() {
                        Some((path, None))
                    } else {
                        let meta = std::fs::metadata(&path).ok()?;
                        (meta.is_file() && meta.len() <= 4 << 20).then(|| {
                            let bytes = std::fs::read(&path).ok()?;
                            Some((path, Some((bytes, meta.permissions()))))
                        })?
                    }
                })
        } else {
            None
        };
        let mut out = tools::run(&ctx, tool, &args).await;
        if out.ok
            && let Some((path, before)) = snapshot
        {
            let mut map = lock(&self.undos);
            let list = map.entry(ctx.session.clone()).or_default();
            list.push(FileUndo {
                path,
                before,
                call_id: call_id.to_string(),
            });
            if list.len() > 32 {
                let extra = list.len() - 32;
                list.drain(..extra);
            }
        }
        out.text.insert_str(0, &note);
        Ok(out)
    }

    fn save_result(
        &self,
        db: &Db,
        id: &str,
        call: &engine::ToolCall,
        out: tools::Output,
    ) -> Result<()> {
        let mut parts = vec![Part::ToolResult {
            id: call.id.clone(),
            name: call.name.clone(),
            text: out.text,
            ok: out.ok,
            handle: out.handle,
        }];
        parts.extend(out.images);
        self.append(db, id, Role::Tool, parts, |_| ())?;
        Ok(())
    }

    // Context

    async fn count(&self, db: &Db, client: &engine::Client, path: &mut [Message]) -> Result<()> {
        for m in path.iter_mut().filter(|m| m.tokens == 0) {
            let text = context::billable_text(m);
            let n = client
                .count_tokens(&text)
                .await
                .unwrap_or_else(|_| context::rough_tokens(&text));
            m.tokens = (n + context::images_cost(m)).max(1);
            lock(db).set_tokens(&m.id, m.tokens)?;
        }
        Ok(())
    }

    fn captions(db: &Db, path: &[Message]) -> HashMap<String, String> {
        let store = lock(db);
        let images = path.iter().flat_map(|m| &m.parts).filter_map(|p| {
            if let Part::Image { blob, .. } = p {
                Some(blob)
            } else {
                None
            }
        });
        images
            .filter_map(|b| Some((b.clone(), store.blob_info(b).ok()?.caption)))
            .collect()
    }

    fn view(&self, db: &Db, id: &str) -> Result<(Vec<Message>, Active, Session)> {
        let store = lock(db);
        let s = store.session(id)?;
        let path = store.path(id, s.leaf.as_deref())?;
        let a = context::active(&path, &store.compactions(id)?);
        Ok((path, a, s))
    }

    /// Build the request for the next round, compacting first if the window is filling up.
    #[allow(clippy::too_many_arguments)]
    async fn prepare(
        &self,
        db: &Db,
        id: &str,
        cfg: &Config,
        profile: &Profile,
        client: &engine::Client,
        system: &str,
        specs: &[Value],
    ) -> Result<Value> {
        let (mut path, mut a, s) = self.view(db, id)?;
        self.count(db, client, &mut path).await?;
        let fixed =
            context::rough_tokens(system) + context::rough_tokens(&json!(specs).to_string());
        let mark = |f: f64| (profile.ctx as f64 * f) as usize;
        let [_, cheap, full] = cfg.session.compact_at;
        let mut used = context::used(&path, &a, fixed);
        if s.auto_compact && used > mark(cheap) {
            let cut = context::keep_from(&path, cfg.session.keep_recent_turns, profile.ctx / 2);
            if cut > a.cut.max(a.summary.as_ref().map_or(0, |s| s.0)) {
                a = self.record(db, id, "cut", &path, cut, String::new(), used, fixed)?;
                used = context::used(&path, &a, fixed);
            }
        }
        if s.auto_compact && used > mark(full) {
            a = self
                .summarise(db, id, cfg, profile, client, &path, &a, fixed)
                .await?;
            used = context::used(&path, &a, fixed);
        }
        let room = profile.ctx.saturating_sub(used + 512);
        if room < 1024 {
            bail!(
                "this chat no longer fits the {} token window; use /compact or a new chat",
                profile.ctx
            );
        }
        let captions = Self::captions(db, &path);
        let image = |blob: &str| {
            Some(format!(
                "data:image/png;base64,{}",
                B64.encode(lock(db).blob(blob).ok()?)
            ))
        };
        let view = View {
            system,
            notes: &s.notes,
            vision: profile.vision,
            captions: &captions,
            image: &image,
        };
        let mut body = context::request(profile, &s.think, context::build(&path, &a, &view), room);
        if !specs.is_empty() {
            body["tools"] = json!(specs);
        }
        Ok(body)
    }

    #[allow(clippy::too_many_arguments)]
    fn record(
        &self,
        db: &Db,
        id: &str,
        kind: &str,
        path: &[Message],
        end: usize,
        summary: String,
        before: usize,
        fixed: usize,
    ) -> Result<Active> {
        let turns = path[..end].iter().filter(|m| m.role == Role::User).count();
        let mut c = Compaction {
            id: new_id(),
            session: id.into(),
            kind: kind.into(),
            upto: path[end - 1].id.clone(),
            summary,
            turns,
            saved: 0,
            created: now(),
        };
        let store = lock(db);
        let mut all = store.compactions(id)?;
        all.push(c.clone());
        let a = context::active(path, &all);
        c.saved = before.saturating_sub(context::used(path, &a, fixed));
        store.add_compaction(&c)?;
        drop(store);
        if kind != "draft" {
            self.emit(Event::Compacted {
                session: id.into(),
                what: kind.into(),
                turns,
                saved: c.saved,
            });
        }
        Ok(a)
    }

    /// Replace the oldest turns with a summary, using the one drafted in the background when there is one.
    #[allow(clippy::too_many_arguments)]
    async fn summarise(
        &self,
        db: &Db,
        id: &str,
        cfg: &Config,
        profile: &Profile,
        client: &engine::Client,
        path: &[Message],
        a: &Active,
        fixed: usize,
    ) -> Result<Active> {
        let before = context::used(path, a, fixed);
        let keep = context::keep_from(path, cfg.session.keep_recent_turns, profile.ctx / 2);
        if let Some((end, summary)) = a.draft.clone() {
            let now = self.record(db, id, "summary", path, end, summary, before, fixed)?;
            if context::used(path, &now, fixed)
                < (profile.ctx as f64 * cfg.session.compact_at[1]) as usize
            {
                return Ok(now);
            }
            return self
                .write_summary(db, id, "summary", profile, client, path, &now, keep, fixed)
                .await;
        }
        self.write_summary(db, id, "summary", profile, client, path, a, keep, fixed)
            .await
    }

    #[allow(clippy::too_many_arguments)]
    async fn write_summary(
        &self,
        db: &Db,
        id: &str,
        kind: &str,
        profile: &Profile,
        client: &engine::Client,
        path: &[Message],
        a: &Active,
        keep: usize,
        fixed: usize,
    ) -> Result<Active> {
        let start = a.summary.as_ref().map_or(0, |s| s.0);
        if keep <= start {
            return Ok(a.clone());
        }
        if kind == "summary" {
            self.emit(Event::Compacting { session: id.into() });
        }
        let before = context::used(path, a, fixed);
        let mut summary = a.summary.as_ref().map_or(String::new(), |s| s.1.clone());
        for piece in context::transcript(
            &path[start..keep],
            &Self::captions(db, path),
            profile.ctx / 2,
        ) {
            let earlier = if summary.is_empty() {
                String::new()
            } else {
                format!("# Earlier summary\n{summary}\n\n")
            };
            let messages = vec![
                json!({"role": "system", "content": context::SUMMARY_PROMPT}),
                json!({"role": "user", "content": format!("{earlier}# Conversation to compress\n{piece}\n\nWrite the summary now.")}),
            ];
            let reply = client
                .chat(
                    context::request(profile, "off", messages, SUMMARY_TOKENS),
                    |_| (),
                )
                .await?;
            if reply.text.trim().is_empty() {
                bail!("the summary came back empty; nothing was changed");
            }
            summary = reply.text;
        }
        self.record(db, id, kind, path, keep, summary, before, fixed)
    }

    async fn compact_now(&self, db: &Db, id: &str) -> Result<()> {
        let cfg = Config::load(&self.paths)?;
        let name = lock(db).session(id)?.profile;
        let profile = Config::profile(&self.paths, &name)?;
        let _gpu = self.gpu.lock().await;
        let client = self.engine.ensure(&cfg, &name, &profile).await?;
        let (mut path, a, _) = self.view(db, id)?;
        self.count(db, &client, &mut path).await?;
        // By hand, keep only the last two turns word for word when the chat is shorter than the usual window.
        let turns = path.iter().filter(|m| m.role == Role::User).count();
        let keep_turns = if turns > cfg.session.keep_recent_turns {
            cfg.session.keep_recent_turns
        } else {
            2
        };
        let keep = context::keep_from(&path, keep_turns, profile.ctx / 2);
        if keep <= a.summary.as_ref().map_or(0, |s| s.0) {
            bail!("there is nothing older to compact yet");
        }
        self.write_summary(db, id, "summary", &profile, &client, &path, &a, keep, 0)
            .await?;
        Ok(())
    }

    /// Title, image captions and the next summary draft, written while the user reads. A new message cancels this.
    async fn after_turn(&self, db: &Db, id: &str) -> Result<()> {
        let cfg = Config::load(&self.paths)?;
        let (mut path, a, s) = self.view(db, id)?;
        let profile = Config::profile(&self.paths, &s.profile)?;
        let _gpu = self.gpu.lock().await;
        let Some(client) = self.engine.current().await else {
            return Ok(());
        };
        let auto = path.first().and_then(|m| quick_title(&m.parts));
        let should_title =
            s.title == "New chat" || (auto.is_some() && auto.as_deref() == Some(s.title.as_str()));
        if should_title {
            let before = s.title.clone();
            let talk: String = path
                .iter()
                .filter(|m| m.role != Role::Tool)
                .take(4)
                .map(|m| context::clip(&m.text(), 1500) + "\n\n")
                .collect();
            let messages = vec![
                json!({"role": "user", "content": format!("{talk}\n---\nWrite a title of at most six words for this chat. Reply with the title only.")}),
            ];
            let reply = client
                .chat(context::request(&profile, "off", messages, 40), |_| ())
                .await?;
            let title: String = reply
                .text
                .trim()
                .lines()
                .next()
                .unwrap_or("")
                .trim_matches(['"', '*', '#', ' ', '.'])
                .chars()
                .take(60)
                .collect();
            if !title.is_empty() {
                let s = lock(db).update_session(id, |s| {
                    if s.title == before {
                        s.title = title
                    }
                })?;
                self.changed(s)?;
            }
        }
        let waiting = if profile.vision {
            lock(db).uncaptioned(id)?
        } else {
            vec![]
        };
        for info in waiting {
            let url = format!(
                "data:image/png;base64,{}",
                B64.encode(lock(db).blob(&info.id)?)
            );
            let messages = vec![
                json!({"role": "user", "content": [{"type": "image_url", "image_url": {"url": url}},
                {"type": "text", "text": "Describe this image in one line, with any important text in it."}]}),
            ];
            let reply = client
                .chat(context::request(&profile, "off", messages, 120), |_| ())
                .await?;
            let caption = match reply.text.trim() {
                "" => "no caption".to_string(),
                text => context::clip(text, 400),
            };
            lock(db).set_caption(&info.id, &caption)?;
        }
        let fixed = context::rough_tokens(&cfg.session.system_prompt) + 2000;
        self.count(db, &client, &mut path).await?;
        if s.auto_compact
            && a.draft.is_none()
            && context::used(&path, &a, fixed)
                > (profile.ctx as f64 * cfg.session.compact_at[0]) as usize
        {
            let keep = context::keep_from(&path, cfg.session.keep_recent_turns, profile.ctx / 2);
            self.write_summary(db, id, "draft", &profile, &client, &path, &a, keep, fixed)
                .await?;
        }
        Ok(())
    }

    async fn context_breakdown(&self, db: &Db, id: &str, p: &Value) -> Result<Value> {
        let cfg = Config::load(&self.paths)?;
        let (path, a, s) = if id.is_empty() {
            (vec![], Active::default(), Session::default())
        } else {
            self.view(db, id)?
        };
        let profile_name = if !id.is_empty() {
            s.profile.clone()
        } else {
            p["profile"]
                .as_str()
                .filter(|x| !x.is_empty())
                .map(str::to_string)
                .unwrap_or_else(|| {
                    Config::resolve_profile(&self.paths, &cfg.session.default_profile)
                })
        };
        let profile = Config::profile(&self.paths, &profile_name)?;
        let now = scope(p);
        let opened = if id.is_empty() {
            vec![]
        } else {
            lock(&self.opened).get(id).cloned().unwrap_or_default()
        };
        let scoped = tools::scoped(&cfg, &now, &opened);
        let (base_text, prompt_source) =
            context::active_prompt(&scoped, &profile, &s.system_prompt)?;
        let base_tokens = context::rough_tokens(&base_text);
        let global_rules = std::fs::read_to_string(self.paths.config.join("RULES.md"))
            .ok()
            .filter(|t| !t.trim().is_empty());
        let has_global_rules = global_rules.is_some();
        let rules_global_tokens = global_rules.as_deref().map_or(0, context::rough_tokens);
        let proj_rules = context::project_rules(&scoped, now.cwd.as_deref());
        let project_files: Vec<String> = proj_rules.iter().map(|(n, _)| n.clone()).collect();
        let rules_project_tokens: usize = proj_rules
            .iter()
            .map(|(_, t)| context::rough_tokens(t))
            .sum();
        let mcp = self.mcp(&cfg).await;
        let skills = skills::offered(&scoped, &self.paths, now.cwd.as_deref());
        let specs = tools::specs(&cfg, profile.vision, &mcp, &skills, now.mode);
        let tools_tokens = context::rough_tokens(&json!(specs).to_string());
        let rea = mcp
            .has_server("rea")
            .then(|| crate::rea::prompt_guidance(&cfg.rea, mcp.instructions("rea")));
        let system = context::system_prompt(
            &scoped,
            &self.paths,
            &profile,
            &s,
            now.cwd.as_deref(),
            now.mode,
            rea.as_deref(),
        )?;
        let system_tokens = context::rough_tokens(&system);
        let fixed = system_tokens + tools_tokens;
        let start = a.summary.as_ref().map_or(0, |s| s.0);
        let summary_tokens = a
            .summary
            .as_ref()
            .map_or(0, |s| context::rough_tokens(&s.1));
        let summary_turns = path[..start]
            .iter()
            .filter(|m| m.role == Role::User)
            .count();
        let pinned_tokens: usize = path[..start]
            .iter()
            .filter(|m| m.pinned)
            .map(|m| context::rough_tokens(&m.text()))
            .sum();
        let notes_tokens = context::rough_tokens(&s.notes);
        let (mut image_tokens, mut turn_tokens) = (0usize, 0usize);
        for (i, m) in path.iter().enumerate().skip(start) {
            let cut = i < a.cut;
            let full = if m.tokens > 0 {
                m.tokens
            } else {
                context::rough_tokens(&context::billable_text(m)) + context::images_cost(m)
            } + 8;
            let imgs = m
                .parts
                .iter()
                .filter(|p| matches!(p, Part::Image { .. }))
                .count();
            if cut {
                turn_tokens += match m.role {
                    Role::Tool => full.min(40 * (1 + imgs) + 8),
                    _ => (full - context::images_cost(m).min(full)) + imgs * 40,
                };
            } else {
                let ic = if profile.vision {
                    context::images_cost(m)
                } else {
                    0
                };
                image_tokens += ic;
                turn_tokens += full.saturating_sub(ic);
            }
        }
        let used = fixed
            + summary_tokens
            + pinned_tokens
            + if a.summary.is_some() { notes_tokens } else { 0 }
            + image_tokens
            + turn_tokens;
        Ok(json!({
            "profile": profile_name,
            "ctx": profile.ctx,
            "used": used,
            "base_tokens": base_tokens,
            "prompt_source": prompt_source,
            "rules_global_tokens": rules_global_tokens,
            "has_global_rules": has_global_rules,
            "rules_project_tokens": rules_project_tokens,
            "project_files": project_files,
            "system_overhead_tokens": system_tokens.saturating_sub(base_tokens + rules_global_tokens + rules_project_tokens),
            "tools_tokens": tools_tokens,
            "tools_count": specs.len(),
            "summary_tokens": summary_tokens,
            "summary_turns": summary_turns,
            "pinned_tokens": pinned_tokens,
            "notes_tokens": notes_tokens,
            "image_tokens": image_tokens,
            "turn_tokens": turn_tokens,
            "messages_active": path.len().saturating_sub(start),
            "messages_cut": a.cut.saturating_sub(start),
            "compact_at": cfg.session.compact_at,
        }))
    }

    /// Fill the window with a synthetic prompt and time the engine. Nothing is stored.
    async fn bench(&self, p: &Value) -> Result<Value> {
        let cfg = Config::load(&self.paths)?;
        let name = p["profile"]
            .as_str()
            .filter(|x| !x.is_empty())
            .map(str::to_string)
            .unwrap_or_else(|| Config::resolve_profile(&self.paths, &cfg.session.default_profile));
        let profile = Config::profile(&self.paths, &name)?;
        let want = p["tokens"].as_u64().unwrap_or(profile.ctx as u64) as usize;
        let _gpu = self.gpu.lock().await;
        let client = self.engine.ensure(&cfg, &name, &profile).await?;
        let line = |i: usize| {
            format!(
                "Entry {i}: the {} of shelf {} holds item {}.\n",
                ["left", "middle", "right"][i % 3],
                i % 97,
                i * 7919 % 10007
            )
        };
        let sample: String = (0..200).map(line).collect();
        let per_line = client.count_tokens(&sample).await? as f64 / 200.0;
        let lines = (want.saturating_sub(1024) as f64 / per_line) as usize;
        let text: String = (0..lines.max(1)).map(line).collect();
        let messages = vec![
            json!({"role": "user", "content": format!("{text}\nWrite a short story about this warehouse.")}),
        ];
        let peak = Arc::new(Mutex::new(0));
        let seen = peak.clone();
        let watch = tokio::spawn(async move {
            loop {
                if let Some((used, _)) = crate::setup::vram().await {
                    let mut p = lock(&seen);
                    *p = used.max(*p);
                }
                tokio::time::sleep(Duration::from_millis(500)).await;
            }
        });
        let reply = client
            .chat(context::request(&profile, "off", messages, 512), |_| ())
            .await;
        watch.abort();
        let reply = reply?;
        let vram = *lock(&peak);
        Ok(
            json!({"prompt_tokens": reply.prompt_tokens, "prefill_tps": reply.prompt_tokens as f64 / reply.prefill_secs.max(0.001),
            "decode_tps": reply.tps(), "vram_peak_mib": vram}),
        )
    }
}

fn quick_title(parts: &[Part]) -> Option<String> {
    let raw = parts
        .iter()
        .find_map(|p| match p {
            Part::Text { text } => text.lines().map(str::trim).find(|l| !l.is_empty()),
            _ => None,
        })
        .or_else(|| {
            parts.iter().find_map(|p| match p {
                Part::Document { name, .. } | Part::Image { name, .. } => Some(name.as_str()),
                _ => None,
            })
        })?;
    let trimmed = raw.trim_matches(|c: char| c.is_whitespace() || "#*>-`\"'".contains(c));
    let collapsed = trimmed.split_whitespace().collect::<Vec<_>>().join(" ");
    if collapsed.is_empty() {
        return None;
    }
    if collapsed.chars().count() > 48 {
        Some(format!(
            "{}…",
            collapsed.chars().take(47).collect::<String>()
        ))
    } else {
        Some(collapsed)
    }
}

fn scope(p: &Value) -> Scope {
    serde_json::from_value(p["scope"].clone()).unwrap_or_default()
}

fn failed(text: String) -> tools::Output {
    tools::Output {
        text,
        ok: false,
        handle: None,
        images: vec![],
    }
}
