//! The terminal interface. It only draws and sends requests; lostrad does the work.
mod editor;
mod keys;
mod hints;
mod markdown;
mod profiles;
mod theme;
mod view;

use crate::client::Client;
use crate::clipboard::{self, Clip};
use crate::config::{Config, Mode, Paths, Scope as Reach, expand, write_private};
use crate::engine::State;
use crate::proto::{Approval, Event};
use crate::store::{Compaction, Hit, Message, Part, Role, Session, now};
use anyhow::{Context, Result};
use base64::{Engine as _, prelude::BASE64_STANDARD as B64};
use crossterm::event::{self, Event as Input, EventStream, KeyCode, KeyEvent, KeyEventKind, KeyModifiers, MouseButton, MouseEventKind};
use crossterm::{execute, terminal};
use editor::Editor;
use futures_util::StreamExt;
use keys::{ACTIONS, Keymap, Scope, combo};
use nucleo_matcher::pattern::{CaseMatching, Normalization, Pattern};
use nucleo_matcher::{Matcher, Utf32Str};
use ratatui::layout::{Position, Rect};
use ratatui_image::picker::Picker as ImagePicker;
use serde::Deserialize;
use serde_json::{Value, json};
use std::collections::{HashMap, HashSet};
use std::path::{Path, PathBuf};
use std::rc::Rc;
use std::time::{Duration, Instant};
use tachyonfx::{Effect, Interpolation, Motion, fx};
use theme::Theme;
use tokio::sync::mpsc;

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
enum Focus {
    Input,
    Transcript,
    Sidebar,
}

#[derive(Default)]
struct Gate {
    create: bool,
    first: Option<String>,
    input: Editor,
    error: Option<String>,
    working: bool,
    recovery: Option<String>,
}

#[derive(Deserialize)]
struct SessionView {
    session: Session,
    messages: Vec<Message>,
    siblings: HashMap<String, (u64, u64)>,
    compactions: Vec<Compaction>,
    busy: bool,
    partial: Option<(String, String)>,
    approvals: Vec<Approval>,
}

struct Chip {
    label: String,
    tokens: usize,
    parts: Vec<Part>,
}

struct Item {
    label: String,
    detail: String,
    value: String,
}

struct Pick {
    title: String,
    kind: &'static str,
    items: Vec<Item>,
    shown: Vec<usize>,
    query: Editor,
    index: usize,
}

struct Prompt {
    title: String,
    hint: String,
    kind: &'static str,
    /// What the answer belongs to, such as the file to attach.
    about: String,
    secret: bool,
    input: Editor,
}

/// A text of several lines, such as a system prompt.
struct Write {
    title: String,
    hint: String,
    input: Editor,
    width: usize,
    before: String,
    warned: bool,
}

enum Overlay {
    None,
    Write(Write),
    Text { title: String, text: String, scroll: u16 },
    Pick(Pick),
    Prompt(Prompt),
}

#[derive(Default)]
struct Areas {
    sidebar: Rect,
    side_rows: Vec<Option<usize>>,
    transcript: Rect,
    input: Rect,
}

/// Answers from work that runs beside the event loop.
enum Done {
    Gate(Result<Option<String>>),
    Attached { label: String, path: String, result: Result<Value> },
    Hits(String, Vec<Hit>),
    Image(String, Option<ratatui_image::protocol::Protocol>),
    Vram(Option<(u64, u64)>),
    Files(Vec<String>),
    Said(Result<String>),
    Reload,
}

/// Message, siblings, open sections, and whether it is kept, tight or still running.
type CacheKey = (usize, String, Option<(u64, u64)>, u128, (bool, bool, bool));

/// A mouse button that is held down over the transcript.
struct Drag {
    anchor: (usize, usize),
    moved: bool,
    /// Rows to scroll per frame, while the pointer is past the top or bottom.
    edge: isize,
    mouse: (u16, u16),
}

/// What to open in $EDITOR.
#[derive(Clone, Copy, PartialEq)]
enum Outside {
    Message,
    Approval,
    Write,
}

struct App {
    paths: Paths,
    cfg: Config,
    client: Client,
    done: mpsc::UnboundedSender<Done>,
    keymap: Keymap,
    theme: Theme,
    theme_name: String,
    reduced: bool,
    gate: Option<Gate>,
    focus: Focus,
    sidebar: bool,
    sessions: Vec<Session>,
    side_index: usize,
    filter: String,
    filtering: bool,
    show_archived: bool,
    view: Option<SessionView>,
    profile: String,
    ctx: usize,
    mode: Mode,
    /// Shift+Tab reaches yeet only in a window that has used it.
    yeeted: bool,
    cwd: PathBuf,
    /// Whether that folder is open to the tools by itself.
    cwd_open: bool,
    profiles: Option<profiles::State>,
    hint: Rc<hints::Hints>,
    hint_for: String,
    hint_closed: bool,
    hint_index: Option<usize>,
    input: Editor,
    input_width: usize,
    chips: Vec<Chip>,
    editing: Option<String>,
    draft_dirty: Option<Instant>,
    partial: (String, String),
    progress: (u64, u64),
    tool: String,
    compacting: bool,
    born: Instant,
    phase: view::Phase,
    phase_since: Instant,
    think_since: Option<Instant>,
    answer_since: Option<Instant>,
    live_doc: Option<(usize, usize, markdown::Doc)>,
    busy_sessions: HashSet<String>,
    approval_at: Instant,
    approval_scroll: u16,
    engine: State,
    vram: Option<(u64, u64)>,
    overlay: Overlay,
    overlay_open: bool,
    overlay_since: Instant,
    notice: Option<(String, bool, Instant)>,
    rows: view::Rows,
    cache: HashMap<CacheKey, Rc<view::Block_>>,
    cache_key: (usize, String, bool),
    /// Sections the user opened or closed, by message and part.
    folds: HashMap<String, bool>,
    /// The section that is opening or closing right now.
    fold_anim: Option<(String, Instant, bool)>,
    show_thinking: bool,
    scroll: usize,
    cursor: usize,
    column: usize,
    select: Option<(usize, usize)>,
    drag: Option<Drag>,
    click: (usize, (u16, u16), Instant),
    /// The terminal tells Ctrl+Shift+C from Ctrl+C.
    enhanced: bool,
    number: Option<usize>,
    follow: bool,
    picker: Option<ImagePicker>,
    images: HashMap<String, Option<ratatui_image::protocol::Protocol>>,
    wanted_images: Vec<String>,
    areas: Areas,
    frame: usize,
    effects: Vec<Effect>,
    last_key: (Option<&'static str>, Instant),
    open_editor: Option<Outside>,
    /// The chat to go back to after unlocking.
    resume: Option<String>,
    quit: bool,
    detach: bool,
}

fn group(s: &Session) -> &'static str {
    let age = now() - s.updated;
    match () {
        _ if s.archived => "Archived",
        _ if s.pinned => "Pinned",
        _ if age < 86_400 => "Today",
        _ if age < 7 * 86_400 => "This week",
        _ => "Older",
    }
}

fn fuzzy(query: &str, items: &[Item]) -> Vec<usize> {
    if query.is_empty() {
        return (0..items.len()).collect();
    }
    let pattern = Pattern::parse(query, CaseMatching::Smart, Normalization::Smart);
    let mut matcher = Matcher::new(nucleo_matcher::Config::DEFAULT);
    let mut buffer = Vec::new();
    let mut scored: Vec<(u32, usize)> = items
        .iter()
        .enumerate()
        .filter_map(|(i, item)| Some((pattern.score(Utf32Str::new(&item.label, &mut buffer), &mut matcher)?, i)))
        .collect();
    scored.sort_by(|a, b| b.0.cmp(&a.0).then(a.1.cmp(&b.1)));
    scored.into_iter().map(|s| s.1).collect()
}

/// A dropped or pasted file arrives as a path, sometimes quoted or as a file:// URL.
fn pasted_path(text: &str) -> Option<PathBuf> {
    let t = text.trim();
    if t.is_empty() || t.contains('\n') || t.len() > 4096 {
        return None;
    }
    let t = t.trim_matches(['\'', '"']);
    let decoded = match t.strip_prefix("file://") {
        Some(url) => reqwest::Url::parse(&format!("file://{url}")).ok()?.to_file_path().ok()?,
        None if t.starts_with('/') || t.starts_with("~/") => expand(&t.replace("\\ ", " ")),
        None => return None,
    };
    decoded.is_file().then_some(decoded)
}

impl App {
    fn new(paths: Paths, client: Client, done: mpsc::UnboundedSender<Done>, profile: Option<String>, mode: Mode) -> Result<Self> {
        let cfg = Config::load(&paths)?;
        let profile = profile.unwrap_or_else(|| cfg.session.default_profile.clone());
        // A broken profile can be repaired in the editor, so it must not keep the window from opening.
        let (ctx, wrong) = Config::profile(&paths, &profile).map_or_else(|e| (0, Some((format!("{e:#}"), true, Instant::now()))), |p| (p.ctx, None));
        let cwd = std::env::current_dir()?;
        Ok(Self {
            keymap: Keymap::load(&paths)?,
            theme: theme::load(&paths, &cfg.ui.theme)?,
            theme_name: cfg.ui.theme.clone(),
            reduced: cfg.ui.reduced_motion || std::env::var_os("NO_COLOR").is_some(),
            cwd_open: opens(&cfg, &cwd),
            mode,
            yeeted: mode == Mode::Yeet,
            cwd,
            profiles: None,
            hint: Default::default(),
            hint_for: String::new(),
            hint_closed: false,
            hint_index: None,
            paths, cfg, client, done, profile, ctx,
            gate: None,
            focus: Focus::Input,
            sidebar: true,
            sessions: vec![],
            side_index: 0,
            filter: String::new(),
            filtering: false,
            show_archived: false,
            view: None,
            input: Editor::default(),
            input_width: 60,
            chips: vec![],
            editing: None,
            draft_dirty: None,
            partial: Default::default(),
            progress: (0, 0),
            tool: String::new(),
            compacting: false,
            born: Instant::now(),
            phase: view::Phase::Idle,
            phase_since: Instant::now(),
            think_since: None,
            answer_since: None,
            live_doc: None,
            busy_sessions: HashSet::new(),
            approval_at: Instant::now(),
            approval_scroll: 0,
            engine: State::Stopped,
            vram: None,
            overlay: Overlay::None,
            overlay_open: false,
            overlay_since: Instant::now(),
            notice: wrong,
            rows: Default::default(),
            cache: HashMap::new(),
            cache_key: Default::default(),
            folds: HashMap::new(),
            fold_anim: None,
            show_thinking: false,
            scroll: 0,
            cursor: 0,
            column: 0,
            select: None,
            drag: None,
            click: (0, (0, 0), Instant::now()),
            enhanced: false,
            number: None,
            follow: true,
            picker: None,
            images: HashMap::new(),
            wanted_images: vec![],
            areas: Areas::default(),
            frame: 0,
            effects: vec![],
            last_key: (None, Instant::now()),
            open_editor: None,
            resume: None,
            quit: false,
            detach: false,
        })
    }

    // State helpers

    fn busy(&self) -> bool {
        self.view.as_ref().is_some_and(|v| v.busy)
    }
    fn approval(&self) -> Option<&Approval> {
        self.view.as_ref().and_then(|v| v.approvals.first())
    }
    fn profile_name(&self) -> String {
        self.view.as_ref().map_or_else(|| self.profile.clone(), |v| v.session.profile.clone())
    }
    fn session_id(&self) -> Option<String> {
        self.view.as_ref().map(|v| v.session.id.clone())
    }
    fn shown_sessions(&self) -> Vec<&Session> {
        let q = self.filter.to_lowercase();
        let mut list: Vec<&Session> = self
            .sessions
            .iter()
            .filter(|s| s.archived == self.show_archived)
            .filter(|s| q.is_empty() || s.title.to_lowercase().contains(&q) || s.tags.iter().any(|t| q.trim_start_matches('#') == t.to_lowercase()))
            .collect();
        list.sort_by_key(|s| (!s.pinned, std::cmp::Reverse(s.updated)));
        list
    }
    fn say(&mut self, text: impl Into<String>) {
        self.notice = Some((text.into(), false, Instant::now()));
    }
    fn fail(&mut self, e: impl std::fmt::Display) {
        self.notice = Some((format!("{e:#}"), true, Instant::now()));
    }
    fn animate(&mut self, effect: Effect) {
        if !self.reduced {
            self.effects.push(effect);
        }
    }
    fn selection_range(&self) -> Option<((usize, usize), (usize, usize))> {
        let (a, b) = (self.select?, (self.cursor, self.column));
        Some((a.min(b), a.max(b)))
    }
    fn clear_selection(&mut self) {
        self.select = None;
        self.drag = None;
        self.scroll_by(0);
    }
    fn think_secs(&self) -> f32 {
        self.think_since.map_or(0.0, |s| self.answer_since.unwrap_or_else(Instant::now).duration_since(s).as_secs_f32())
    }
    fn forget_live(&mut self) {
        self.partial = Default::default();
        (self.think_since, self.answer_since, self.live_doc) = (None, None, None);
    }
    fn reach(&self) -> Reach {
        Reach { mode: self.mode, cwd: Some(self.cwd.clone()), path: std::env::var("PATH").ok() }
    }
    fn set_mode(&mut self, mode: Mode) {
        self.mode = mode;
        self.yeeted |= mode == Mode::Yeet;
        if self.busy() {
            self.send("mode", json!({"session": self.session_id(), "scope": self.reach()}), "");
        }
        self.say(match mode {
            Mode::Default => "Default mode: it asks before it changes anything",
            Mode::Plan => "Plan mode: it looks at everything and changes nothing. /go carries the plan out",
            Mode::Yeet => "Yeet mode: full access as you, without asking. Shift+Tab leaves it",
        });
    }
    /// Read the settings again after they were changed here.
    fn reload_config(&mut self) -> Result<()> {
        self.cfg = Config::load(&self.paths)?;
        self.cwd_open = opens(&self.cfg, &self.cwd);
        if let Ok(p) = Config::profile(&self.paths, &self.profile_name()) {
            self.ctx = p.ctx;
        }
        Ok(())
    }
    fn selected(&self) -> Option<&Message> {
        self.view.as_ref()?.messages.get(self.rows.message_at(self.cursor)?)
    }

    /// Run a request beside the event loop; a failure shows up as a notice.
    fn send(&self, method: &'static str, params: Value, said: &str) {
        let (client, done, said) = (self.client.clone(), self.done.clone(), said.to_string());
        tokio::spawn(async move {
            let _ = done.send(Done::Said(client.call(method, params).await.map(|_| said)));
        });
    }

    // Loading

    async fn refresh(&mut self) -> Result<()> {
        let status = self.client.call("status", json!({})).await?;
        self.engine = serde_json::from_value(status["engine"].clone())?;
        self.busy_sessions = serde_json::from_value(status["busy"].clone())?;
        if status["unlocked"] == json!(true) || self.client.call("unlock", json!({})).await.is_ok() {
            self.gate = None;
            self.sessions = self.client.get("sessions", json!({})).await?;
            if let Some(id) = self.session_id().or(self.resume.take()).filter(|id| self.sessions.iter().any(|s| s.id == *id)) {
                self.open(&id, None).await?;
            }
        } else {
            self.lock_screen(status["vault"] == json!(false));
        }
        Ok(())
    }

    /// Drop everything readable from memory and show the passphrase screen.
    fn lock_screen(&mut self, create: bool) {
        self.resume = self.session_id().or(self.resume.take());
        self.view = None;
        self.sessions.clear();
        self.cache.clear();
        self.images.clear();
        self.rows = Default::default();
        self.chips.clear();
        self.forget_live();
        self.folds.clear();
        self.clear_selection();
        self.profiles = None;
        self.input.take();
        self.draft_dirty = None;
        self.editing = None;
        self.overlay = Overlay::None;
        self.gate = Some(Gate { create, ..Default::default() });
    }

    async fn open(&mut self, id: &str, message: Option<&str>) -> Result<()> {
        let same = self.session_id().as_deref() == Some(id);
        if !same {
            self.save_draft().await;
        }
        let v: SessionView = self.client.get("session.get", json!({"session": id})).await?;
        if !same {
            self.input.set(v.session.draft.clone());
            self.chips.clear();
            self.editing = None;
            self.folds.clear();
            self.forget_live();
            self.images.clear();
            self.follow = true;
            self.animate(fx::sweep_in(Motion::LeftToRight, 12, 0, self.theme.background, (180, Interpolation::QuadOut)));
        }
        self.cache.clear();
        self.select = None;
        let partial = v.partial.clone().unwrap_or_default();
        if partial.1.is_empty() {
            self.answer_since = None;
        }
        self.partial = partial;
        if !v.approvals.is_empty() {
            self.approval_at = Instant::now();
        }
        if let Ok(p) = Config::profile(&self.paths, &v.session.profile) {
            self.ctx = p.ctx;
        }
        self.view = Some(v);
        if let Some(target) = message
            && let Some(i) = self.view.as_ref().and_then(|v| v.messages.iter().position(|m| m.id == target))
        {
            view::layout(self, self.areas.transcript.width.max(20) as usize);
            self.cursor = self.rows.start_of(i).unwrap_or(0);
            self.scroll = self.cursor.saturating_sub(3);
            self.follow = false;
            self.focus = Focus::Transcript;
        }
        Ok(())
    }

    async fn ensure_session(&mut self) -> Result<String> {
        if let Some(id) = self.session_id() {
            return Ok(id);
        }
        let s: Session = self.client.get("session.create", json!({"profile": self.profile})).await?;
        let (input, chips) = (self.input.clone(), std::mem::take(&mut self.chips));
        self.open(&s.id, None).await?;
        (self.input, self.chips) = (input, chips);
        self.effects.clear();
        Ok(s.id)
    }

    async fn save_draft(&mut self) {
        if self.draft_dirty.take().is_some()
            && let Some(id) = self.session_id()
        {
            let _ = self.client.call("session.draft", json!({"session": id, "text": self.input.text})).await;
        }
    }

    // Daemon events

    async fn on_event(&mut self, e: Event) -> Result<()> {
        let current = self.session_id();
        let mine = |s: &str| current.as_deref() == Some(s);
        match e {
            Event::Engine { state } => {
                self.engine = state;
            }
            Event::Locked => self.lock_screen(false),
            Event::Unlocked | Event::Resync => {
                if self.gate.as_ref().is_none_or(|g| g.recovery.is_none() && !g.create) {
                    self.refresh().await?;
                }
            }
            Event::Session { data } => {
                let reload = self.view.as_ref().is_some_and(|v| {
                    v.session.id == data.id && !v.busy && (v.session.leaf != data.leaf && v.messages.last().map(|m| &m.id) != data.leaf.as_ref())
                });
                if let Some(v) = self.view.as_mut().filter(|v| v.session.id == data.id) {
                    if v.session.profile != data.profile
                        && let Ok(p) = Config::profile(&self.paths, &data.profile)
                    {
                        self.ctx = p.ctx;
                    }
                    v.session = data.clone();
                }
                match self.sessions.iter_mut().find(|s| s.id == data.id) {
                    Some(s) => *s = data.clone(),
                    None => self.sessions.push(data.clone()),
                }
                if reload {
                    self.open(&data.id, None).await?;
                }
            }
            Event::Deleted { session } => {
                self.sessions.retain(|s| s.id != session);
                if mine(&session) {
                    self.view = None;
                    self.draft_dirty = None;
                    self.input.take();
                    self.chips.clear();
                }
            }
            Event::TurnStart { session } => {
                self.busy_sessions.insert(session.clone());
                if mine(&session) {
                    self.open(&session, None).await?;
                    self.forget_live();
                    (self.progress, self.tool, self.compacting, self.follow) = ((0, 0), String::new(), false, self.drag.is_none());
                }
            }
            Event::Text { session, text } if mine(&session) => {
                self.answer_since.get_or_insert_with(Instant::now);
                self.partial.1.push_str(&text);
            }
            Event::Reasoning { session, text } if mine(&session) => {
                self.think_since.get_or_insert_with(Instant::now);
                self.partial.0.push_str(&text);
            }
            Event::Progress { session, done, total } if mine(&session) => (self.progress, self.compacting) = ((done, total), false),
            Event::ToolName { session, name } if mine(&session) => self.tool = format!("Preparing {name}"),
            Event::Message { session, data } if mine(&session) => {
                self.forget_live();
                // Thinking that was opened or closed by hand stays that way when the message is done.
                if data.role == Role::Assistant
                    && let Some(open) = self.folds.remove("live")
                    && let Some(i) = data.parts.iter().position(|p| matches!(p, Part::Reasoning { .. }))
                {
                    self.folds.insert(format!("{}/{i}", data.id), open);
                }
                self.progress = (0, 0);
                let calls: Vec<&str> = data.parts.iter().filter_map(|p| if let Part::ToolCall { name, .. } = p { Some(name.as_str()) } else { None }).collect();
                if data.role == Role::Assistant {
                    self.tool = if calls.is_empty() { String::new() } else { format!("Running {}", calls.join(", ")) };
                }
                if let Some(v) = &mut self.view
                    && !v.messages.iter().any(|m| m.id == data.id)
                {
                    if v.messages.last().map(|m| &m.id) == data.parent.as_ref() {
                        v.messages.push(data);
                    } else {
                        self.open(&session, None).await?;
                    }
                }
            }
            Event::Approval { data } => {
                if mine(&data.session) {
                    (self.approval_at, self.approval_scroll) = (Instant::now(), 0);
                    if let Some(v) = &mut self.view
                        && !v.approvals.contains(&data)
                    {
                        v.approvals.push(data);
                    }
                } else {
                    let title = self.sessions.iter().find(|s| s.id == data.session).map_or("another chat", |s| &s.title).to_string();
                    self.say(format!("{title} is waiting for your answer"));
                }
            }
            Event::ApprovalDone { id } => {
                if let Some(v) = &mut self.view {
                    v.approvals.retain(|a| a.id != id);
                }
                (self.approval_at, self.approval_scroll) = (Instant::now(), 0);
            }
            Event::Compacting { session } if mine(&session) => self.compacting = true,
            Event::Compacted { session, what, turns, saved } if mine(&session) => {
                self.compacting = false;
                let done = if what == "summary" { "summarised" } else { "trimmed" };
                self.say(format!("{turns} turns {done}, {} tokens saved", view::tokens(saved)));
                self.animate(fx::fade_from_fg(self.theme.warning, (240, Interpolation::QuadOut)));
            }
            Event::TurnEnd { session, error } => {
                self.busy_sessions.remove(&session);
                if mine(&session) {
                    self.open(&session, None).await?;
                    self.compacting = false;
                    if let Some(e) = error {
                        self.fail(e);
                    }
                }
            }
            Event::Notice { text } => self.say(text),
            _ => {}
        }
        Ok(())
    }

    async fn on_done(&mut self, d: Done) -> Result<()> {
        match d {
            Done::Gate(result) => {
                let Some(gate) = &mut self.gate else { return Ok(()) };
                gate.working = false;
                match result {
                    Ok(Some(code)) => gate.recovery = Some(code),
                    Ok(None) => self.refresh().await?,
                    Err(e) => {
                        gate.error = Some(format!("{e:#}"));
                        gate.first = None;
                    }
                }
            }
            Done::Attached { label, path, result } => {
                let v = result?;
                if let Some(pages) = v["choose_pages"].as_u64() {
                    self.overlay = Overlay::Prompt(Prompt {
                        title: format!("{label} has {pages} pages"),
                        hint: "Pages to attach, for example 1-5,9".into(),
                        kind: "pages",
                        about: path,
                        secret: false,
                        input: Editor::default(),
                    });
                } else {
                    let chip = Chip { label, tokens: v["tokens"].as_u64().unwrap_or(0) as usize, parts: serde_json::from_value(v["parts"].clone())? };
                    self.say(format!("{} attached, about {} tokens", chip.label, view::tokens(chip.tokens)));
                    self.chips.push(chip);
                }
            }
            Done::Hits(query, hits) => {
                if let Overlay::Pick(p) = &mut self.overlay
                    && p.kind == "search"
                    && p.query.text == query
                {
                    p.items = hits.into_iter().map(|h| Item { label: h.snippet.replace('\n', " "), detail: h.title, value: format!("{} {}", h.session, h.message) }).collect();
                    p.shown = (0..p.items.len()).collect();
                    p.index = 0;
                }
            }
            Done::Image(id, image) => {
                self.images.insert(id, image);
            }
            Done::Vram(v) => self.vram = v,
            Done::Files(files) => {
                if let Overlay::Pick(p) = &mut self.overlay
                    && p.kind == "file"
                {
                    p.items = files.into_iter().map(|f| Item { label: f.clone(), detail: String::new(), value: f }).collect();
                    p.shown = fuzzy(&p.query.text, &p.items);
                }
            }
            Done::Said(Ok(text)) => {
                if !text.is_empty() {
                    self.say(text);
                }
            }
            Done::Said(Err(e)) => return Err(e),
            Done::Reload => {
                if let Some(id) = self.session_id() {
                    self.open(&id, None).await?;
                }
            }
        }
        Ok(())
    }

    // Input

    async fn on_key(&mut self, k: KeyEvent) -> Result<()> {
        if k.kind == KeyEventKind::Release {
            return Ok(());
        }
        self.notice = self.notice.take().filter(|n| n.2.elapsed() < Duration::from_millis(400));
        let key = combo(&k);
        if self.gate.is_some() {
            return self.gate_key(k);
        }
        let global = self.keymap.find(Scope::Global, key);
        if global == Some("quit") && !self.enhanced && self.select.is_some() {
            // This terminal may send Ctrl+Shift+C as Ctrl+C, so copying wins while something is selected.
            return self.act("copy-selection", "").await;
        }
        if matches!(global, Some("panic-lock" | "quit" | "detach")) {
            return self.act(global.unwrap_or(""), "").await;
        }
        if !matches!(self.overlay, Overlay::None) {
            if global == Some("paste") {
                return match tokio::task::spawn_blocking(clipboard::read).await? {
                    Clip::Text(text) => self.insert(text).await,
                    _ => Ok(()),
                };
            }
            return self.overlay_key(k).await;
        }
        if self.profiles.is_some() {
            return profiles::on_key(self, k).await;
        }
        if k.code == KeyCode::Esc && !self.filtering {
            if self.focus == Focus::Input && self.hints().is_some() {
                self.hint_closed = true;
                return Ok(());
            }
            if self.select.is_some() {
                self.clear_selection();
                return Ok(());
            }
            if self.busy() {
                return self.act("stop", "").await;
            }
        }
        if self.approval().is_some() && global.is_none() {
            return self.approval_key(k).await;
        }
        if let Some(name) = global {
            return self.act(name, "").await;
        }
        if key.0 == KeyCode::Tab {
            if self.focus == Focus::Input && self.complete() {
                return Ok(());
            }
            self.focus = match self.focus {
                Focus::Input => Focus::Transcript,
                Focus::Transcript if self.sidebar => Focus::Sidebar,
                _ => Focus::Input,
            };
            return Ok(());
        }
        match self.focus {
            Focus::Input => self.input_key(k).await,
            Focus::Transcript => self.transcript_key(key).await,
            Focus::Sidebar => self.sidebar_key(key).await,
        }
    }

    fn gate_key(&mut self, k: KeyEvent) -> Result<()> {
        match self.keymap.find(Scope::Global, combo(&k)) {
            Some(end @ ("quit" | "detach")) => {
                (self.quit, self.detach) = (true, end == "detach");
                return Ok(());
            }
            Some("paste") => {
                if let (Clip::Text(text), Some(g)) = (clipboard::read(), &mut self.gate) {
                    g.input.insert(text.trim());
                }
                return Ok(());
            }
            _ => {}
        }
        let Some(gate) = &mut self.gate else { return Ok(()) };
        if gate.working {
            return Ok(());
        }
        if gate.recovery.is_some() {
            if k.code == KeyCode::Enter {
                self.gate = None;
                let _ = self.done.send(Done::Gate(Ok(None)));
                self.gate = Some(Gate { working: true, ..Default::default() });
            }
            return Ok(());
        }
        if k.code != KeyCode::Enter {
            edit(&mut gate.input, k);
            return Ok(());
        }
        gate.error = None;
        let typed = gate.input.take();
        if gate.create && gate.first.is_none() {
            if typed.chars().count() < 8 {
                gate.error = Some("Use at least 8 characters".into());
            } else {
                gate.first = Some(typed);
            }
            return Ok(());
        }
        if gate.create && gate.first.take().as_deref() != Some(&typed) {
            gate.error = Some("They differ. Choose a passphrase again.".into());
            return Ok(());
        }
        gate.working = true;
        let (client, done, create) = (self.client.clone(), self.done.clone(), gate.create);
        tokio::spawn(async move {
            let result = client.call(if create { "vault.create" } else { "unlock" }, json!({"passphrase": typed})).await;
            let _ = done.send(Done::Gate(result.map(|v| v["recovery"].as_str().map(str::to_string))));
        });
        Ok(())
    }

    async fn approval_key(&mut self, k: KeyEvent) -> Result<()> {
        match k.code {
            KeyCode::Down | KeyCode::PageDown => self.approval_scroll = self.approval_scroll.saturating_add(if k.code == KeyCode::Down { 1 } else { 10 }),
            KeyCode::Up | KeyCode::PageUp => self.approval_scroll = self.approval_scroll.saturating_sub(if k.code == KeyCode::Up { 1 } else { 10 }),
            _ => {}
        }
        // The card can appear while the user is typing: a key in that moment must not approve anything.
        if self.approval_at.elapsed() < Duration::from_millis(700) {
            return Ok(());
        }
        let Some(a) = self.approval() else { return Ok(()) };
        let (id, plain) = (a.id.clone(), a.tool == "continue");
        match k.code {
            KeyCode::Char('y') => self.send("approve", json!({"id": id, "allow": true}), ""),
            KeyCode::Char('n') => self.send("approve", json!({"id": id, "allow": false}), ""),
            KeyCode::Char('a') if !plain => self.send("approve", json!({"id": id, "allow": true, "always": true}), ""),
            KeyCode::Char('e') if !plain => self.open_editor = Some(Outside::Approval),
            _ => {}
        }
        Ok(())
    }

    async fn input_key(&mut self, k: KeyEvent) -> Result<()> {
        if self.select.is_some() && !matches!(k.code, KeyCode::PageUp | KeyCode::PageDown) {
            self.clear_selection();
        }
        if matches!(k.code, KeyCode::Up | KeyCode::Down) && self.move_hint(k.code == KeyCode::Down) {
            return Ok(());
        }
        let enter_sends = self.cfg.ui.send_key == "enter";
        if k.code == KeyCode::Enter {
            let changed = k.modifiers.intersects(KeyModifiers::ALT | KeyModifiers::SHIFT);
            if changed == enter_sends {
                self.input.insert("\n");
                return Ok(());
            }
            if self.take_hint() {
                return Ok(());
            }
            return self.submit().await;
        }
        match k.code {
            KeyCode::Esc if self.editing.is_some() => {
                self.editing = None;
                self.input.take();
            }
            KeyCode::Esc => self.focus = Focus::Transcript,
            KeyCode::Backspace if self.input.cursor == 0 && !self.chips.is_empty() => {
                self.chips.pop();
            }
            KeyCode::Up | KeyCode::Down => {
                if !self.input.vertical(self.input_width, k.code == KeyCode::Down) && k.code == KeyCode::Up {
                    self.focus = Focus::Transcript;
                }
            }
            KeyCode::PageUp | KeyCode::PageDown => self.scroll_by(if k.code == KeyCode::PageUp { -10 } else { 10 }),
            _ => {
                if edit(&mut self.input, k) {
                    self.draft_dirty = Some(Instant::now());
                }
            }
        }
        Ok(())
    }

    async fn submit(&mut self) -> Result<()> {
        let text = self.input.text.trim().to_string();
        if let Some(command) = text.strip_prefix('/')
            && let Some(name) = command.split_whitespace().next().filter(|n| hints::is_word(n))
        {
            if hints::command(name).is_none() {
                self.say(format!("There is no command /{name}. Type / to see them all"));
                return Ok(());
            }
            let rest = command[name.len()..].trim().to_string();
            self.input.take();
            self.draft_dirty = Some(Instant::now());
            return self.act(name, &rest).await;
        }
        if text.is_empty() && self.chips.is_empty() {
            return Ok(());
        }
        if self.busy() {
            self.say("Wait for the reply, or press Esc to stop it");
            return Ok(());
        }
        let id = self.ensure_session().await?;
        let parts: Vec<&Part> = self.chips.iter().flat_map(|c| &c.parts).collect();
        self.client.call("send", json!({"session": id, "text": text, "parts": parts, "edit": self.editing, "scope": self.reach()})).await?;
        self.input.take();
        self.chips.clear();
        self.editing = None;
        self.draft_dirty = None;
        self.follow = true;
        Ok(())
    }

    /// Send a text as if it had been typed.
    async fn submit_text(&mut self, text: &str) -> Result<()> {
        if self.busy() {
            self.say("Wait for the reply, or press Esc to stop it");
            return Ok(());
        }
        self.input.set(text.into());
        self.submit().await
    }

    fn scroll_by(&mut self, by: isize) {
        let height = self.areas.transcript.height as usize;
        let max = self.rows.total.saturating_sub(height);
        self.scroll = self.scroll.saturating_add_signed(by).min(max);
        self.follow = self.scroll == max;
        self.cursor = self.cursor.clamp(self.scroll, (self.scroll + height).saturating_sub(1).min(self.rows.total.saturating_sub(1)).max(self.scroll));
    }

    fn move_cursor(&mut self, to: usize) {
        let last = self.rows.total.saturating_sub(1);
        self.cursor = to.min(last);
        let height = (self.areas.transcript.height as usize).max(1);
        self.scroll = self.scroll.clamp((self.cursor + 1).saturating_sub(height), self.cursor);
        self.follow = self.cursor == last && self.select.is_none();
    }

    async fn transcript_key(&mut self, key: keys::Combo) -> Result<()> {
        if let (KeyCode::Char(c @ '0'..='9'), KeyModifiers::NONE) = key
            && !(c == '0' && self.number.is_none())
        {
            let digit = c as usize - '0' as usize;
            self.number = Some(self.number.unwrap_or(0) % 100 * 10 + digit);
            self.say(format!("Block {}: y copies it, Y copies all code", self.number.unwrap_or(0)));
            return Ok(());
        }
        let width = self.rows.row(self.cursor).map_or(0, |r| r.line.width());
        match key.0 {
            KeyCode::Esc | KeyCode::Char('i') => self.focus = Focus::Input,
            KeyCode::Char('/') => {
                self.focus = Focus::Input;
                self.input.insert("/");
            }
            KeyCode::Down => self.move_cursor(self.cursor + 1),
            KeyCode::Up => self.move_cursor(self.cursor.saturating_sub(1)),
            KeyCode::PageDown => self.move_cursor(self.cursor + self.areas.transcript.height as usize),
            KeyCode::PageUp => self.move_cursor(self.cursor.saturating_sub(self.areas.transcript.height as usize)),
            KeyCode::Left | KeyCode::Char('h') if self.select.is_some() => self.column = self.column.min(width).saturating_sub(1),
            KeyCode::Right | KeyCode::Char('l') if self.select.is_some() => self.column = (self.column + 1).min(width.saturating_sub(1)),
            KeyCode::Char('0') if self.select.is_some() => self.column = 0,
            KeyCode::Char('$') if self.select.is_some() => self.column = width.saturating_sub(1),
            _ => {
                if let Some(name) = self.keymap.find(Scope::Transcript, key) {
                    return self.act(name, "").await;
                }
            }
        }
        Ok(())
    }

    async fn sidebar_key(&mut self, key: keys::Combo) -> Result<()> {
        if self.filtering {
            match key.0 {
                KeyCode::Enter => self.filtering = false,
                KeyCode::Esc => {
                    self.filtering = false;
                    self.filter.clear();
                }
                KeyCode::Backspace => {
                    self.filter.pop();
                }
                KeyCode::Char(c) => self.filter.push(c),
                _ => {}
            }
            self.side_index = 0;
            return Ok(());
        }
        let count = self.shown_sessions().len();
        match key.0 {
            KeyCode::Esc => self.focus = Focus::Input,
            KeyCode::Down | KeyCode::Char('j') => self.side_index = (self.side_index + 1).min(count.saturating_sub(1)),
            KeyCode::Up | KeyCode::Char('k') => self.side_index = self.side_index.saturating_sub(1),
            KeyCode::Enter => {
                if let Some(id) = self.shown_sessions().get(self.side_index).map(|s| s.id.clone()) {
                    self.open(&id, None).await?;
                    self.focus = Focus::Input;
                }
            }
            _ => match self.keymap.find(Scope::Sidebar, key) {
                Some("filter") => self.filtering = true,
                Some("show-archived") => (self.show_archived, self.side_index) = (!self.show_archived, 0),
                Some(name) => {
                    // These act on the highlighted chat, so open it first.
                    if let Some(id) = self.shown_sessions().get(self.side_index).map(|s| s.id.clone()) {
                        self.open(&id, None).await?;
                        return self.act(name, "").await;
                    }
                }
                None => {}
            },
        }
        Ok(())
    }

    async fn overlay_key(&mut self, k: KeyEvent) -> Result<()> {
        let was_theme = matches!(&self.overlay, Overlay::Pick(p) if p.kind == "theme");
        if let Overlay::Write(w) = &mut self.overlay {
            match combo(&k) {
                (KeyCode::Char('s'), KeyModifiers::CONTROL) => {
                    let text = w.input.take();
                    self.overlay = Overlay::None;
                    return profiles::answered(self, text);
                }
                (KeyCode::Char('e'), KeyModifiers::CONTROL) => self.open_editor = Some(Outside::Write),
                (KeyCode::Esc, _) if w.input.text != w.before && !w.warned => {
                    w.warned = true;
                    w.hint = "Not saved yet. Esc again throws your changes away, Ctrl+S saves them".into();
                }
                (KeyCode::Esc, _) => self.overlay = Overlay::None,
                (KeyCode::Enter, _) => w.input.insert("\n"),
                (code @ (KeyCode::Up | KeyCode::Down | KeyCode::PageUp | KeyCode::PageDown), _) => {
                    let down = matches!(code, KeyCode::Down | KeyCode::PageDown);
                    let rows = if matches!(code, KeyCode::PageUp | KeyCode::PageDown) { 15 } else { 1 };
                    (0..rows).for_each(|_| {
                        w.input.vertical(w.width, down);
                    });
                }
                _ => drop(edit(&mut w.input, k)),
            }
            return Ok(());
        }
        if k.code == KeyCode::Esc {
            self.overlay = Overlay::None;
            if was_theme {
                self.set_theme(&self.cfg.ui.theme.clone())?;
            }
            return Ok(());
        }
        match &mut self.overlay {
            Overlay::None | Overlay::Write(_) => {}
            Overlay::Text { scroll, .. } => match k.code {
                KeyCode::Down | KeyCode::Char('j') => *scroll += 1,
                KeyCode::Up | KeyCode::Char('k') => *scroll = scroll.saturating_sub(1),
                KeyCode::PageDown | KeyCode::Char(' ') => *scroll += 15,
                KeyCode::PageUp => *scroll = scroll.saturating_sub(15),
                _ => self.overlay = Overlay::None,
            },
            Overlay::Prompt(p) if k.code == KeyCode::Enter => {
                let (kind, about, text) = (p.kind, p.about.clone(), p.input.take());
                self.overlay = Overlay::None;
                return self.answered(kind, &about, text).await;
            }
            Overlay::Prompt(p) => {
                edit(&mut p.input, k);
            }
            Overlay::Pick(p) => {
                match k.code {
                    KeyCode::Enter => {
                        let chosen = p.shown.get(p.index).map(|i| p.items[*i].value.clone());
                        let kind = p.kind;
                        self.overlay = Overlay::None;
                        return match chosen {
                            Some(value) => self.picked(kind, value).await,
                            None => Ok(()),
                        };
                    }
                    KeyCode::Down | KeyCode::Tab => p.index = (p.index + 1).min(p.shown.len().saturating_sub(1)),
                    KeyCode::Up | KeyCode::BackTab => p.index = p.index.saturating_sub(1),
                    _ => {
                        if edit(&mut p.query, k) {
                            p.index = 0;
                            if p.kind == "search" {
                                let (client, done, query) = (self.client.clone(), self.done.clone(), p.query.text.clone());
                                tokio::spawn(async move {
                                    if let Ok(hits) = client.get("search", json!({"query": query})).await {
                                        let _ = done.send(Done::Hits(query, hits));
                                    }
                                });
                            } else {
                                p.shown = fuzzy(&p.query.text, &p.items);
                            }
                        }
                    }
                }
                if p.kind == "theme"
                    && let Some(name) = p.shown.get(p.index).map(|i| p.items[*i].value.clone())
                {
                    self.set_theme(&name)?;
                }
            }
        }
        Ok(())
    }

    fn set_theme(&mut self, name: &str) -> Result<()> {
        self.theme = theme::load(&self.paths, name)?;
        self.theme_name = name.into();
        Ok(())
    }

    fn pick(&mut self, title: &str, kind: &'static str, items: Vec<Item>) {
        let shown = (0..items.len()).collect();
        self.overlay = Overlay::Pick(Pick { title: title.into(), kind, items, shown, query: Editor::default(), index: 0 });
    }

    fn prompt(&mut self, title: &str, hint: &str, kind: &'static str, about: &str, value: &str, secret: bool) {
        let mut input = Editor::default();
        input.set(value.into());
        self.overlay = Overlay::Prompt(Prompt { title: title.into(), hint: hint.into(), kind, about: about.into(), secret, input });
    }

    async fn picked(&mut self, kind: &str, value: String) -> Result<()> {
        match kind {
            "palette" => Box::pin(self.act(&value, "")).await?,
            "theme" => {
                self.set_theme(&value)?;
                self.cfg.ui.theme = value.clone();
                Config::set(&self.paths, "config.toml", &["ui", "theme"], toml::Value::String(value))?;
            }
            "model" => Box::pin(self.act("model", &value)).await?,
            "profile" => profiles::answered(self, value)?,
            "file" => self.attach(Path::new(&value), "").await?,
            "search" => {
                if let Some((session, message)) = value.split_once(' ') {
                    let v: SessionView = self.client.get("session.get", json!({"session": session})).await?;
                    // The hit may be on another branch than the one last used.
                    if !v.messages.iter().any(|m| m.id == message) {
                        self.client.call("session.goto", json!({"session": session, "message": message})).await?;
                    }
                    self.open(session, Some(message)).await?;
                }
            }
            "tree" => {
                let id = self.session_id().context("no chat is open")?;
                self.client.call("session.goto", json!({"session": id, "message": value})).await?;
                self.open(&id, Some(&value)).await?;
            }
            _ => {}
        }
        Ok(())
    }

    async fn answered(&mut self, kind: &str, about: &str, text: String) -> Result<()> {
        let id = self.session_id();
        match kind {
            "profile" => profiles::answered(self, text)?,
            "pages" if !text.trim().is_empty() => self.attach(Path::new(about), &text).await?,
            "rename" if !text.trim().is_empty() => self.send("session.update", json!({"session": id, "title": text.trim()}), ""),
            "delete" if text.trim() == "delete" => self.send("session.delete", json!({"session": id}), "Deleted"),
            "delete" => self.say("Not deleted"),
            "export" => self.send("export", json!({"session": id, "path": about, "format": "age", "passphrase": text}), &format!("Encrypted export written to {about}")),
            "export-plain" if text.trim() == "yes" => {
                let format = if about.ends_with(".json") { "json" } else { "markdown" };
                self.send("export", json!({"session": id, "path": about, "format": format}), &format!("Readable export written to {about}"));
            }
            "import" => self.send("import", json!({"path": about, "passphrase": text}), "Imported"),
            _ => {}
        }
        Ok(())
    }

    async fn attach(&mut self, path: &Path, pages: &str) -> Result<()> {
        let path = std::path::absolute(path)?;
        let id = self.ensure_session().await?;
        let label = crate::media::file_name(&path);
        self.say(format!("Attaching {label}"));
        let params = json!({"session": id, "path": path, "pages": if pages == "full" { "" } else { pages }, "full": pages == "full"});
        self.attach_call(label, path.display().to_string(), params);
        Ok(())
    }

    fn attach_call(&self, label: String, path: String, params: Value) {
        let (client, done) = (self.client.clone(), self.done.clone());
        tokio::spawn(async move {
            let result = client.call("attach", params).await;
            let _ = done.send(Done::Attached { label, path, result });
        });
    }

    /// Text from the clipboard or a terminal paste goes to whatever is being typed in.
    async fn insert(&mut self, text: String) -> Result<()> {
        match (&mut self.gate, &mut self.overlay) {
            (Some(g), _) => g.input.insert(text.trim()),
            (_, Overlay::Write(w)) => w.input.insert(&text.replace('\r', "\n")),
            (_, Overlay::Prompt(p)) => p.input.insert(text.trim()),
            (_, Overlay::Pick(p)) => {
                p.query.insert(text.trim());
                p.shown = fuzzy(&p.query.text, &p.items);
            }
            _ if self.profiles.is_some() => {}
            _ => return self.paste(text).await,
        }
        Ok(())
    }

    async fn paste(&mut self, text: String) -> Result<()> {
        if let Some(path) = pasted_path(&text) {
            return self.attach(&path, "").await;
        }
        if text.chars().count() > 2000 {
            let label = format!("pasted text, {} lines", text.lines().count());
            let tokens = crate::context::rough_tokens(&text);
            self.chips.push(Chip { label, tokens, parts: vec![Part::Document { name: "pasted text".into(), text }] });
        } else {
            self.input.insert(&text);
            self.draft_dirty = Some(Instant::now());
        }
        Ok(())
    }

    fn copy(&mut self, text: String, what: &str) {
        if text.is_empty() {
            return;
        }
        clipboard::write(&text);
        self.say(format!("Copied {what}"));
        let after = self.cfg.security.clipboard_clear_seconds;
        if after > 0 {
            tokio::spawn(async move {
                tokio::time::sleep(Duration::from_secs(after)).await;
                let _ = tokio::task::spawn_blocking(move || clipboard::clear(&text)).await;
            });
        }
    }

    /// The selected text as it was written: wrapped lines joined again, rails and frames left out.
    fn selected_text(&self) -> Option<String> {
        let ((r0, c0), (r1, c1)) = self.selection_range()?;
        Some(text_between(&self.rows, (r0, c0), (r1, c1)))
    }

    /// Open or close the section at a row. The cursor ends up on its header.
    fn toggle(&mut self, row: usize) -> bool {
        let Some((key, head)) = self.rows.locate(row).and_then(|(block, i)| {
            let here = block.doc.rows[i].fold.clone();
            // Anywhere else in a message, the first section is meant.
            let (key, _) = here.or_else(|| block.doc.rows.iter().find_map(|r| r.fold.clone()))?;
            let head = block.doc.rows.iter().position(|r| r.fold.as_ref().is_some_and(|f| f.1 && f.0 == key))?;
            Some((key, row - i + head))
        }) else {
            return false;
        };
        let open = self.rows.row(head).is_some_and(|r| r.line.spans.first().is_some_and(|s| s.content.starts_with('▾')));
        self.folds.insert(key.to_string(), !open);
        if &*key != "live" {
            self.follow = false;
            self.cursor = head;
            self.scroll = self.scroll.min(head);
            if !self.reduced {
                self.fold_anim = Some((key.to_string(), Instant::now(), !open));
            }
        }
        true
    }

    // Actions

    async fn act(&mut self, name: &str, arg: &str) -> Result<()> {
        let previous = std::mem::replace(&mut self.last_key, (ACTIONS.iter().find(|a| a.name == name).map(|a| a.name), Instant::now()));
        let twice = previous.0 == Some(name) && previous.1.elapsed() < Duration::from_millis(1500);
        let id = self.session_id();
        let number = self.number.take();
        let half = (self.areas.transcript.height / 2) as usize;
        match name {
            "quit" => self.quit = true,
            "detach" => (self.quit, self.detach) = (true, true),
            "stop" => {
                if self.busy() {
                    self.send("cancel", json!({"session": id}), "");
                    self.say("Stopping");
                } else {
                    self.say("Nothing is running");
                }
            }
            "mode" => {
                let next = match (arg, self.mode) {
                    ("", Mode::Default) => Mode::Plan,
                    ("", Mode::Plan) if self.yeeted => Mode::Yeet,
                    ("", _) => Mode::Default,
                    (name, _) => serde_json::from_value(json!(name)).map_err(|_| anyhow::anyhow!("use /mode default, /mode plan or /mode yeet"))?,
                };
                self.set_mode(next);
            }
            "plan" | "yeet" => {
                self.set_mode(if name == "plan" { Mode::Plan } else { Mode::Yeet });
                if !arg.is_empty() {
                    Box::pin(self.submit_text(arg)).await?;
                }
            }
            "go" => {
                self.set_mode(if arg == "yeet" { Mode::Yeet } else { Mode::Default });
                Box::pin(self.submit_text("Go ahead and carry out the plan.")).await?;
            }
            "cd" => {
                let dir = expand(if arg.is_empty() { "~" } else { arg.trim_matches(['"', '\'']) }).canonicalize().with_context(|| format!("there is no folder {arg}"))?;
                std::env::set_current_dir(&dir).with_context(|| format!("cannot work in {}", dir.display()))?;
                (self.cwd_open, self.cwd) = (opens(&self.cfg, &dir), dir);
                let shown = view::tilde(&self.cwd.display().to_string());
                self.say(if self.cwd_open || self.mode == Mode::Yeet {
                    format!("Working in {shown}")
                } else {
                    format!("Working in {shown}, which is too wide to open by itself. The model asks for folders inside it")
                });
            }
            "allow" if arg.is_empty() => self.say("Add a folder: /allow ~/Projects/thing, or with always at the end"),
            "allow" => {
                let (path, always) = arg.strip_suffix(" always").map_or((arg, false), |p| (p.trim(), true));
                let dir = expand(path.trim_matches(['"', '\''])).canonicalize().with_context(|| format!("there is no folder {path}"))?;
                let shown = view::tilde(&dir.display().to_string());
                if always {
                    let mut roots = self.cfg.tools.roots.clone();
                    if !roots.contains(&shown) {
                        roots.push(shown.clone());
                    }
                    Config::set(&self.paths, "config.toml", &["tools", "roots"], toml::Value::Array(roots.into_iter().map(Into::into).collect()))?;
                    self.reload_config()?;
                    self.say(format!("{shown} is open to every chat from the next message"));
                } else {
                    let id = self.ensure_session().await?;
                    self.send("folder.open", json!({"session": id, "path": dir}), &format!("{shown} is open to this chat"));
                }
            }
            "profiles" | "prompt" => {
                let current = self.profile_name();
                profiles::open(self, (name == "prompt").then_some(current.as_str()));
            }
            "copy-selection" => match self.selected_text() {
                Some(text) => {
                    self.clear_selection();
                    self.copy(text, "selection");
                }
                None => self.say("Drag over text to select it first"),
            },
            "panic-lock" if !twice => self.say("Press Ctrl+L again to lock"),
            "panic-lock" | "lock" => {
                self.lock_screen(false);
                self.send("lock", json!({}), "");
            }
            "help" => self.overlay = Overlay::Text { title: "Keys".into(), text: view::help(self), scroll: 0 },
            "palette" => {
                let mut items: Vec<Item> = Vec::new();
                for a in ACTIONS.iter().filter(|a| a.name != "palette" && a.scope != Scope::Sidebar) {
                    if ["up", "down", "top", "bottom", "page-up", "page-down"].contains(&a.name) || items.iter().any(|i| i.value == a.name) {
                        continue;
                    }
                    let key = self.keymap.key_for(a.scope, a.name);
                    items.push(Item { label: format!("{}  {}", a.name, a.about), detail: key, value: a.name.into() });
                }
                self.pick("Commands", "palette", items);
            }
            "new" => {
                self.save_draft().await;
                self.view = None;
                self.input.take();
                self.chips.clear();
                self.editing = None;
                (self.focus, self.follow) = (Focus::Input, true);
                self.profile = self.cfg.session.default_profile.clone();
                self.forget_live();
                self.ctx = Config::profile(&self.paths, &self.profile)?.ctx;
            }
            "sidebar" => {
                self.sidebar = !self.sidebar;
                if !self.sidebar && self.focus == Focus::Sidebar {
                    self.focus = Focus::Input;
                }
            }
            "search" => self.pick("Search every chat", "search", vec![]),
            "editor" => self.open_editor = Some(Outside::Message),
            "attach" if arg.is_empty() => {
                self.pick("Attach a file", "file", vec![]);
                let done = self.done.clone();
                tokio::task::spawn_blocking(move || {
                    let _ = done.send(Done::Files(files_below(Path::new("."), 20_000)));
                });
            }
            "attach" => {
                // The last word may be a page range or "full", unless the whole text is a file name.
                let whole = expand(arg.trim_matches(['"', '\'']));
                match arg.rsplit_once(' ') {
                    Some((path, extra)) if !whole.exists() => self.attach(&expand(path.trim_matches(['"', '\''])), extra).await?,
                    _ => self.attach(&whole, "").await?,
                }
            }
            "paste" => match tokio::task::spawn_blocking(clipboard::read).await? {
                Clip::Image(data) => {
                    let id = self.ensure_session().await?;
                    self.attach_call("clipboard image".into(), String::new(), json!({"session": id, "name": "clipboard.png", "data": B64.encode(data)}));
                }
                Clip::Text(text) => self.paste(text).await?,
                Clip::Empty => self.say("The clipboard is empty"),
            },
            "screenshot" => {
                let data = tokio::task::spawn_blocking(clipboard::screenshot).await??;
                let id = self.ensure_session().await?;
                self.attach_call("screenshot".into(), String::new(), json!({"session": id, "name": "screenshot.png", "data": B64.encode(data)}));
            }
            "model" if arg.is_empty() => {
                let now = self.profile_name();
                let items = Config::profile_names(&self.paths)
                    .into_iter()
                    .map(|n| {
                        let detail = Config::profile(&self.paths, &n).map_or_else(|e| format!("{e:#}"), |p| format!("{:?}, {}", p.engine, view::tokens(p.ctx)));
                        Item { label: if n == now { format!("{n}  (current)") } else { n.clone() }, detail, value: n }
                    })
                    .collect();
                self.pick("Model profile", "model", items);
            }
            "model" => {
                self.ctx = Config::profile(&self.paths, arg)?.ctx;
                self.profile = arg.into();
                if id.is_some() {
                    self.send("session.update", json!({"session": id, "profile": arg}), &format!("{arg} answers from the next message"));
                }
            }
            "think" => {
                let id = self.ensure_session().await?;
                let next = match (arg, self.view.as_ref().map(|v| v.session.think.as_str())) {
                    ("", Some("high")) => "low",
                    ("", Some("low")) => "off",
                    ("", _) => "high",
                    (arg, _) => arg,
                };
                self.send("session.update", json!({"session": id, "think": next}), &format!("Thinking: {next}"));
            }
            "compact" if arg.is_empty() => self.send("compact", json!({"session": id.context("no chat is open")?}), ""),
            "compact" => {
                let on = arg == "on";
                let text = if on { "This chat compacts by itself" } else { "Only /compact shortens this chat now" };
                self.send("session.update", json!({"session": id.context("no chat is open")?, "auto_compact": on}), text);
            }
            "summary" => {
                let found = self.view.as_ref().and_then(|v| v.compactions.iter().rev().find(|c| c.kind == "summary"));
                let text = found.map_or("Nothing has been summarised in this chat.".to_string(), |c| c.summary.clone());
                self.overlay = Overlay::Text { title: "Summary of older turns".into(), text, scroll: 0 };
            }
            "tools" => {
                let list = self.client.call("tools", json!({"scope": self.reach()})).await?;
                let row = |t: &Value| format!("{:<16} {:<6} {}\n", t["name"].as_str().unwrap_or(""), t["permission"].as_str().unwrap_or(""), t["about"].as_str().unwrap_or(""));
                let text = list.as_array().into_iter().flatten().map(row).collect();
                self.overlay = Overlay::Text { title: format!("Tools in {} mode", format!("{:?}", self.mode).to_lowercase()), text, scroll: 0 };
            }
            "export" | "import" if arg.is_empty() => self.say(format!("Add a file name: /{name} ~/chat.age")),
            "export" => {
                id.context("no chat is open")?;
                let path = std::path::absolute(expand(arg))?.display().to_string();
                if path.ends_with(".md") || path.ends_with(".json") {
                    self.prompt("Write a readable file?", "Anyone who gets it can read it. Type yes to continue.", "export-plain", &path, "", false);
                } else {
                    self.prompt("Passphrase for the export", "You need it to import the file again.", "export", &path, "", true);
                }
            }
            "import" => {
                let path = std::path::absolute(expand(arg))?.display().to_string();
                self.prompt("Passphrase of the file", "Leave it empty for a readable export.", "import", &path, "", true);
            }
            "theme" if arg.is_empty() => {
                let items = theme::names(&self.paths).into_iter().map(|n| Item { label: n.clone(), detail: String::new(), value: n }).collect();
                self.pick("Theme", "theme", items);
            }
            "theme" => self.picked("theme", arg.into()).await?,
            "rename" => {
                let title = self.view.as_ref().context("no chat is open")?.session.title.clone();
                if arg.is_empty() {
                    self.prompt("Rename this chat", "Enter saves, Esc cancels", "rename", "", &title, false);
                } else {
                    self.answered("rename", "", arg.into()).await?;
                }
            }
            "tag" => {
                let tags: Vec<&str> = arg.split_whitespace().map(|t| t.trim_start_matches('#')).collect();
                self.send("session.update", json!({"session": id.context("no chat is open")?, "tags": tags}), "Tags saved; filter the list by tag with /");
            }
            "star" | "archive" => {
                let s = &self.view.as_ref().context("no chat is open")?.session;
                let params = if name == "star" { json!({"session": s.id, "pinned": !s.pinned}) } else { json!({"session": s.id, "archived": !s.archived}) };
                self.send("session.update", params, "");
            }
            "delete" => {
                id.context("no chat is open")?;
                self.prompt("Delete this chat and its files?", "This cannot be undone. Type delete to confirm.", "delete", "", "", false);
            }
            "tree" => {
                let all: Vec<Message> = self.client.get("session.tree", json!({"session": id.context("no chat is open")?})).await?;
                let current: HashSet<String> = self.view.iter().flat_map(|v| v.messages.iter().map(|m| m.id.clone())).collect();
                self.pick("Branches", "tree", tree_items(&all, &current));
            }
            "unload" => self.send("engine.stop", json!({}), "Engine stopped"),
            "down" => self.move_cursor(self.cursor + 1),
            "up" => self.move_cursor(self.cursor.saturating_sub(1)),
            "page-down" => self.move_cursor(self.cursor + half),
            "page-up" => self.move_cursor(self.cursor.saturating_sub(half)),
            "top" if twice => self.move_cursor(0),
            "top" => {}
            "bottom" => self.move_cursor(usize::MAX),
            "next-message" | "previous-message" => {
                let at = self.rows.message_at(self.cursor).unwrap_or(0);
                let to = if name == "next-message" { at + 1 } else { at.saturating_sub(1) };
                if let Some(row) = self.rows.start_of(to) {
                    self.move_cursor(row);
                }
            }
            "select" => self.select = if self.select.is_some() { None } else { self.column = 0; Some((self.cursor, 0)) },
            "copy" | "copy-plain" => {
                if let Some(text) = self.selected_text() {
                    self.clear_selection();
                    self.copy(text, "selection");
                    return Ok(());
                }
                let at = self.rows.message_at(self.cursor);
                let codes = self.rows.blocks.iter().find(|b| b.message == at && at.is_some()).map(|b| b.doc.codes.clone()).unwrap_or_default();
                if let Some(n) = number {
                    if name == "copy-plain" {
                        self.copy(codes.join("\n\n"), "all code");
                    } else {
                        let code = codes.get(n - 1).with_context(|| format!("this message has {} code blocks", codes.len()))?.clone();
                        self.copy(code, &format!("block {n}"));
                    }
                } else if let Some(text) = self.selected().map(Message::text) {
                    let plain = || {
                        let mut rows = view::Rows::default();
                        rows.add(Rc::new(view::Block_ { doc: markdown::render(&text, 10_000, &self.theme, false), message: None }));
                        text_between(&rows, (0, 0), (rows.total.saturating_sub(1), usize::MAX - 1))
                    };
                    let text = if name == "copy-plain" { plain() } else { text };
                    self.copy(text, "message");
                }
            }
            "thinking" => {
                self.show_thinking = !self.show_thinking;
                self.folds.remove("live");
                for m in self.view.iter().flat_map(|v| &v.messages) {
                    for (i, _) in m.parts.iter().enumerate().filter(|(_, p)| matches!(p, Part::Reasoning { .. })) {
                        self.folds.remove(&format!("{}/{i}", m.id));
                    }
                }
                self.say(if self.show_thinking { "Thinking stays open" } else { "Thinking is folded; the newest lines show while it thinks" });
            }
            "expand" => {
                if !self.toggle(self.cursor) {
                    self.say("There is nothing to open in this message");
                }
            }
            "edit" => {
                let m = self.selected().filter(|m| m.role == Role::User).context("only your own messages can be edited")?.clone();
                // Attachments carry over as one chip that can be removed.
                let typed = matches!(m.parts.last(), Some(Part::Text { .. }));
                let kept: Vec<Part> = m.parts[..m.parts.len() - usize::from(typed)].to_vec();
                self.input.set(if let Some(Part::Text { text }) = m.parts.last() { text.clone() } else { String::new() });
                self.chips.clear();
                if !kept.is_empty() {
                    self.chips.push(Chip { label: "its attachments".into(), tokens: crate::media::parts_tokens(&kept), parts: kept });
                }
                (self.editing, self.focus) = (Some(m.id), Focus::Input);
            }
            "regenerate" => {
                let m = self.selected().context("select a reply first")?.id.clone();
                self.send("regenerate", json!({"session": id, "message": m, "scope": self.reach()}), "");
            }
            "previous-branch" | "next-branch" => {
                let at = self.rows.message_at(self.cursor).context("select a message first")?;
                let v = self.view.as_ref().context("no chat is open")?;
                let m = v.messages[..=at].iter().rev().find(|m| v.siblings.contains_key(&m.id)).context("there is only one version here")?.id.clone();
                let step = if name == "next-branch" { 1 } else { -1 };
                self.send("session.sibling", json!({"session": id, "message": m, "step": step}), "");
            }
            "branch" => {
                let m = self.selected().context("select a message first")?.id.clone();
                self.send("session.branch", json!({"session": id, "message": m}), "The next message starts a new branch here");
                self.focus = Focus::Input;
            }
            "pin" => {
                let (m, pinned) = self.selected().map(|m| (m.id.clone(), m.pinned)).context("select a message first")?;
                self.client.call("message.pin", json!({"message": m, "pinned": !pinned})).await?;
                let _ = self.done.send(Done::Reload);
            }
            _ => self.fail(format!("there is no command /{name}")),
        }
        Ok(())
    }

    /// The place in the transcript under the mouse.
    fn spot(&self, column: u16, row: u16) -> (usize, usize) {
        let area = self.areas.transcript;
        let y = row.clamp(area.y, area.bottom().saturating_sub(1)) - area.y;
        let x = if row < area.y { 0 } else { column.saturating_sub(area.x).min(area.width.saturating_sub(1)) };
        ((self.scroll + y as usize).min(self.rows.total.saturating_sub(1)), x as usize)
    }

    /// Move the end of a mouse selection, and scroll when the pointer is past the edge.
    fn drag_on(&mut self) {
        let Some(d) = &self.drag else { return };
        let (anchor, edge, (x, y)) = (d.anchor, d.edge, d.mouse);
        if edge != 0 {
            self.scroll_by(edge);
        }
        self.follow = false;
        self.select = Some(anchor);
        (self.cursor, self.column) = self.spot(x, y);
    }

    async fn on_mouse(&mut self, m: event::MouseEvent) -> Result<()> {
        if self.gate.is_some() || !matches!(self.overlay, Overlay::None) {
            return Ok(());
        }
        if self.profiles.is_some() {
            return profiles::on_mouse(self, m);
        }
        let at = Position::new(m.column, m.row);
        let area = self.areas.transcript;
        match m.kind {
            MouseEventKind::ScrollUp | MouseEventKind::ScrollDown => {
                self.scroll_by(if m.kind == MouseEventKind::ScrollUp { -3 } else { 3 });
                if self.drag.is_some() {
                    self.drag_on();
                }
            }
            MouseEventKind::Down(MouseButton::Left) => {
                if self.areas.sidebar.contains(at) {
                    self.focus = Focus::Sidebar;
                    if let Some(Some(i)) = self.areas.side_rows.get((m.row - self.areas.sidebar.y) as usize).copied() {
                        self.side_index = i;
                        if let Some(id) = self.shown_sessions().get(i).map(|s| s.id.clone()) {
                            self.open(&id, None).await?;
                        }
                    }
                } else if self.areas.input.contains(at) {
                    self.focus = Focus::Input;
                } else if area.contains(at) && self.rows.total > 0 {
                    let again = self.click.1 == (m.column, m.row) && self.click.2.elapsed() < Duration::from_millis(400);
                    self.click = (if again { self.click.0 % 3 + 1 } else { 1 }, (m.column, m.row), Instant::now());
                    self.select = None;
                    let spot = self.spot(m.column, m.row);
                    let range = match self.click.0 {
                        2 => word_at(&self.rows, spot),
                        3 => Some(line_at(&self.rows, spot.0)),
                        _ => None,
                    };
                    self.drag = Some(Drag { anchor: range.map_or(spot, |r| r.0), moved: range.is_some(), edge: 0, mouse: (m.column, m.row) });
                    if let Some((from, to)) = range {
                        self.follow = false;
                        self.select = Some(from);
                        (self.cursor, self.column) = to;
                    }
                }
            }
            MouseEventKind::Drag(MouseButton::Left) => {
                if let Some(d) = &mut self.drag {
                    d.mouse = (m.column, m.row);
                    d.edge = if m.row < area.y { -1 } else { isize::from(m.row >= area.bottom()) };
                    d.moved = true;
                    self.drag_on();
                }
            }
            MouseEventKind::Up(MouseButton::Left) => {
                let Some(d) = self.drag.take() else { return Ok(()) };
                if d.moved {
                    if self.cfg.ui.copy_on_select
                        && let Some(text) = self.selected_text()
                    {
                        self.copy(text, "selection");
                    }
                    return Ok(());
                }
                // A plain click: open a section, copy a code block, or put the cursor there.
                let row = d.anchor.0;
                let found = self.rows.locate(row).map(|(b, i)| {
                    let r = &b.doc.rows[i];
                    (r.fold.as_ref().is_some_and(|f| f.1), r.code.and_then(|c| b.doc.codes.get(c)).cloned())
                });
                match found {
                    Some((true, _)) => drop(self.toggle(row)),
                    Some((_, Some(code))) => self.copy(code, "code block"),
                    // The focus stays, so typing after a click still goes to the message box. Tab goes to this row.
                    _ => self.move_cursor(row),
                }
            }
            _ => {}
        }
        Ok(())
    }

    fn load_images(&mut self) {
        for id in std::mem::take(&mut self.wanted_images) {
            self.images.insert(id.clone(), None);
            let Some(picker) = self.picker.clone().filter(|_| self.cfg.ui.images) else { continue };
            let (client, done) = (self.client.clone(), self.done.clone());
            let width = self.areas.transcript.width.min(40);
            tokio::spawn(async move {
                let Ok(v) = client.call("blob", json!({"id": id})).await else { return };
                let made = tokio::task::spawn_blocking(move || {
                    let img = image::load_from_memory(&B64.decode(v.as_str()?).ok()?).ok()?;
                    picker.new_protocol(img, ratatui::layout::Size::new(width, 10), ratatui_image::Resize::Fit(None)).ok()
                });
                let _ = done.send(Done::Image(id, made.await.ok().flatten()));
            });
        }
    }

    /// True while something on screen moves by itself.
    fn moving(&self) -> bool {
        !self.effects.is_empty() || !self.busy_sessions.is_empty() || self.gate.as_ref().is_some_and(|g| g.working)
    }

    /// True while something on screen needs smooth frames.
    fn gliding(&self) -> bool {
        self.busy() || self.fold_anim.is_some() || self.drag.as_ref().is_some_and(|d| d.edge != 0) || (self.overlay_open && self.overlay_since.elapsed() < view::UNFOLD_TIME)
    }
}

/// Whether a folder is opened to the tools just by working in it.
fn opens(cfg: &Config, dir: &Path) -> bool {
    let reach = Reach { cwd: Some(dir.into()), ..Default::default() };
    crate::tools::scoped(cfg, &reach, &[]).tools.roots.first().is_some_and(|r| Path::new(r) == dir.canonicalize().unwrap_or_default())
}

fn text_between(rows: &view::Rows, (r0, c0): (usize, usize), (r1, c1): (usize, usize)) -> String {
    use unicode_width::UnicodeWidthChar;
    let mut out = String::new();
    let mut first = true;
    for r in r0..=r1 {
        let Some(row) = rows.row(r) else { break };
        if row.skip == markdown::DRAWN {
            continue;
        }
        let from = if r == r0 { c0 } else { 0 }.max(row.skip as usize);
        let to = if r == r1 { c1 } else { usize::MAX };
        if !first && !row.soft {
            out.truncate(out.trim_end_matches(' ').len());
            out.push('\n');
        }
        first = false;
        let mut at = 0;
        out.extend(row.line.spans.iter().flat_map(|s| s.content.chars()).filter(|c| {
            let here = at;
            at += c.width().unwrap_or(0);
            here >= from && here <= to
        }));
    }
    out.trim_end().to_string()
}

type Range = ((usize, usize), (usize, usize));

/// The word, path or address under the mouse.
fn word_at(rows: &view::Rows, (row, column): (usize, usize)) -> Option<Range> {
    use unicode_width::UnicodeWidthChar;
    let r = rows.row(row).filter(|r| r.skip != markdown::DRAWN)?;
    let mut at = 0;
    let cells: Vec<(usize, char)> = r.line.spans.iter().flat_map(|s| s.content.chars()).map(|c| { let here = at; at += c.width().unwrap_or(0); (here, c) }).collect();
    let hit = cells.iter().rposition(|c| c.0 <= column)?;
    let inside = |i: usize| cells[i].0 >= r.skip as usize && (cells[i].1.is_alphanumeric() || "_-./~:@".contains(cells[i].1));
    if column >= at || !inside(hit) {
        return None;
    }
    let from = (0..=hit).rev().take_while(|i| inside(*i)).last()?;
    let to = (hit..cells.len()).take_while(|i| inside(*i)).last()?;
    Some(((row, cells[from].0), (row, cells[to].0)))
}

/// The whole line at a row, including the rows it was wrapped onto.
fn line_at(rows: &view::Rows, row: usize) -> Range {
    let soft = |r: usize| rows.row(r).is_some_and(|r| r.soft);
    let from = (0..=row).rev().find(|r| !soft(*r)).unwrap_or(row);
    let to = (row + 1..rows.total).take_while(|r| soft(*r)).last().unwrap_or(row);
    ((from, 0), (to, rows.row(to).map_or(0, |r| r.line.width())))
}

/// Apply a key to a text field. False if the key means nothing here.
fn edit(e: &mut Editor, k: KeyEvent) -> bool {
    let (ctrl, alt) = (k.modifiers.contains(KeyModifiers::CONTROL), k.modifiers.contains(KeyModifiers::ALT));
    match k.code {
        KeyCode::Char('a') if ctrl => e.home(),
        KeyCode::Char('w') if ctrl => e.delete_word(),
        KeyCode::Char('u') if ctrl => e.delete_to_start(),
        KeyCode::Char('b') if alt => e.word_left(),
        KeyCode::Char('f') if alt => e.word_right(),
        KeyCode::Char(c) if !ctrl && !alt => e.insert(c.encode_utf8(&mut [0; 4])),
        KeyCode::Left if ctrl => e.word_left(),
        KeyCode::Right if ctrl => e.word_right(),
        KeyCode::Left => e.left(),
        KeyCode::Right => e.right(),
        KeyCode::Home => e.home(),
        KeyCode::End => e.end(),
        KeyCode::Backspace if ctrl || alt => e.delete_word(),
        KeyCode::Backspace => e.backspace(),
        KeyCode::Delete => e.delete(),
        _ => return false,
    }
    true
}

fn files_below(root: &Path, limit: usize) -> Vec<String> {
    let mut out = Vec::new();
    let mut queue = std::collections::VecDeque::from([root.to_path_buf()]);
    while let Some(dir) = queue.pop_front() {
        for e in std::fs::read_dir(&dir).into_iter().flatten().flatten() {
            let name = e.file_name().to_string_lossy().into_owned();
            let Ok(kind) = e.file_type() else { continue };
            if name.starts_with('.') || ["node_modules", "target", "__pycache__"].contains(&name.as_str()) {
                continue;
            }
            if kind.is_dir() {
                queue.push_back(e.path());
            } else if out.len() < limit {
                out.push(e.path().strip_prefix(root).unwrap_or(&e.path()).display().to_string());
            } else {
                return out;
            }
        }
    }
    out
}

/// User and assistant messages as an indented list. Only forks add a level.
fn tree_items(all: &[Message], current: &HashSet<String>) -> Vec<Item> {
    let mut children: HashMap<Option<&str>, Vec<&Message>> = HashMap::new();
    for m in all {
        children.entry(m.parent.as_deref()).or_default().push(m);
    }
    let mut out = Vec::new();
    let mut stack: Vec<(&Message, usize)> = children.get(&None).into_iter().flatten().rev().map(|m| (*m, 0)).collect();
    while let Some((m, depth)) = stack.pop() {
        if m.role != Role::Tool {
            let text = m.text().lines().next().unwrap_or("").to_string();
            let text = if text.is_empty() { "(tool calls)".into() } else { text };
            let mark = if current.contains(&m.id) { "●" } else { "○" };
            let who = if m.role == Role::User { "you" } else { "lostra" };
            out.push(Item { label: format!("{}{mark} {}", "  ".repeat(depth), view::clip_width(&text, 70)), detail: who.into(), value: m.id.clone() });
        }
        let next = children.get(&Some(m.id.as_str())).map_or(&[][..], Vec::as_slice);
        let deeper = depth + usize::from(next.len() > 1);
        stack.extend(next.iter().rev().map(|c| (*c, deeper)));
    }
    out
}

/// Run $EDITOR on some text. The file lives on tmpfs and is removed afterwards.
fn external_editor(paths: &Paths, text: &str, suffix: &str) -> Result<String> {
    let path = paths.runtime.join(format!("edit-{}.{suffix}", crate::store::new_id()));
    write_private(&path, text.as_bytes())?;
    let set = ["VISUAL", "EDITOR"].iter().filter_map(|v| std::env::var(v).ok()).find(|v| !v.trim().is_empty());
    let installed = |name: &&str| std::env::split_paths(&std::env::var_os("PATH").unwrap_or_default()).any(|d| d.join(name).is_file());
    let editor = set.or_else(|| ["nvim", "vim", "vi", "nano"].iter().find(|e| installed(e)).map(|e| e.to_string()));
    let editor = editor.context("no editor was found; set $EDITOR")?;
    let status = std::process::Command::new("sh").arg("-c").arg(format!("{editor} \"$1\"")).arg("sh").arg(&path).status();
    let result = std::fs::read_to_string(&path);
    let _ = std::fs::remove_file(&path);
    anyhow::ensure!(status?.success(), "{editor} did not finish normally; nothing was changed");
    Ok(result?)
}

fn enter_screen() -> Result<()> {
    terminal::enable_raw_mode()?;
    let mut out = std::io::stdout();
    execute!(out, terminal::EnterAlternateScreen, event::EnableBracketedPaste, event::EnableMouseCapture)?;
    // Lets Shift+Enter arrive as its own key where the terminal can do that.
    let _ = execute!(out, event::PushKeyboardEnhancementFlags(event::KeyboardEnhancementFlags::DISAMBIGUATE_ESCAPE_CODES));
    Ok(())
}

fn leave_screen() {
    let mut out = std::io::stdout();
    let _ = execute!(out, event::PopKeyboardEnhancementFlags);
    let _ = execute!(out, event::DisableMouseCapture, event::DisableBracketedPaste, terminal::LeaveAlternateScreen, crossterm::cursor::Show);
    let _ = terminal::disable_raw_mode();
}

struct Screen;
impl Drop for Screen {
    fn drop(&mut self) {
        leave_screen();
    }
}

pub async fn run(paths: Paths, client: Client, mut events: mpsc::UnboundedReceiver<Event>, profile: Option<String>, mode: Mode) -> Result<()> {
    // The daemon unloads the model when the last window is gone, so it has to know that this is one.
    if client.call("window.open", json!({})).await.is_err() {
        anyhow::bail!("lostrad is still running an older version. Restart it with: systemctl --user restart lostrad");
    }
    let (tx, mut done) = mpsc::unbounded_channel();
    let mut app = App::new(paths, client, tx, profile, mode)?;
    let hook = std::panic::take_hook();
    std::panic::set_hook(Box::new(move |info| {
        leave_screen();
        hook(info);
    }));
    enter_screen()?;
    let guard = Screen;
    app.enhanced = terminal::supports_keyboard_enhancement().unwrap_or(false);
    if app.cfg.ui.images {
        app.picker = Some(ImagePicker::from_query_stdio().unwrap_or_else(|_| ImagePicker::halfblocks()));
    }
    let mut screen = ratatui::Terminal::new(ratatui::backend::CrosstermBackend::new(std::io::stdout()))?;
    let mut keys = EventStream::new();
    app.refresh().await?;
    let mut last = Instant::now();
    let mut polled = Instant::now() - Duration::from_secs(60);
    let mut slow = 0;
    while !app.quit {
        let step = last.elapsed();
        last = Instant::now();
        let phase = view::phase(&app).0;
        if std::mem::discriminant(&phase) != std::mem::discriminant(&app.phase) {
            app.phase_since = Instant::now();
        }
        app.phase = phase;
        let open = !matches!(app.overlay, Overlay::None);
        if open && !app.overlay_open {
            app.overlay_since = Instant::now();
        }
        app.overlay_open = open;
        if app.drag.as_ref().is_some_and(|d| d.edge != 0) {
            app.drag_on();
        }
        app.frame = (app.born.elapsed().as_millis() / 110) as usize;
        let _ = execute!(std::io::stdout(), terminal::BeginSynchronizedUpdate);
        screen.draw(|f| {
            view::draw(f, &mut app);
            let area = app.areas.transcript;
            let mut effects = std::mem::take(&mut app.effects);
            effects.retain_mut(|e| {
                e.process(step.min(Duration::from_millis(50)).into(), f.buffer_mut(), area);
                !e.done()
            });
            app.effects = effects;
        })?;
        let _ = execute!(std::io::stdout(), terminal::EndSynchronizedUpdate);
        // Over a slow connection, motion only adds lag.
        slow = if last.elapsed() > Duration::from_millis(80) { slow + 1 } else { 0 };
        if slow >= 5 && !app.reduced && std::env::var_os("SSH_CONNECTION").is_some() {
            app.reduced = true;
        }
        app.load_images();
        if polled.elapsed() > Duration::from_secs(5) {
            polled = Instant::now();
            let done = app.done.clone();
            tokio::spawn(async move {
                let _ = done.send(Done::Vram(crate::setup::vram().await));
            });
        }
        let wait = Duration::from_millis(match () {
            _ if !app.effects.is_empty() => 16,
            _ if app.gliding() && !app.reduced => 33,
            _ if app.moving() && !app.reduced => 110,
            _ => 1000,
        });
        let result = tokio::select! {
            input = keys.next() => match input {
                Some(Ok(Input::Key(k))) => app.on_key(k).await,
                Some(Ok(Input::Paste(text))) => app.insert(text).await,
                Some(Ok(Input::Mouse(m))) => app.on_mouse(m).await,
                Some(Ok(_)) => Ok(()),
                _ => break,
            },
            event = events.recv() => {
                let Some(event) = event else { anyhow::bail!("lostrad stopped; start lostra again") };
                let mut result = app.on_event(event).await;
                // Take everything that is already waiting, so fast streams do not redraw per token.
                while let Ok(event) = events.try_recv() {
                    result = result.and(app.on_event(event).await);
                }
                if app.effects.is_empty() && app.busy() {
                    tokio::time::sleep(Duration::from_millis(25)).await;
                }
                result
            }
            Some(d) = done.recv() => app.on_done(d).await,
            _ = tokio::time::sleep(wait) => Ok(()),
        };
        if let Err(e) = result {
            app.fail(e);
        }
        if app.notice.as_ref().is_some_and(|n| n.2.elapsed() > Duration::from_secs(if n.1 { 30 } else { 6 })) {
            app.notice = None;
        }
        if app.draft_dirty.is_some_and(|d| d.elapsed() > Duration::from_secs(1)) {
            app.save_draft().await;
        }
        if let Some(what) = app.open_editor.take() {
            let text = match (what, &app.overlay, app.approval()) {
                (Outside::Approval, _, Some(a)) => serde_json::to_string_pretty(&a.args)?,
                (Outside::Write, Overlay::Write(w), _) => w.input.text.clone(),
                _ => app.input.text.clone(),
            };
            drop(keys);
            leave_screen();
            let edited = external_editor(&app.paths, &text, if what == Outside::Approval { "json" } else { "md" });
            enter_screen()?;
            screen.clear()?;
            keys = EventStream::new();
            match (edited, what) {
                (Err(e), _) => app.fail(e),
                (Ok(text), Outside::Message) => {
                    app.input.set(text.trim_end().into());
                    app.draft_dirty = Some(Instant::now());
                }
                (Ok(text), Outside::Write) => {
                    if let Overlay::Write(w) = &mut app.overlay {
                        w.input.set(text.trim_end().into());
                    }
                }
                (Ok(text), Outside::Approval) => match (serde_json::from_str::<Value>(&text), app.approval()) {
                    (Ok(args @ Value::Object(_)), Some(a)) => app.send("approve", json!({"id": a.id, "allow": true, "args": args}), ""),
                    (_, Some(_)) => app.fail("those arguments are not a JSON object; nothing was run"),
                    _ => {}
                },
            }
        }
    }
    // Ctrl+C closes at once, so a text that was never sent has to survive it.
    if app.gate.is_none() && app.view.is_none() && !app.input.text.trim().is_empty() && !app.input.text.starts_with('/') && app.ensure_session().await.is_ok() {
        app.draft_dirty = Some(Instant::now());
    }
    app.save_draft().await;
    if app.detach {
        let _ = app.client.call("window.detach", json!({})).await;
    }
    drop(guard);
    if matches!(app.engine, State::Ready { .. } | State::Starting { .. }) {
        println!("{}", if app.detach { "The model keeps running. `lostra stop` frees its memory." } else { "Unloading the model." });
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pasted_paths_and_fuzzy_search() {
        let dir = tempfile::tempdir().unwrap();
        let file = dir.path().join("my file.png");
        std::fs::write(&file, "").unwrap();
        let raw = file.display().to_string();
        for text in [raw.clone(), format!("'{raw}'"), raw.replace(' ', "\\ "), format!("file://{}", raw.replace(' ', "%20"))] {
            assert_eq!(pasted_path(&text), Some(file.clone()), "{text}");
        }
        assert_eq!(pasted_path("/no/such/file"), None);
        assert_eq!(pasted_path("hello"), None);
        let items: Vec<Item> = ["src/main.rs", "README.md"].map(|l| Item { label: l.into(), detail: String::new(), value: l.into() }).into();
        assert_eq!(fuzzy("mnrs", &items), [0]);
        assert_eq!(fuzzy("", &items), [0, 1]);
    }

    fn dusk() -> Theme {
        theme::load(&crate::config::test_paths(tempfile::tempdir().unwrap().path()), "lostra-dusk").unwrap()
    }

    #[test]
    fn selected_text_is_what_was_written() {
        let text = "One paragraph that is long enough to wrap over more than one row.\n\n- an item that also has to wrap somewhere\n\n```sh\necho 'a long command that wraps too' --flag\n  indented\n```\n\nlast";
        let mut rows = view::Rows::default();
        rows.add(Rc::new(view::Block_ { doc: markdown::render(text, 24, &dusk(), false), message: None }));
        let all = text_between(&rows, (0, 0), (rows.total - 1, 500));
        for want in ["One paragraph that is long enough to wrap over more than one row.", "an item that also has to wrap somewhere", "echo 'a long command that wraps too' --flag\n  indented"] {
            assert!(all.contains(want), "{want:?} missing in {all:?}");
        }
        assert!(!all.contains(['│', '╭', '╰']) && all.ends_with("\n\nlast"), "{all:?}");

        assert_eq!(word_at(&rows, (0, 5)).map(|(a, b)| text_between(&rows, a, b)).as_deref(), Some("paragraph"));
        assert_eq!(word_at(&rows, (0, 3)), None, "between words");
        let (from, to) = line_at(&rows, 1);
        assert_eq!(text_between(&rows, from, to), "One paragraph that is long enough to wrap over more than one row.");
    }

    #[test]
    fn sections_open_and_close() {
        let t = dusk();
        let m = |role, parts| Message::new("s", None, role, parts);
        let call = m(Role::Assistant, vec![Part::Reasoning { text: "hm\nyes".into(), secs: 3.0 }, Part::ToolCall { id: "1".into(), name: "shell".into(), args: r#"{"command":"ls -l"}"#.into() }]);
        let result = |ok, text: &str| m(Role::Tool, vec![Part::ToolResult { id: "1".into(), name: "shell".into(), text: text.into(), ok, handle: None }]);
        let args = HashMap::from([("1", r#"{"command":"ls -l"}"#)]);
        let draw = |m: &Message, open: bool, answered: &HashSet<&str>| {
            let look = view::Look { t: &t, width: 60, sibling: None, open: &|_, _| open, args: &args, answered, show_thinking: false, tight: false, busy: false };
            view::message_block(m, &look).rows.iter().map(|r| r.line.to_string()).collect::<Vec<_>>().join("\n")
        };
        let (none, one) = (HashSet::new(), HashSet::from(["1"]));
        assert_eq!(draw(&call, false, &one), "▸ Thought for 3s\n");
        assert_eq!(draw(&call, true, &one), "▾ Thought for 3s\n  hm\n  yes\n");
        let unanswered = draw(&call, false, &none);
        assert!(unanswered.contains("shell  ls -l") && unanswered.contains("did not run"), "{unanswered}");
        let head = |mark: &str, sum: &str| format!("{:<width$}{sum}\n", format!("{mark} ✓ shell  ls -l"), width = 60 - sum.len());
        assert_eq!(draw(&result(true, "a\nb"), false, &one), head("▸", "2 lines"));
        assert_eq!(draw(&result(true, "a\nb"), true, &one), head("▾", "2 lines") + "  $ ls -l\n  a\n  b\n");
        assert!(draw(&result(false, "boom\nmore"), false, &one).contains("failed\n  boom"), "a failure shows its reason while closed");
    }

    #[test]
    fn thoughts_and_answers_do_not_touch() {
        let t = dusk();
        let m = Message::new("s", None, Role::Assistant, vec![Part::Reasoning { text: "hm".into(), secs: 3.0 }, Part::Text { text: "Answer\n\n```\ncode\n```".into() }]);
        let (args, answered) = Default::default();
        let look = view::Look { t: &t, width: 40, sibling: None, open: &|_, _| true, args: &args, answered: &answered, show_thinking: false, tight: false, busy: false };
        let rows = view::message_block(&m, &look).rows;
        let seen: Vec<(String, Option<markdown::Fill>)> = rows.iter().map(|r| (r.line.to_string(), r.card.map(|c| c.fill))).collect();
        use markdown::Fill::{Body, Head};
        let want = [("▾ Thought for 3s", Some(Head)), ("  hm", Some(Body)), ("", None), ("Answer", None), ("╭ 1 text  ⧉ copy", Some(Body)), ("│ code", Some(Body)), ("╰", Some(Body)), ("", None)];
        assert_eq!(seen, want.map(|(s, f)| (s.to_string(), f)));
    }

    #[test]
    fn tree_indents_only_at_forks() {
        let m = |p: Option<&Message>, role, t: &str| Message::new("s", p.map(|m| m.id.clone()), role, vec![Part::Text { text: t.into() }]);
        let q = m(None, Role::User, "q");
        let a = m(Some(&q), Role::Assistant, "a");
        let b = m(Some(&q), Role::Assistant, "b");
        let q2 = m(Some(&a), Role::User, "q2");
        let labels: Vec<String> = tree_items(&[q, a, b, q2], &HashSet::new()).into_iter().map(|i| i.label).collect();
        assert_eq!(labels, ["○ q", "  ○ a", "  ○ q2", "  ○ b"]);
    }
}
