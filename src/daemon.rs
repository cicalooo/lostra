//! lostrad: the one process that holds keys, writes the store, starts engines and runs tools.
use crate::config::{Config, Paths, Permission, Profile, private_dir, write_private};
use crate::context::{self, Active, SUMMARY_TOKENS, View};
use crate::engine::{self, Delta, Reply, Supervisor};
use crate::mcp::Mcp;
use crate::proto::{self, Approval, Event};
use crate::store::{Compaction, Message, Part, Role, Session, Stats, Store, new_id, now};
use crate::vault::{Cost, Key, Vault};
use crate::{export, media, tools};
use anyhow::{Context, Result, anyhow, bail};
use base64::{Engine as _, prelude::BASE64_STANDARD as B64};
use futures_util::future::join_all;
use serde_json::{Value, json};
use std::collections::{HashMap, HashSet};
use std::os::fd::FromRawFd;
use std::path::PathBuf;
use std::sync::{Arc, Mutex, MutexGuard};
use std::time::{Duration, Instant};
use tokio::net::{UnixListener, UnixStream};
use tokio::sync::{OnceCell, broadcast, mpsc, oneshot};
use tokio_util::sync::CancellationToken;

type Db = Arc<Mutex<Store>>;

struct Decision {
    allow: bool,
    always: bool,
    args: Option<Value>,
}

#[derive(Default)]
struct Turn {
    cancel: CancellationToken,
    partial: Arc<Mutex<(String, String)>>,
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
    background: Mutex<CancellationToken>,
    mcp: OnceCell<Arc<Mcp>>,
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
    guard.try_lock().map_err(|_| anyhow!("lostrad is already running"))?;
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
        background: Mutex::default(),
        mcp: OnceCell::new(),
        active: Mutex::new(Instant::now()),
        unlocking: Default::default(),
    });
    let idle = daemon.clone();
    tokio::spawn(async move {
        loop {
            tokio::time::sleep(Duration::from_secs(20)).await;
            let minutes = Config::load(&idle.paths).map_or(30, |c| c.security.idle_lock_minutes);
            let quiet = lock(&idle.active).elapsed() > Duration::from_secs(minutes * 60);
            // A turn that only waits for an answer must not keep the keys in memory for ever.
            let waiting: HashSet<String> = lock(&idle.approvals).values().map(|a| a.0.session.clone()).collect();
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
                let (stream, _) = accepted?;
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
        while let Ok(Some(v)) = proto::read(&mut read).await {
            let (this, out) = (self.clone(), out.clone());
            tokio::spawn(async move {
                let method = v["method"].as_str().unwrap_or("").to_string();
                let result = this.handle(&method, &v["params"]).await;
                let _ = out.send(proto::response(&v["id"], result));
            });
        }
        drop(out);
        writer.abort();
    }

    fn emit(&self, e: Event) {
        let _ = self.events.send(e);
    }

    fn db(&self) -> Result<Db> {
        lock(&self.open).as_ref().map(|o| o.1.clone()).context("locked")
    }

    fn lock_now(&self) {
        lock(&self.background).cancel();
        for turn in lock(&self.turns).values() {
            turn.cancel.cancel();
        }
        lock(&self.approvals).clear();
        lock(&self.always).clear();
        // Running tasks drop their own handle to the store as they stop.
        if lock(&self.open).take().is_some() {
            self.emit(Event::Locked);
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
                return Ok(json!({"version": env!("CARGO_PKG_VERSION"), "vault": vault.exists(), "unlocked": unlocked,
                    "engine": self.engine.state(), "busy": lock(&self.turns).keys().collect::<Vec<_>>()}));
            }
            "vault.create" => {
                let _one = self.unlocking.lock().await;
                let passphrase = text_param(p, "passphrase")?.to_string();
                if self.paths.data.join("store.db").exists() {
                    bail!("a store exists without its vault file; restore vault.toml from a backup instead of making a new one");
                }
                private_dir(&self.paths.data)?;
                let light = cfg!(debug_assertions); // argon2 is far too slow to tune in a debug build
                let (key, code) = tokio::task::spawn_blocking(move || {
                    vault.create(&passphrase, if light { Cost { m_kib: 1024, passes: 1 } } else { Cost::tuned()? })
                })
                .await??;
                self.opened(key)?;
                return Ok(json!({"recovery": code}));
            }
            "unlock" => {
                let _one = self.unlocking.lock().await;
                if lock(&self.open).is_some() {
                    return Ok(Value::Null);
                }
                let secret = p["passphrase"].as_str().map(str::to_string);
                let keyring = Config::load(&self.paths)?.security.unlock.iter().any(|u| u == "keyring");
                let key = tokio::task::spawn_blocking(move || match secret {
                    Some(s) => vault.unlock(&s),
                    None if keyring => vault.unlock_keyring(),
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
            "engine.stop" => {
                self.engine.stop().await;
                return Ok(Value::Null);
            }
            _ => {}
        }
        let db = self.db()?;
        let id = p["session"].as_str().unwrap_or("");
        match method {
            "vault.passphrase" => {
                let new = text_param(p, "new")?.to_string();
                let old = text_param(p, "old")?.to_string();
                tokio::task::spawn_blocking(move || vault.change_passphrase(&vault.unlock(&old)?, &new, Cost::tuned()?)).await??;
                Ok(Value::Null)
            }
            "vault.keyring" => {
                vault.add_keyring(&lock(&self.open).as_ref().context("locked")?.0)?;
                Ok(Value::Null)
            }
            "sessions" => Ok(json!(lock(&db).sessions()?)),
            "session.create" => {
                let cfg = Config::load(&self.paths)?;
                let profile = p["profile"].as_str().unwrap_or(&cfg.session.default_profile);
                Config::profile(&self.paths, profile)?;
                let s = lock(&db).create_session(profile, "high", cfg.session.auto_compact)?;
                self.changed(s)
            }
            "session.get" => {
                let store = lock(&db);
                let s = store.session(id)?;
                let path = store.path(id, s.leaf.as_deref())?;
                let tree = store.tree(id)?;
                let mut siblings = serde_json::Map::new();
                for m in path.iter().filter(|m| m.role != Role::Tool) {
                    let same: Vec<&Message> = tree.iter().filter(|o| o.parent == m.parent && o.role == m.role).collect();
                    if same.len() > 1 {
                        let at = same.iter().position(|o| o.id == m.id).unwrap_or(0);
                        siblings.insert(m.id.clone(), json!([at + 1, same.len()]));
                    }
                }
                let turns = lock(&self.turns);
                let partial = turns.get(id).map(|t| lock(&t.partial).clone());
                let approvals: Vec<Approval> = lock(&self.approvals).values().map(|a| a.0.clone()).filter(|a| a.session == id).collect();
                Ok(json!({"session": s, "messages": path, "siblings": siblings, "compactions": store.compactions(id)?,
                    "busy": turns.contains_key(id), "partial": partial, "approvals": approvals}))
            }
            "session.tree" => Ok(json!(lock(&db).tree(id)?)),
            "session.update" => {
                let (title, profile, think) = (p["title"].as_str(), p["profile"].as_str(), p["think"].as_str());
                if let Some(profile) = profile {
                    Config::profile(&self.paths, profile)?;
                }
                if think.is_some_and(|t| !["high", "low", "off"].contains(&t)) {
                    bail!("thinking is high, low or off");
                }
                let tags = p["tags"].as_array().map(|t| t.iter().filter_map(|t| t.as_str().map(str::to_string)).collect::<Vec<_>>());
                let s = lock(&db).update_session(id, |s| {
                    let set = |slot: &mut String, v: Option<&str>| v.map(|v| *slot = v.to_string());
                    set(&mut s.title, title);
                    set(&mut s.profile, profile);
                    set(&mut s.think, think);
                    s.tags = tags.unwrap_or(std::mem::take(&mut s.tags));
                    s.pinned = p["pinned"].as_bool().unwrap_or(s.pinned);
                    s.archived = p["archived"].as_bool().unwrap_or(s.archived);
                    s.auto_compact = p["auto_compact"].as_bool().unwrap_or(s.auto_compact);
                })?;
                self.changed(s)
            }
            "session.draft" => {
                lock(&db).update_session(id, |s| s.draft = p["text"].as_str().unwrap_or("").into())?;
                Ok(Value::Null)
            }
            "session.delete" => {
                self.idle_session(id)?;
                lock(&self.background).cancel();
                lock(&db).delete_session(id)?;
                self.emit(Event::Deleted { session: id.into() });
                Ok(Value::Null)
            }
            "session.goto" => {
                self.idle_session(id)?;
                let store = lock(&db);
                let leaf = store.newest_leaf(id, text_param(p, "message")?)?;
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
                let same: Vec<Message> = store.tree(id)?.into_iter().filter(|o| o.parent == m.parent && o.role == m.role).collect();
                let at = same.iter().position(|o| o.id == m.id).context("no such message")? as i64;
                let to = (at + p["step"].as_i64().unwrap_or(1)).clamp(0, same.len() as i64 - 1) as usize;
                let leaf = store.newest_leaf(id, &same[to].id)?;
                self.changed(store.update_session(id, |s| s.leaf = Some(leaf))?)
            }
            "message.pin" => {
                lock(&db).set_pinned(text_param(p, "message")?, p["pinned"].as_bool().unwrap_or(true))?;
                Ok(Value::Null)
            }
            "search" => Ok(json!(lock(&db).search(text_param(p, "query")?, None, 40)?)),
            "blob" => Ok(json!(B64.encode(lock(&db).blob(text_param(p, "id")?)?))),
            "attach" => self.attach(db, id, p).await,
            "send" => {
                let mut parts: Vec<Part> = serde_json::from_value(p["parts"].clone()).unwrap_or_default();
                if let Some(text) = p["text"].as_str().filter(|t| !t.trim().is_empty()) {
                    parts.push(Part::Text { text: text.into() });
                }
                if parts.is_empty() {
                    bail!("the message is empty");
                }
                self.idle_session(id)?;
                let m = {
                    let store = lock(&db);
                    let parent = match p["edit"].as_str() {
                        Some(old) => store.message(old)?.parent,
                        None => store.session(id)?.leaf,
                    };
                    let m = Message::new(id, parent, Role::User, parts);
                    store.add_message(&m)?;
                    self.changed(store.update_session(id, |s| s.draft.clear())?)?;
                    m
                };
                self.emit(Event::Message { session: id.into(), data: m });
                self.start_turn(db, id)
            }
            "regenerate" => {
                self.idle_session(id)?;
                {
                    let store = lock(&db);
                    let mut m = store.message(text_param(p, "message")?)?;
                    while m.role != Role::User {
                        m = store.message(m.parent.as_deref().context("no request before this reply")?)?;
                    }
                    self.changed(store.update_session(id, |s| s.leaf = Some(m.id))?)?;
                }
                self.start_turn(db, id)
            }
            "cancel" => {
                if let Some(t) = lock(&self.turns).get(id) {
                    t.cancel.cancel();
                }
                Ok(Value::Null)
            }
            "approve" => {
                let key = text_param(p, "id")?;
                let (_, tx) = lock(&self.approvals).remove(key).context("that request is gone")?;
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
                let cancel = self.claim(id)?;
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
                let names: Vec<Value> = tools::specs(&cfg, true, &mcp)
                    .iter()
                    .map(|t| &t["function"])
                    .map(|f| json!({"name": f["name"], "about": f["description"], "permission": tools::permission(&cfg, f["name"].as_str().unwrap_or(""))}))
                    .collect();
                Ok(json!(names))
            }
            "export" => {
                let path = PathBuf::from(text_param(p, "path")?);
                let (format, branch) = (text_param(p, "format")?.to_string(), p["branch"].as_bool().unwrap_or(false));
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
                    write_private(&path, &if format == "age" { export::seal(&data, &passphrase)? } else { data })
                })
                .await??;
                Ok(Value::Null)
            }
            "import" => {
                let data = std::fs::read(text_param(p, "path")?)?;
                let passphrase = p["passphrase"].as_str().unwrap_or("").to_string();
                let s = tokio::task::spawn_blocking(move || export::import(&lock(&db), &data, &passphrase)).await??;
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
        let runtime = self.paths.runtime.clone();
        let p = p.clone();
        tokio::task::spawn_blocking(move || {
            let full = p["full"].as_bool().unwrap_or(false);
            let target = media::Target {
                cfg: &cfg,
                runtime: &runtime,
                store: &db,
                session: &s.id,
                budget_px: profile.image_budget_px,
                vision: profile.vision,
                // Leave at least half of the remaining window for the conversation.
                max_frames: (room / 2).max(1),
            };
            let parts = match p["data"].as_str() {
                Some(data) => vec![media::image_part(&target, p["name"].as_str().unwrap_or("clipboard.png"), &B64.decode(data)?, full)?],
                None => {
                    let path = PathBuf::from(text_param(&p, "path")?);
                    let pages = p["pages"].as_str().unwrap_or("");
                    if media::kind(&path) == "pdf" && pages.is_empty() {
                        let count = media::pdf_count(&path)?;
                        if count > 20 {
                            return Ok(json!({"choose_pages": count}));
                        }
                    }
                    media::file_parts(&target, &path, pages, full)?
                }
            };
            Ok(json!({"tokens": media::parts_tokens(&parts), "parts": parts}))
        })
        .await?
    }

    async fn mcp(&self, cfg: &Config) -> Arc<Mcp> {
        self.mcp
            .get_or_init(|| async {
                let mcp = Mcp::connect(cfg).await;
                for problem in &mcp.problems {
                    self.emit(Event::Notice { text: problem.clone() });
                }
                Arc::new(mcp)
            })
            .await
            .clone()
    }

    // Turns

    fn claim(&self, id: &str) -> Result<CancellationToken> {
        let mut turns = lock(&self.turns);
        if turns.contains_key(id) {
            bail!("wait for the current reply, or stop it first");
        }
        lock(&self.background).cancel();
        let turn = Turn::default();
        let cancel = turn.cancel.clone();
        turns.insert(id.into(), turn);
        self.emit(Event::TurnStart { session: id.into() });
        Ok(cancel)
    }

    fn release(&self, id: &str, error: Option<String>) {
        lock(&self.turns).remove(id);
        let gone: Vec<String> = lock(&self.approvals).values().filter(|a| a.0.session == id).map(|a| a.0.id.clone()).collect();
        for approval in gone {
            lock(&self.approvals).remove(&approval);
            self.emit(Event::ApprovalDone { id: approval });
        }
        *lock(&self.active) = Instant::now();
        self.emit(Event::TurnEnd { session: id.into(), error });
    }

    fn start_turn(self: &Arc<Self>, db: Db, id: &str) -> Result<Value> {
        let cancel = self.claim(id)?;
        let (this, id) = (self.clone(), id.to_string());
        tokio::spawn(async move {
            let result = tokio::select! {
                r = this.turn(&db, &id) => r,
                _ = cancel.cancelled() => Err(anyhow!("stopped")),
            };
            // Keep what was already written when a reply is stopped or the engine fails.
            let partial = lock(&this.turns).get(&id).map(|t| std::mem::take(&mut *lock(&t.partial)));
            if let Some((reasoning, text)) = partial.filter(|p| !p.1.is_empty()) {
                let mut parts = vec![Part::Text { text }];
                if !reasoning.is_empty() {
                    parts.insert(0, Part::Reasoning { text: reasoning, secs: 0.0 });
                }
                let _ = this.append(&db, &id, Role::Assistant, parts, |_| ());
            }
            let ok = result.is_ok();
            this.release(&id, result.err().map(|e| format!("{e:#}")));
            if ok {
                let token = CancellationToken::new();
                *lock(&this.background) = token.clone();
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

    fn append(&self, db: &Db, id: &str, role: Role, parts: Vec<Part>, set: impl FnOnce(&mut Message)) -> Result<Message> {
        let store = lock(db);
        let mut m = Message::new(id, store.session(id)?.leaf, role, parts);
        set(&mut m);
        store.add_message(&m)?;
        drop(store);
        self.emit(Event::Message { session: id.into(), data: m.clone() });
        Ok(m)
    }

    async fn turn(&self, db: &Db, id: &str) -> Result<()> {
        let cfg = Arc::new(Config::load(&self.paths)?);
        let name = lock(db).session(id)?.profile;
        let profile = Config::profile(&self.paths, &name)?;
        let mcp = self.mcp(&cfg).await;
        let specs = tools::specs(&cfg, profile.vision, &mcp);
        let system = context::system_prompt(&cfg, &self.paths);
        let partial = lock(&self.turns).get(id).context("stopped")?.partial.clone();
        let mut rounds = 0;
        loop {
            let reply = {
                let _gpu = self.gpu.lock().await;
                let mut retried = false;
                loop {
                    let client = self.engine.ensure(&cfg, &name, &profile).await?;
                    let body = self.prepare(db, id, &cfg, &profile, &client, &system, &specs).await?;
                    let result = client
                        .chat(body, |delta| {
                            let session = id.to_string();
                            self.emit(match delta {
                                Delta::Text(text) => {
                                    lock(&partial).1.push_str(&text);
                                    Event::Text { session, text }
                                }
                                Delta::Reasoning(text) => {
                                    lock(&partial).0.push_str(&text);
                                    Event::Reasoning { session, text }
                                }
                                Delta::Progress { done, total } => Event::Progress { session, done, total },
                                Delta::Tool(name) => Event::ToolName { session, name },
                            });
                        })
                        .await;
                    match result {
                        Ok(reply) => break reply,
                        Err(e) => {
                            tokio::time::sleep(Duration::from_millis(200)).await;
                            let silent = { let p = lock(&partial); p.0.is_empty() && p.1.is_empty() };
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
                    bail!("the model sent no answer ({})", if reply.finish == "length" { "it ran out of room" } else { "empty reply" });
                }
                return Ok(());
            }
            rounds += 1;
            if rounds >= cfg.tools.max_rounds {
                let question = format!("The model has used tools {rounds} times in this turn. Keep going?");
                if !self.ask(id, "continue", json!({}), question).await?.allow {
                    bail!("stopped after {rounds} tool rounds");
                }
                rounds = 0;
            }
            let room = profile.ctx.saturating_sub((reply.prompt_tokens + reply.output_tokens) as usize);
            let ctx = tools::Ctx {
                cfg: cfg.clone(),
                runtime: self.paths.runtime.clone(),
                store: db.clone(),
                session: id.into(),
                mcp: mcp.clone(),
                budget_px: profile.image_budget_px,
                vision: profile.vision,
                max_frames: (room / cfg.media.tokens_per_frame.max(1) / 2).max(1),
            };
            self.run_tools(db, &ctx, &calls).await?;
        }
    }

    fn save_reply(&self, db: &Db, id: &str, profile: &str, reply: &Reply) -> Result<Vec<engine::ToolCall>> {
        let mut parts = Vec::new();
        if !reply.reasoning.is_empty() {
            parts.push(Part::Reasoning { text: reply.reasoning.clone(), secs: reply.reasoning_secs });
        }
        if !reply.text.is_empty() {
            parts.push(Part::Text { text: reply.text.clone() });
        }
        for c in &reply.tools {
            parts.push(Part::ToolCall { id: c.id.clone(), name: c.name.clone(), args: c.args.clone() });
        }
        if !parts.is_empty() {
            self.append(db, id, Role::Assistant, parts, |m| {
                m.model = profile.into();
                m.stats = Some(Stats {
                    prompt_tokens: reply.prompt_tokens,
                    output_tokens: reply.output_tokens,
                    tps: reply.tps(),
                    secs: reply.secs as f32,
                });
            })?;
        }
        let s = lock(db).update_session(id, |s| s.ctx_tokens = (reply.prompt_tokens + reply.output_tokens) as usize)?;
        self.changed(s)?;
        Ok(reply.tools.clone())
    }

    async fn ask(&self, session: &str, tool: &str, args: Value, preview: String) -> Result<Decision> {
        let (tx, rx) = oneshot::channel();
        let data = Approval { id: new_id(), session: session.into(), tool: tool.into(), args, preview };
        lock(&self.approvals).insert(data.id.clone(), (data.clone(), tx));
        self.emit(Event::Approval { data });
        rx.await.context("stopped")
    }

    async fn run_tools(&self, db: &Db, ctx: &tools::Ctx, calls: &[engine::ToolCall]) -> Result<()> {
        let parsed: Vec<Result<Value, String>> = calls
            .iter()
            .map(|c| match serde_json::from_str(if c.args.trim().is_empty() { "{}" } else { &c.args }) {
                Ok(v @ Value::Object(_)) => Ok(v),
                _ => Err("Error: the arguments are not a JSON object".to_string()),
            })
            .collect();
        // Read-only calls next to each other run together; anything that writes or asks runs alone, in order.
        let together = |i: usize| {
            parsed[i].is_ok()
                && !["write_file", "edit_file", "shell", "notes"].contains(&calls[i].name.as_str())
                && self.allowed(ctx, &calls[i].name, parsed[i].as_ref().unwrap()) == Permission::Allow
        };
        let mut i = 0;
        while i < calls.len() {
            let end = (i..calls.len()).find(|j| !together(*j)).unwrap_or(calls.len());
            if end > i {
                let outputs = join_all((i..end).map(|j| tools::run(ctx, &calls[j].name, parsed[j].as_ref().unwrap()))).await;
                for (call, out) in calls[i..end].iter().zip(outputs) {
                    self.save_result(db, &ctx.session, call, out)?;
                }
                i = end;
                continue;
            }
            let out = match &parsed[i] {
                Ok(args) => self.run_one(ctx, &calls[i].name, args).await?,
                Err(e) => failed(e.clone()),
            };
            self.save_result(db, &ctx.session, &calls[i], out)?;
            i += 1;
        }
        Ok(())
    }

    /// "Always" covers a tool for this session, but only one exact command for the shell.
    fn always_key(tool: &str, args: &Value) -> String {
        if tool == "shell" { format!("shell {args}") } else { tool.into() }
    }

    fn allowed(&self, ctx: &tools::Ctx, tool: &str, args: &Value) -> Permission {
        match tools::permission(&ctx.cfg, tool) {
            Permission::Ask if lock(&self.always).contains(&(ctx.session.clone(), Self::always_key(tool, args))) => Permission::Allow,
            p => p,
        }
    }

    async fn run_one(&self, ctx: &tools::Ctx, tool: &str, args: &Value) -> Result<tools::Output> {
        let mut args = args.clone();
        let mut note = String::new();
        match self.allowed(ctx, tool, &args) {
            Permission::Deny => return Ok(failed(format!("Error: the user has turned {tool} off"))),
            Permission::Allow => {}
            Permission::Ask => {
                let preview = match tools::preview(&ctx.cfg, tool, &args) {
                    Ok(p) => p,
                    Err(e) => return Ok(failed(format!("Error: {e:#}"))),
                };
                let decision = self.ask(&ctx.session, tool, args.clone(), preview).await?;
                if !decision.allow {
                    return Ok(failed("The user declined this call. Ask what they want instead of trying it again.".into()));
                }
                if let Some(edited) = decision.args.filter(|a| *a != args) {
                    note = format!("[the user changed the arguments to {edited}]\n");
                    args = edited;
                }
                if decision.always {
                    lock(&self.always).insert((ctx.session.clone(), Self::always_key(tool, &args)));
                }
            }
        }
        let mut out = tools::run(ctx, tool, &args).await;
        out.text.insert_str(0, &note);
        Ok(out)
    }

    fn save_result(&self, db: &Db, id: &str, call: &engine::ToolCall, out: tools::Output) -> Result<()> {
        let mut parts =
            vec![Part::ToolResult { id: call.id.clone(), name: call.name.clone(), text: out.text, ok: out.ok, handle: out.handle }];
        parts.extend(out.images);
        self.append(db, id, Role::Tool, parts, |_| ())?;
        Ok(())
    }

    // Context

    async fn count(&self, db: &Db, client: &engine::Client, path: &mut [Message]) -> Result<()> {
        for m in path.iter_mut().filter(|m| m.tokens == 0) {
            let text = context::billable_text(m);
            let n = client.count_tokens(&text).await.unwrap_or_else(|_| context::rough_tokens(&text));
            m.tokens = (n + context::images_cost(m)).max(1);
            lock(db).set_tokens(&m.id, m.tokens)?;
        }
        Ok(())
    }

    fn captions(db: &Db, path: &[Message]) -> HashMap<String, String> {
        let store = lock(db);
        let images = path.iter().flat_map(|m| &m.parts).filter_map(|p| if let Part::Image { blob, .. } = p { Some(blob) } else { None });
        images.filter_map(|b| Some((b.clone(), store.blob_info(b).ok()?.caption))).collect()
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
        &self, db: &Db, id: &str, cfg: &Config, profile: &Profile, client: &engine::Client, system: &str, specs: &[Value],
    ) -> Result<Value> {
        let (mut path, mut a, s) = self.view(db, id)?;
        self.count(db, client, &mut path).await?;
        let fixed = context::rough_tokens(system) + context::rough_tokens(&json!(specs).to_string());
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
            a = self.summarise(db, id, cfg, profile, client, &path, &a, fixed).await?;
            used = context::used(&path, &a, fixed);
        }
        let room = profile.ctx.saturating_sub(used + 512);
        if room < 1024 {
            bail!("this chat no longer fits the {} token window; use /compact or a new chat", profile.ctx);
        }
        let captions = Self::captions(db, &path);
        let image = |blob: &str| Some(format!("data:image/png;base64,{}", B64.encode(lock(db).blob(blob).ok()?)));
        let view = View { system, notes: &s.notes, vision: profile.vision, captions: &captions, image: &image };
        let mut body = context::request(profile, &s.think, context::build(&path, &a, &view), room);
        if !specs.is_empty() {
            body["tools"] = json!(specs);
        }
        Ok(body)
    }

    #[allow(clippy::too_many_arguments)]
    fn record(&self, db: &Db, id: &str, kind: &str, path: &[Message], end: usize, summary: String, before: usize, fixed: usize) -> Result<Active> {
        let turns = path[..end].iter().filter(|m| m.role == Role::User).count();
        let mut c = Compaction {
            id: new_id(), session: id.into(), kind: kind.into(), upto: path[end - 1].id.clone(), summary, turns, saved: 0, created: now(),
        };
        let store = lock(db);
        let mut all = store.compactions(id)?;
        all.push(c.clone());
        let a = context::active(path, &all);
        c.saved = before.saturating_sub(context::used(path, &a, fixed));
        store.add_compaction(&c)?;
        drop(store);
        if kind != "draft" {
            self.emit(Event::Compacted { session: id.into(), what: kind.into(), turns, saved: c.saved });
        }
        Ok(a)
    }

    /// Replace the oldest turns with a summary, using the one drafted in the background when there is one.
    #[allow(clippy::too_many_arguments)]
    async fn summarise(
        &self, db: &Db, id: &str, cfg: &Config, profile: &Profile, client: &engine::Client, path: &[Message], a: &Active, fixed: usize,
    ) -> Result<Active> {
        let before = context::used(path, a, fixed);
        let keep = context::keep_from(path, cfg.session.keep_recent_turns, profile.ctx / 2);
        if let Some((end, summary)) = a.draft.clone() {
            let now = self.record(db, id, "summary", path, end, summary, before, fixed)?;
            if context::used(path, &now, fixed) < (profile.ctx as f64 * cfg.session.compact_at[1]) as usize {
                return Ok(now);
            }
            return self.write_summary(db, id, "summary", profile, client, path, &now, keep, fixed).await;
        }
        self.write_summary(db, id, "summary", profile, client, path, a, keep, fixed).await
    }

    #[allow(clippy::too_many_arguments)]
    async fn write_summary(
        &self, db: &Db, id: &str, kind: &str, profile: &Profile, client: &engine::Client, path: &[Message], a: &Active, keep: usize, fixed: usize,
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
        for piece in context::transcript(&path[start..keep], &Self::captions(db, path), profile.ctx / 2) {
            let earlier = if summary.is_empty() { String::new() } else { format!("# Earlier summary\n{summary}\n\n") };
            let messages = vec![
                json!({"role": "system", "content": context::SUMMARY_PROMPT}),
                json!({"role": "user", "content": format!("{earlier}# Conversation to compress\n{piece}\n\nWrite the summary now.")}),
            ];
            let reply = client.chat(context::request(profile, "off", messages, SUMMARY_TOKENS), |_| ()).await?;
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
        let keep_turns = if turns > cfg.session.keep_recent_turns { cfg.session.keep_recent_turns } else { 2 };
        let keep = context::keep_from(&path, keep_turns, profile.ctx / 2);
        if keep <= a.summary.as_ref().map_or(0, |s| s.0) {
            bail!("there is nothing older to compact yet");
        }
        self.write_summary(db, id, "summary", &profile, &client, &path, &a, keep, 0).await?;
        Ok(())
    }

    /// Title, image captions and the next summary draft, written while the user reads. A new message cancels this.
    async fn after_turn(&self, db: &Db, id: &str) -> Result<()> {
        let cfg = Config::load(&self.paths)?;
        let (mut path, a, s) = self.view(db, id)?;
        let profile = Config::profile(&self.paths, &s.profile)?;
        let _gpu = self.gpu.lock().await;
        let Some(client) = self.engine.current().await else { return Ok(()) };
        if s.title == "New chat" {
            let talk: String = path.iter().filter(|m| m.role != Role::Tool).take(4).map(|m| context::clip(&m.text(), 1500) + "\n\n").collect();
            let messages = vec![json!({"role": "user", "content": format!("{talk}\n---\nWrite a title of at most six words for this chat. Reply with the title only.")})];
            let reply = client.chat(context::request(&profile, "off", messages, 40), |_| ()).await?;
            let title: String = reply.text.trim().lines().next().unwrap_or("").trim_matches(['"', '*', '#', ' ', '.']).chars().take(60).collect();
            if !title.is_empty() {
                let s = lock(db).update_session(id, |s| if s.title == "New chat" { s.title = title })?;
                self.changed(s)?;
            }
        }
        let waiting = if profile.vision { lock(db).uncaptioned(id)? } else { vec![] };
        for info in waiting {
            let url = format!("data:image/png;base64,{}", B64.encode(lock(db).blob(&info.id)?));
            let messages = vec![json!({"role": "user", "content": [{"type": "image_url", "image_url": {"url": url}},
                {"type": "text", "text": "Describe this image in one line, with any important text in it."}]})];
            let reply = client.chat(context::request(&profile, "off", messages, 120), |_| ()).await?;
            lock(db).set_caption(&info.id, &context::clip(reply.text.trim(), 400))?;
        }
        let fixed = context::rough_tokens(&cfg.session.system_prompt) + 2000;
        self.count(db, &client, &mut path).await?;
        if s.auto_compact && a.draft.is_none() && context::used(&path, &a, fixed) > (profile.ctx as f64 * cfg.session.compact_at[0]) as usize {
            let keep = context::keep_from(&path, cfg.session.keep_recent_turns, profile.ctx / 2);
            self.write_summary(db, id, "draft", &profile, &client, &path, &a, keep, fixed).await?;
        }
        Ok(())
    }

    /// Fill the window with a synthetic prompt and time the engine. Nothing is stored.
    async fn bench(&self, p: &Value) -> Result<Value> {
        let cfg = Config::load(&self.paths)?;
        let name = p["profile"].as_str().unwrap_or(&cfg.session.default_profile).to_string();
        let profile = Config::profile(&self.paths, &name)?;
        let want = p["tokens"].as_u64().unwrap_or(profile.ctx as u64) as usize;
        let _gpu = self.gpu.lock().await;
        let client = self.engine.ensure(&cfg, &name, &profile).await?;
        let line = |i: usize| format!("Entry {i}: the {} of shelf {} holds item {}.\n", ["left", "middle", "right"][i % 3], i % 97, i * 7919 % 10007);
        let sample: String = (0..200).map(line).collect();
        let per_line = client.count_tokens(&sample).await? as f64 / 200.0;
        let lines = (want.saturating_sub(1024) as f64 / per_line) as usize;
        let text: String = (0..lines.max(1)).map(line).collect();
        let messages = vec![json!({"role": "user", "content": format!("{text}\nWrite a short story about this warehouse.")})];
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
        let reply = client.chat(context::request(&profile, "off", messages, 512), |_| ()).await;
        watch.abort();
        let reply = reply?;
        let vram = *lock(&peak);
        Ok(json!({"prompt_tokens": reply.prompt_tokens, "prefill_tps": reply.prompt_tokens as f64 / reply.prefill_secs.max(0.001),
            "decode_tps": reply.tps(), "vram_peak_mib": vram}))
    }
}

fn failed(text: String) -> tools::Output {
    tools::Output { text, ok: false, handle: None, images: vec![] }
}
