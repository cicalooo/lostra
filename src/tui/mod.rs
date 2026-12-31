//! The terminal interface. It only draws and sends requests; lostrad does the work.
mod commands;
mod editor;
mod hints;
mod keys;
mod markdown;
mod profiles;
mod select;
mod theme;
mod view;

use crate::client::Client;
use crate::clipboard::{self, Clip};
use crate::config::{Config, Mode, Paths, Scope as Reach, write_private};
use crate::engine::State;
use crate::extensions::{self, Extension};
use crate::proto::{Approval, Event};
use crate::store::{Compaction, Hit, Message, Part, Role, Session, now};
use anyhow::{Context, Result};
use base64::{Engine as _, prelude::BASE64_STANDARD as B64};
use crossterm::event::{
    self, Event as Input, EventStream, KeyCode, KeyEvent, KeyEventKind, KeyModifiers, MouseButton,
    MouseEventKind,
};
use crossterm::{execute, terminal};
use editor::Editor;
use futures_util::StreamExt;
use keys::{Keymap, Scope, combo};
use ratatui::layout::{Position, Rect};
use ratatui_image::picker::{Picker as ImagePicker, ProtocolType};
use select::{format_paths, fuzzy, line_at, pasted_path, pasted_paths, text_between, word_at};
use serde::Deserialize;
use serde_json::{Value, json};
use std::collections::{HashMap, HashSet};
use std::path::{Path, PathBuf};
use std::rc::Rc;
use std::time::{Duration, Instant};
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
    keyring_enrolled: bool,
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
    path: Option<PathBuf>,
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
    multi: Option<HashSet<usize>>,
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

#[derive(Clone, Copy, PartialEq, Eq)]
enum PromptScope {
    Chat,
    Profile,
    Shared,
    Rules,
}

impl PromptScope {
    const ALL: [Self; 4] = [Self::Chat, Self::Profile, Self::Shared, Self::Rules];
    fn next(self, back: bool) -> Self {
        let i = Self::ALL.iter().position(|s| *s == self).unwrap_or(0);
        let to = if back {
            (i + Self::ALL.len() - 1) % Self::ALL.len()
        } else {
            (i + 1) % Self::ALL.len()
        };
        Self::ALL[to]
    }
}

#[derive(Clone, PartialEq, Eq)]
enum WriteTarget {
    Prompt(PromptScope),
    ProfileNamed(String),
    Notes,
    Template(String),
    PersonalityField {
        name: String,
        field: &'static str,
        title: String,
    },
}

/// A text of several lines, such as a system prompt or chat notes.
struct Write {
    title: String,
    hint: String,
    input: Editor,
    width: usize,
    before: String,
    warned: bool,
    kind: WriteTarget,
    scroll: usize,
    follow_cursor: bool,
    drag: bool,
}

#[derive(Clone)]
struct MediaSlide {
    blob: String,
    title: String,
    detail: String,
    source_path: Option<PathBuf>,
    is_video: bool,
}

struct MediaView {
    slides: Vec<MediaSlide>,
    index: usize,
    playing: bool,
    last_tick: Instant,
}

enum Overlay {
    None,
    Write(Write),
    Text {
        title: String,
        text: String,
        scroll: u16,
    },
    Media(MediaView),
    Pick(Pick),
    Prompt(Prompt),
}

#[derive(Default)]
struct Areas {
    sidebar: Rect,
    side_rows: Vec<Option<usize>>,
    transcript: Rect,
    input: Rect,
    input_field: Rect,
    preview_thumbs: Vec<(Rect, usize)>,
    write_body: Rect,
    pick_area: Rect,
    pick_skip: usize,
}

/// Answers from work that runs beside the event loop.
enum Done {
    Gate(Result<Option<(String, bool, Option<String>)>>),
    VaultStatus {
        has_keyring: bool,
        has_passphrase: bool,
        message: String,
    },
    Attached {
        label: String,
        path: String,
        result: Result<Value>,
    },
    Hits(String, Vec<Hit>),
    Image((String, u16, u16), Option<ratatui_image::protocol::Protocol>),
    Vram(Option<(u64, u64)>),
    Files(Vec<String>),
    PickedFile(Option<PathBuf>),
    Edited {
        what: Outside,
        result: Result<String>,
    },
    Said(Result<String>),
    /// What the extension store offers.
    Store(Result<Vec<Extension>>),
    /// An extension was added, so settings and themes may differ.
    Extended(Result<String>),
    /// A title and a text to read.
    Show(Result<(String, String)>),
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

/// What to open in an external editor.
#[derive(Clone, PartialEq, Eq)]
enum Outside {
    Message,
    Approval,
    Direct(WriteTarget),
    DirectWithText(WriteTarget, String),
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct ChosenEditor {
    pub cmd: String,
    pub label: String,
    pub gui: bool,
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
    cwd: PathBuf,
    /// Whether that folder is open to the tools by itself.
    cwd_open: bool,
    profiles: Option<profiles::State>,
    hint: Rc<hints::Hints>,
    hint_for: (String, usize),
    hint_closed: bool,
    hint_index: Option<usize>,
    workspace_files: Option<(PathBuf, Instant, Vec<String>)>,
    input: Editor,
    history: editor::History,
    input_width: usize,
    input_scroll: usize,
    input_drag: bool,
    chips: Vec<Chip>,
    editing: Option<String>,
    draft_dirty: Option<Instant>,
    partial: (String, String),
    /// Baseline byte lengths recorded when opening an already-streaming session so fallback tok/s isn't inflated.
    partial_base: (usize, usize),
    progress: (u64, u64),
    live_tokens: u64,
    live_tps: Option<f64>,
    live_drafts: Option<(u64, u64)>,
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
    cache_key: (usize, String, bool, bool, String),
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
    images: HashMap<(String, u16, u16), Option<ratatui_image::protocol::Protocol>>,
    wanted_images: Vec<(String, u16, u16)>,
    areas: Areas,
    frame: usize,
    last_key: (Option<&'static str>, Instant),
    open_editor: Option<Outside>,
    /// The chat to go back to after unlocking.
    resume: Option<String>,
    pub(super) has_keyring: bool,
    pub(super) has_passphrase: bool,
    pending_delete: Vec<String>,
    store: Vec<Extension>,
    find_query: String,
    find_hits: Vec<(usize, usize, usize)>,
    find_index: usize,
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

impl App {
    fn new(
        paths: Paths,
        client: Client,
        done: mpsc::UnboundedSender<Done>,
        profile: Option<String>,
        mode: Mode,
    ) -> Result<Self> {
        let cfg = Config::load(&paths)?;
        let profile = profile
            .unwrap_or_else(|| Config::resolve_profile(&paths, &cfg.session.default_profile));
        // A broken profile can be repaired in the editor, so it must not keep the window from opening.
        let (ctx, wrong) = if profile.is_empty() {
            (0, None)
        } else {
            Config::profile(&paths, &profile).map_or_else(
                |e| (0, Some((format!("{e:#}"), true, Instant::now()))),
                |p| (p.ctx, None),
            )
        };
        let cwd = std::env::current_dir()?;
        let mut theme_err = None;
        let theme =
            match theme::load_with(&paths, &cfg.ui.theme, theme::Appearance::from_ui(&cfg.ui)) {
                Ok(t) => t,
                Err(e) => {
                    theme_err = Some(format!(
                        "theme {:?} failed ({e:#}); using lostra-dusk",
                        cfg.ui.theme
                    ));
                    theme::load_with(&paths, "lostra-dusk", theme::Appearance::from_ui(&cfg.ui))
                        .or_else(|_| {
                            theme::load_with(
                                &paths,
                                "terminal",
                                theme::Appearance::from_ui(&cfg.ui),
                            )
                        })?
                }
            };
        let wrong = wrong.or_else(|| theme_err.map(|m| (m, true, Instant::now())));
        Ok(Self {
            keymap: Keymap::load(&paths)?,
            theme,
            theme_name: cfg.ui.theme.clone(),
            reduced: cfg.ui.reduced_motion
                || std::env::var_os("NO_COLOR").is_some_and(|v| !v.is_empty()),
            cwd_open: opens(&cfg, &cwd),
            mode,
            cwd,
            profiles: None,
            hint: Default::default(),
            hint_for: (String::new(), 0),
            hint_closed: false,
            hint_index: None,
            workspace_files: None,
            paths,
            cfg,
            client,
            done,
            profile,
            ctx,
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
            history: editor::History::default(),
            input_width: 60,
            input_scroll: 0,
            input_drag: false,
            chips: vec![],
            editing: None,
            draft_dirty: None,
            partial: Default::default(),
            partial_base: (0, 0),
            progress: (0, 0),
            live_tokens: 0,
            live_tps: None,
            live_drafts: None,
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
            last_key: (None, Instant::now()),
            open_editor: None,
            resume: None,
            has_keyring: false,
            has_passphrase: false,
            pending_delete: vec![],
            store: vec![],
            find_query: String::new(),
            find_hits: vec![],
            find_index: 0,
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
        self.view
            .as_ref()
            .map_or_else(|| self.profile.clone(), |v| v.session.profile.clone())
    }
    /// Who answers here, or in the next new chat. Empty: nobody in particular.
    fn personality_name(&self) -> String {
        self.view.as_ref().map_or_else(
            || self.cfg.session.default_personality.clone(),
            |v| v.session.personality.clone(),
        )
    }
    fn personality_display(&self) -> String {
        let slug = self.personality_name();
        if slug.is_empty() {
            return String::new();
        }
        Config::personality(&self.paths, &slug)
            .map_or_else(|_| slug.clone(), |p| p.display_name(&slug).to_string())
    }
    fn personality_about(&self, name: &str) -> String {
        let default = if self.cfg.session.default_personality == name {
            "default, "
        } else {
            ""
        };
        match Config::personality(&self.paths, name) {
            Ok(p) => format!("{default}{}", p.summary(name)),
            Err(e) => format!("{e:#}"),
        }
    }
    /// Returns `(tok_per_sec, draft_pct, is_live)` for status monitoring.
    fn current_metrics(&self) -> Option<(f64, Option<f64>, bool)> {
        if self.busy() {
            let draft_pct = self
                .live_drafts
                .filter(|(_, total)| *total > 0)
                .map(|(acc, total)| (acc as f64 / total as f64 * 100.0).clamp(0.0, 100.0));
            if let Some(tps) = self.live_tps.filter(|x| *x > 0.0) {
                return Some((tps, draft_pct, true));
            }
            if !self.partial.1.is_empty()
                && let Some(since) = self.answer_since
            {
                let secs = since.elapsed().as_secs_f32();
                let delta = self.partial.1.len().saturating_sub(self.partial_base.1);
                let tok = delta.div_ceil(3);
                if secs >= 0.35 && tok >= 3 {
                    return Some((tok as f64 / secs as f64, draft_pct, true));
                }
            } else if !self.partial.0.is_empty()
                && let Some(since) = self.think_since
            {
                let secs = since.elapsed().as_secs_f32();
                let delta = self.partial.0.len().saturating_sub(self.partial_base.0);
                let tok = delta.div_ceil(3);
                if secs >= 0.5 && tok >= 3 {
                    return Some((tok as f64 / secs as f64, draft_pct, true));
                }
            }
            if draft_pct.is_some() {
                return Some((0.0, draft_pct, true));
            }
            return None;
        }
        let stats = self.view.as_ref()?.messages.iter().rev().find_map(|m| {
            (m.role == Role::Assistant)
                .then_some(m.stats.as_ref())
                .flatten()
                .filter(|s| s.output_tokens > 0)
        })?;
        Some((stats.tps, stats.draft_pct(), false))
    }
    async fn delete_personality(&mut self, name: &str) -> Result<()> {
        let file = Config::personality_file(name)?;
        let path = self.paths.config.join(&file);
        if path.exists() {
            std::fs::remove_file(&path)?;
        }
        if self.cfg.session.default_personality == name {
            Config::set(
                &self.paths,
                "config.toml",
                &["session", "default_personality"],
                toml::Value::String(String::new()),
            )?;
            self.reload_config()?;
        }
        if let Some(v) = self.view.as_ref().filter(|v| v.session.personality == name) {
            let _ = self
                .client
                .call(
                    "session.update",
                    json!({"session": v.session.id, "personality": ""}),
                )
                .await;
        }
        let _ = self
            .client
            .call("personality.clear", json!({"name": name}))
            .await;
        if self.profiles.is_some() {
            profiles::reload(self);
        }
        self.say(format!("Deleted {name}"));
        Ok(())
    }
    /// Installed extensions, then what else the store has.
    fn extension_items(&self) -> Vec<Item> {
        let here = extensions::installed(&self.paths);
        let row = |e: &Extension, state: String| Item {
            label: e.name.clone(),
            detail: format!("{state}{}", e.about),
            value: e.id.clone(),
        };
        let mut items: Vec<Item> = here
            .iter()
            .map(|e| match self.store.iter().find(|s| s.id == e.id) {
                Some(s) if s.files != e.files => row(e, format!("update to {}: ", s.version)),
                _ => row(e, "installed: ".into()),
            })
            .collect();
        items.extend(
            self.store
                .iter()
                .filter(|s| !here.iter().any(|h| h.id == s.id))
                .map(|s| row(s, String::new())),
        );
        items
    }
    /// Install, remove, or read a file of an extension.
    fn extension_action(&mut self, action: &str, id: &str, path: &str) -> Result<()> {
        if action == "remove" {
            let text = extensions::remove(&self.paths, id)?;
            self.reload_config()?;
            self.say(text);
            return Ok(());
        }
        let Some(ext) = self.store.iter().find(|e| e.id == id).cloned() else {
            // No longer in the store, or not loaded: the installed copy is what there is to read.
            let text = std::fs::read_to_string(self.paths.config.join(path))
                .with_context(|| format!("read {path}"))?;
            self.overlay = Overlay::Text {
                title: path.into(),
                text,
                scroll: 0,
            };
            return Ok(());
        };
        let (paths, cfg, done, path) = (
            self.paths.clone(),
            self.cfg.clone(),
            self.done.clone(),
            path.to_string(),
        );
        self.say(if action == "add" {
            format!("Installing {}", ext.name)
        } else {
            format!("Loading {path}")
        });
        let add = action == "add";
        tokio::spawn(async move {
            let _ = done.send(if add {
                Done::Extended(extensions::add(&paths, &cfg, &ext).await)
            } else {
                Done::Show(
                    extensions::file(&cfg, &ext, &path)
                        .await
                        .map(|b| (path, String::from_utf8_lossy(&b).into_owned())),
                )
            });
        });
        Ok(())
    }
    fn skills(&self) -> Vec<crate::skills::Skill> {
        let cfg = crate::tools::scoped(&self.cfg, &self.reach(), &[]);
        crate::skills::find(&cfg, &self.paths, Some(&self.cwd))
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
            .filter(|s| {
                q.is_empty()
                    || s.title.to_lowercase().contains(&q)
                    || s.tags
                        .iter()
                        .any(|t| q.trim_start_matches('#') == t.to_lowercase())
            })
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
    fn has_selection(&self) -> bool {
        if let Overlay::Write(w) = &self.overlay {
            return w.input.selection().is_some();
        }
        self.select.is_some() || self.input.selection().is_some()
    }
    fn selection_range(&self) -> Option<((usize, usize), (usize, usize))> {
        let (a, b) = (self.select?, (self.cursor, self.column));
        Some((a.min(b), a.max(b)))
    }
    fn clear_selection(&mut self) {
        if let Overlay::Write(w) = &mut self.overlay {
            w.input.clear_selection();
            w.drag = false;
            return;
        }
        self.select = None;
        self.drag = None;
        self.input.clear_selection();
        self.input_drag = false;
        self.scroll_by(0);
    }
    fn ring_bell(&self) {
        if self.cfg.ui.bell {
            let _ = std::io::Write::write_all(&mut std::io::stdout(), b"\x07");
            let _ = std::io::Write::flush(&mut std::io::stdout());
        }
    }
    fn load_write_target(&self, target: &WriteTarget) -> Result<(String, String, String)> {
        let ed = chosen_editor(&self.cfg).map_or_else(|| "editor".into(), |e| e.label);
        let read_optional = |path: &std::path::Path| -> Result<String> {
            match std::fs::read_to_string(path) {
                Ok(text) => Ok(text),
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(String::new()),
                Err(e) => Err(anyhow::Error::from(e).context(format!("read {}", path.display()))),
            }
        };
        let load_profile = |name: &str| -> Result<(String, String, String)> {
            let prof = Config::profile(&self.paths, name)?;
            match prof.system_prompt_file {
                Some(file) => {
                    let text = read_optional(&crate::config::expand(&file))?;
                    Ok((
                        format!("System prompt · {name} ({})", view::tilde(&file)),
                        format!("Ctrl+S saves file · Tab switches scope · Ctrl+E opens in {ed}"),
                        text,
                    ))
                }
                None => {
                    let text = match prof.system_prompt {
                        Some(t) => t,
                        None => crate::context::shared_prompt(&self.cfg)?,
                    };
                    Ok((
                        format!("System prompt · profile {name}"),
                        format!(
                            "Ctrl+S saves · Tab switches scope · Ctrl+E opens in {ed} · Empty follows shared"
                        ),
                        text,
                    ))
                }
            }
        };
        match target {
            WriteTarget::Prompt(PromptScope::Chat) => {
                let text = self
                    .view
                    .as_ref()
                    .map_or(String::new(), |v| v.session.system_prompt.clone());
                Ok((
                    "System prompt · this chat".into(),
                    format!(
                        "Ctrl+S saves · Tab switches scope · Ctrl+E opens in {ed} · Empty uses profile prompt"
                    ),
                    text,
                ))
            }
            WriteTarget::Prompt(PromptScope::Profile) => load_profile(&self.profile_name()),
            WriteTarget::ProfileNamed(name) => load_profile(name),
            WriteTarget::Prompt(PromptScope::Shared) => {
                match self.cfg.session.system_prompt_file.as_str() {
                    "" => Ok((
                        "System prompt · shared".into(),
                        format!(
                            "Ctrl+S saves · Tab switches scope · Ctrl+E opens in {ed} · Esc cancels"
                        ),
                        self.cfg.session.system_prompt.clone(),
                    )),
                    file => {
                        let text = read_optional(&crate::config::expand(file))?;
                        Ok((
                            format!("System prompt · shared ({})", view::tilde(file)),
                            format!(
                                "Ctrl+S saves file · Tab switches scope · Ctrl+E opens in {ed}"
                            ),
                            text,
                        ))
                    }
                }
            }
            WriteTarget::Prompt(PromptScope::Rules) => {
                let path = self.paths.config.join("RULES.md");
                let text = read_optional(&path)?;
                Ok((
                    format!(
                        "Standing rules · {}",
                        view::tilde(&path.display().to_string())
                    ),
                    format!(
                        "Ctrl+S saves RULES.md · Tab switches scope · Ctrl+E opens in {ed} · Empty removes"
                    ),
                    text,
                ))
            }
            WriteTarget::Notes => {
                let text = self
                    .view
                    .as_ref()
                    .map_or(String::new(), |v| v.session.notes.clone());
                Ok((
                    "Chat notes".into(),
                    format!("Ctrl+S saves · Ctrl+E opens in {ed} · Esc cancels"),
                    text,
                ))
            }
            WriteTarget::Template(name) => {
                let text = Config::read_preset(&self.paths, name).unwrap_or_default();
                Ok((
                    format!("Template · {name}"),
                    format!("Ctrl+S saves · Ctrl+E opens in {ed} · Esc cancels"),
                    text,
                ))
            }
            WriteTarget::PersonalityField { name, field, title } => {
                let exists = self
                    .paths
                    .config
                    .join(Config::personality_file(name)?)
                    .exists();
                let text = if exists {
                    Config::personality(&self.paths, name)?
                        .get_field(field)
                        .to_string()
                } else {
                    String::new()
                };
                Ok((
                    format!("{name} · {title}"),
                    format!(
                        "Ctrl+S saves · Ctrl+E opens in {ed} · Empty clears field · Esc cancels"
                    ),
                    text,
                ))
            }
        }
    }
    fn open_write(&mut self, target: WriteTarget) -> Result<()> {
        let (title, hint, text) = self.load_write_target(&target)?;
        let mut input = Editor::default();
        input.set(text.clone());
        self.overlay = Overlay::Write(Write {
            title,
            hint,
            input,
            width: 80,
            before: text,
            warned: false,
            kind: target,
            scroll: 0,
            follow_cursor: true,
            drag: false,
        });
        Ok(())
    }
    async fn save_write_target(&mut self, target: WriteTarget, text: String) -> Result<()> {
        let trimmed = text.trim_end().to_string();
        match target {
            WriteTarget::Prompt(PromptScope::Chat) => {
                let id = self.ensure_session().await?;
                self.client
                    .call(
                        "session.update",
                        json!({"session": id, "system_prompt": trimmed}),
                    )
                    .await?;
                self.say(if trimmed.is_empty() {
                    "Cleared chat override; using profile prompt"
                } else {
                    "Chat system prompt saved"
                });
            }
            WriteTarget::Prompt(PromptScope::Profile) | WriteTarget::ProfileNamed(_) => {
                let name = match target {
                    WriteTarget::ProfileNamed(n) => n,
                    _ => self.profile_name(),
                };
                let prof = Config::profile(&self.paths, &name)?;
                if let Some(file) = prof.system_prompt_file {
                    write_private(
                        &crate::config::expand(&file),
                        format!("{trimmed}\n").as_bytes(),
                    )?;
                    self.say(format!("Saved to {}", view::tilde(&file)));
                } else {
                    let same = trimmed == crate::context::shared_prompt(&self.cfg)?.trim_end();
                    let val =
                        (!trimmed.is_empty() && !same).then_some(toml::Value::String(trimmed));
                    Config::edit(
                        &self.paths,
                        &format!("profiles/{name}.toml"),
                        &[(&["system_prompt"], val)],
                    )?;
                    self.reload_config()?;
                    self.say(format!("Saved prompt for {name}"));
                }
            }
            WriteTarget::Prompt(PromptScope::Shared) => {
                if !self.cfg.session.system_prompt_file.is_empty() {
                    let file = self.cfg.session.system_prompt_file.clone();
                    write_private(
                        &crate::config::expand(&file),
                        format!("{trimmed}\n").as_bytes(),
                    )?;
                    self.say(format!("Saved to {}", view::tilde(&file)));
                } else {
                    Config::set(
                        &self.paths,
                        "config.toml",
                        &["session", "system_prompt"],
                        toml::Value::String(trimmed),
                    )?;
                    self.reload_config()?;
                    self.say("Shared system prompt saved");
                }
            }
            WriteTarget::Prompt(PromptScope::Rules) => {
                let path = self.paths.config.join("RULES.md");
                if trimmed.is_empty() {
                    if path.exists() {
                        std::fs::remove_file(&path)?;
                    }
                    self.say("Removed RULES.md");
                } else {
                    crate::config::private_dir(&self.paths.config)?;
                    write_private(&path, format!("{trimmed}\n").as_bytes())?;
                    self.say("Saved RULES.md");
                }
            }
            WriteTarget::Notes => {
                let id = self.ensure_session().await?;
                self.client
                    .call("session.update", json!({"session": id, "notes": trimmed}))
                    .await?;
                self.say("Chat notes saved");
            }
            WriteTarget::Template(name) => {
                Config::save_preset(&self.paths, &name, &trimmed)?;
                self.say(format!("Saved template {name}"));
            }
            WriteTarget::PersonalityField { name, field, title } => {
                let file = Config::personality_file(&name)?;
                let path = self.paths.config.join(&file);
                let exists = path.exists();
                let mut p = if exists {
                    Config::personality(&self.paths, &name)?
                } else {
                    crate::config::Personality::default()
                };
                p.set_field(field, trimmed);
                Config::save_personality(&self.paths, &name, &p)?;
                self.say(format!("Saved {title} for {name}"));
                if !exists {
                    Box::pin(self.act("personality", &name)).await?;
                }
            }
        }
        if self.profiles.is_some() {
            profiles::reload(self);
        }
        Ok(())
    }
    async fn apply_edited(&mut self, what: Outside, edited: Result<String>) -> Result<()> {
        match (edited, what) {
            (Err(e), _) => self.fail(e),
            (Ok(text), Outside::Message) => {
                self.history.reset();
                self.input.set(text.trim_end().into());
                self.draft_dirty = Some(Instant::now());
            }
            (Ok(text), Outside::Direct(target) | Outside::DirectWithText(target, _)) => {
                if let Err(e) = self.save_write_target(target, text).await {
                    self.fail(e);
                } else {
                    self.overlay = Overlay::None;
                }
            }
            (Ok(text), Outside::Approval) => {
                match (serde_json::from_str::<Value>(&text), self.approval()) {
                    (Ok(args @ Value::Object(_)), Some(a)) => self.send(
                        "approve",
                        json!({"id": a.id, "allow": true, "args": args}),
                        "",
                    ),
                    (_, Some(_)) => {
                        self.fail("those arguments are not a JSON object; nothing was run")
                    }
                    _ => {}
                }
            }
        }
        Ok(())
    }
    fn update_find(&mut self, jump: Option<(usize, bool)>) {
        use unicode_width::{UnicodeWidthChar, UnicodeWidthStr};
        self.find_hits.clear();
        let needle = self.find_query.to_lowercase();
        if needle.is_empty() {
            self.find_index = 0;
            return;
        }
        for r in 0..self.rows.total {
            let Some(row) = self.rows.row(r) else {
                continue;
            };
            if row.skip == markdown::DRAWN {
                continue;
            }
            let text: String = row
                .line
                .spans
                .iter()
                .flat_map(|s| s.content.chars())
                .collect();
            let mut lower = String::new();
            let mut map: Vec<(usize, usize)> = Vec::new();
            let mut col = 0usize;
            for ch in text.chars() {
                let w = ch.width().unwrap_or(0);
                for lc in ch.to_lowercase() {
                    let start = lower.len();
                    lower.push(lc);
                    map.push((start, col));
                }
                col += w;
            }
            let total_col = col;
            let mut from = 0;
            while let Some(pos) = lower[from..].find(&needle) {
                let start_b = from + pos;
                let end_b = start_b + needle.len();
                let c0 = map
                    .iter()
                    .find(|(b, _)| *b >= start_b)
                    .map_or(total_col, |(_, c)| *c);
                let c1 = map
                    .iter()
                    .find(|(b, _)| *b >= end_b)
                    .map_or(total_col, |(_, c)| *c);
                let c1 = c1.max(c0 + needle.width().min(total_col.saturating_sub(c0)));
                if c1 > row.skip as usize {
                    self.find_hits.push((r, c0.max(row.skip as usize), c1));
                }
                from = start_b + needle.len().max(1);
                if from >= lower.len() || !lower.is_char_boundary(from) {
                    break;
                }
            }
        }
        if self.find_hits.is_empty() {
            self.find_index = 0;
            return;
        }
        if let Some((cur, forward)) = jump {
            self.find_index = if forward {
                self.find_hits.iter().position(|h| h.0 >= cur).unwrap_or(0)
            } else {
                self.find_hits
                    .iter()
                    .rposition(|h| h.0 <= cur)
                    .unwrap_or(self.find_hits.len() - 1)
            };
        } else {
            self.find_index = self.find_index.min(self.find_hits.len() - 1);
        }
    }
    async fn accept_mention(&mut self, _forward_enter: bool) -> Result<bool> {
        let Some(hints) = self.hints() else {
            return Ok(false);
        };
        if !hints.at_mention {
            return Ok(false);
        }
        let Some(m) = hints
            .list
            .get(self.hint_index.unwrap_or(0))
            .and_then(|h| h.mention.clone())
        else {
            return Ok(false);
        };
        self.input.anchor = None;
        if m.is_dir {
            let rep = format!("@{}", m.path);
            self.input.text.replace_range(m.from..m.to, &rep);
            self.input.cursor = m.from + rep.len();
            self.hint_for = (String::new(), 0);
        } else {
            let tail = &self.input.text[m.to..];
            let rep = if tail.starts_with(' ') {
                m.path.clone()
            } else {
                format!("{} ", m.path)
            };
            self.input.text.replace_range(m.from..m.to, &rep);
            self.input.cursor = m.from + rep.len();
            self.draft_dirty = Some(Instant::now());
            let target = std::path::absolute(crate::config::expand(&m.path)).ok();
            let already = target
                .as_ref()
                .is_some_and(|p| self.chips.iter().any(|c| c.path.as_ref() == Some(p)));
            if !already {
                self.attach(&crate::config::expand(&m.path), "").await?;
            }
        }
        Ok(true)
    }
    fn think_secs(&self) -> f32 {
        self.think_since.map_or(0.0, |s| {
            self.answer_since
                .unwrap_or_else(Instant::now)
                .duration_since(s)
                .as_secs_f32()
        })
    }
    fn forget_live(&mut self) {
        self.partial = Default::default();
        self.partial_base = (0, 0);
        self.progress = (0, 0);
        self.live_tokens = 0;
        self.live_tps = None;
        self.live_drafts = None;
        self.tool.clear();
        self.compacting = false;
        (self.think_since, self.answer_since, self.live_doc) = (None, None, None);
    }
    fn reach(&self) -> Reach {
        Reach {
            mode: self.mode,
            cwd: Some(self.cwd.clone()),
            path: std::env::var("PATH").ok(),
        }
    }
    fn set_mode(&mut self, mode: Mode) {
        self.mode = mode;
        if self.busy() {
            self.send(
                "mode",
                json!({"session": self.session_id(), "scope": self.reach()}),
                "",
            );
        }
        self.say(match mode {
            Mode::Default => "Default mode: it asks before it changes anything",
            Mode::Plan => {
                "Plan mode: it looks at everything and changes nothing. /go carries the plan out"
            }
            Mode::Yeet => "Yeet mode: full access as you, without asking. Shift+Tab leaves it",
        });
    }
    /// Read the settings again after they were changed here.
    fn reload_config(&mut self) -> Result<()> {
        let had_images = self.cfg.ui.images;
        let had_img_prev = self.cfg.ui.image_preview.clone();
        let had_att_prev = self.cfg.ui.attachment_preview.clone();
        let had_theme = self.theme_name.clone();
        let had_trans = self.cfg.ui.transparency.clone();
        self.cfg = Config::load(&self.paths)?;
        let theme = match theme::load_with(
            &self.paths,
            &self.cfg.ui.theme,
            theme::Appearance::from_ui(&self.cfg.ui),
        ) {
            Ok(t) => t,
            Err(e) => {
                self.fail(format!(
                    "theme {:?} failed ({e:#}); using lostra-dusk",
                    self.cfg.ui.theme
                ));
                theme::load_with(
                    &self.paths,
                    "lostra-dusk",
                    theme::Appearance::from_ui(&self.cfg.ui),
                )
                .or_else(|_| {
                    theme::load_with(
                        &self.paths,
                        "terminal",
                        theme::Appearance::from_ui(&self.cfg.ui),
                    )
                })?
            }
        };
        self.theme = theme;
        self.theme_name = self.cfg.ui.theme.clone();
        self.sync_picker_bg();
        if had_images != self.cfg.ui.images
            || had_img_prev != self.cfg.ui.image_preview
            || had_att_prev != self.cfg.ui.attachment_preview
            || had_theme != self.theme_name
            || had_trans != self.cfg.ui.transparency
        {
            self.images.clear();
        }
        self.cache.clear();
        self.live_doc = None;
        self.reduced = self.cfg.ui.reduced_motion
            || std::env::var_os("NO_COLOR").is_some_and(|v| !v.is_empty());
        self.cwd_open = opens(&self.cfg, &self.cwd);
        self.ctx = Config::profile(&self.paths, &self.profile_name()).map_or(0, |p| p.ctx);
        Ok(())
    }
    pub(super) fn select_profile(&mut self, name: &str, update_open_chat: bool) -> Result<()> {
        let prof = Config::profile(&self.paths, name)?;
        Config::set(
            &self.paths,
            "config.toml",
            &["session", "default_profile"],
            toml::Value::String(name.into()),
        )?;
        self.cfg.session.default_profile = name.into();
        self.profile = name.into();
        self.ctx = prof.ctx;
        if update_open_chat {
            if let Some(id) = self.session_id()
                && !self.busy()
            {
                self.send(
                    "session.update",
                    json!({"session": id, "profile": name}),
                    &format!("{name} is now active"),
                );
            } else if self.session_id().is_none() {
                self.say(format!("{name} is now active"));
            }
        }
        Ok(())
    }
    fn selected(&self) -> Option<&Message> {
        self.view
            .as_ref()?
            .messages
            .get(self.rows.message_at(self.cursor)?)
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
        self.has_keyring = status["has_keyring"].as_bool().unwrap_or(false);
        self.has_passphrase = status["has_passphrase"].as_bool().unwrap_or(false);
        if status["unlocked"] == json!(true) || self.client.call("unlock", json!({})).await.is_ok()
        {
            self.gate = None;
            self.sessions = self.client.get("sessions", json!({})).await?;
            if let Some(id) = self
                .session_id()
                .or(self.resume.take())
                .filter(|id| self.sessions.iter().any(|s| s.id == *id))
            {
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
        self.history.clear();
        self.pending_delete.clear();
        self.draft_dirty = None;
        self.editing = None;
        self.forget_live();
        self.overlay = Overlay::None;
        self.gate = Some(Gate {
            create,
            ..Default::default()
        });
    }

    async fn open(&mut self, id: &str, message: Option<&str>) -> Result<()> {
        let same = self.session_id().as_deref() == Some(id);
        if !same {
            self.save_draft().await;
        }
        let mut v: SessionView = self
            .client
            .get("session.get", json!({"session": id}))
            .await?;
        if !same {
            if !self.profile.is_empty() && Config::profile(&self.paths, &self.profile).is_ok() {
                if v.session.profile != self.profile
                    && !v.busy
                    && self
                        .client
                        .call(
                            "session.update",
                            json!({"session": id, "profile": self.profile}),
                        )
                        .await
                        .is_ok()
                {
                    v.session.profile = self.profile.clone();
                }
            } else if !v.session.profile.is_empty()
                && Config::profile(&self.paths, &v.session.profile).is_ok()
            {
                self.profile = v.session.profile.clone();
            }
            self.input.set(v.session.draft.clone());
            self.history.reset();
            self.chips.clear();
            self.editing = None;
            self.folds.clear();
            self.forget_live();
            self.images.clear();
            self.find_query.clear();
            self.find_hits.clear();
            self.find_index = 0;
            self.follow = true;
            self.cache.clear();
        }
        self.select = None;
        let partial = v.partial.clone().unwrap_or_default();
        if !same {
            self.partial_base = (partial.0.len(), partial.1.len());
        }
        if partial.1.is_empty() {
            self.answer_since = None;
        }
        self.partial = partial;
        if !v.approvals.is_empty() {
            self.approval_at = Instant::now();
        }
        if let Ok(p) = Config::profile(&self.paths, &v.session.profile)
            .or_else(|_| Config::profile(&self.paths, &self.profile))
        {
            self.ctx = p.ctx;
        }
        self.view = Some(v);
        if let Some(target) = message
            && let Some(i) = self
                .view
                .as_ref()
                .and_then(|v| v.messages.iter().position(|m| m.id == target))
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
        let s: Session = self
            .client
            .get("session.create", json!({"profile": self.profile}))
            .await?;
        let (input, chips) = (self.input.clone(), std::mem::take(&mut self.chips));
        self.open(&s.id, None).await?;
        (self.input, self.chips) = (input, chips);
        Ok(s.id)
    }

    async fn save_draft(&mut self) {
        if self.draft_dirty.take().is_some()
            && let Some(id) = self.session_id()
        {
            let _ = self
                .client
                .call(
                    "session.draft",
                    json!({"session": id, "text": self.input.text}),
                )
                .await;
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
                if self
                    .gate
                    .as_ref()
                    .is_none_or(|g| g.recovery.is_none() && !g.create)
                {
                    self.refresh().await?;
                }
            }
            Event::Session { data } => {
                let reload = self.view.as_ref().is_some_and(|v| {
                    v.session.id == data.id
                        && !v.busy
                        && (v.session.leaf != data.leaf
                            && v.messages.last().map(|m| &m.id) != data.leaf.as_ref())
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
                let count = self.shown_sessions().len();
                self.side_index = self.side_index.min(count.saturating_sub(1));
                if mine(&session) {
                    self.view = None;
                    self.rows = Default::default();
                    self.cache.clear();
                    self.forget_live();
                    self.draft_dirty = None;
                    self.input.take();
                    self.history.reset();
                    self.chips.clear();
                }
            }
            Event::TurnStart { session } => {
                self.busy_sessions.insert(session.clone());
                if mine(&session) {
                    self.open(&session, None).await?;
                    self.forget_live();
                    (self.progress, self.tool, self.compacting, self.follow) =
                        ((0, 0), String::new(), false, self.drag.is_none());
                }
            }
            Event::Text { session, text } if mine(&session) => {
                self.tool.clear();
                self.answer_since.get_or_insert_with(Instant::now);
                self.partial.1.push_str(&text);
            }
            Event::Reasoning { session, text } if mine(&session) => {
                self.tool.clear();
                self.think_since.get_or_insert_with(Instant::now);
                self.partial.0.push_str(&text);
            }
            Event::Progress {
                session,
                done,
                total,
            } if mine(&session) => {
                self.tool.clear();
                (self.progress, self.compacting) = ((done, total), false);
            }
            Event::Metrics {
                session,
                tokens,
                tps,
                draft_n,
                draft_accepted,
            } if mine(&session) => {
                if tokens > 0 {
                    self.live_tokens = tokens;
                }
                if tps.is_finite() && tps > 0.0 {
                    self.live_tps = Some(tps);
                }
                if draft_n > 0 {
                    self.live_drafts = Some((draft_accepted, draft_n));
                }
            }
            Event::ToolName { session, name } if mine(&session) => {
                self.tool = format!("Preparing {name}")
            }
            Event::Message { session, data } if mine(&session) => {
                self.forget_live();
                // Thinking that was opened or closed by hand stays that way when the message is done.
                if data.role == Role::Assistant
                    && let Some(open) = self.folds.remove("live")
                    && let Some(i) = data
                        .parts
                        .iter()
                        .position(|p| matches!(p, Part::Reasoning { .. }))
                {
                    self.folds.insert(format!("{}/{i}", data.id), open);
                }
                self.progress = (0, 0);
                let calls: Vec<&str> = data
                    .parts
                    .iter()
                    .filter_map(|p| {
                        if let Part::ToolCall { name, .. } = p {
                            Some(name.as_str())
                        } else {
                            None
                        }
                    })
                    .collect();
                if data.role == Role::Assistant {
                    self.tool = if calls.is_empty() {
                        String::new()
                    } else {
                        format!("Running {}", calls.join(", "))
                    };
                } else if data.role == Role::Tool {
                    self.tool.clear();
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
                self.ring_bell();
                if mine(&data.session) {
                    (self.approval_at, self.approval_scroll) = (Instant::now(), 0);
                    if let Some(v) = &mut self.view
                        && !v.approvals.contains(&data)
                    {
                        v.approvals.push(data);
                    }
                } else {
                    let title = self
                        .sessions
                        .iter()
                        .find(|s| s.id == data.session)
                        .map_or("another chat", |s| &s.title)
                        .to_string();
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
            Event::Compacted {
                session,
                what,
                turns,
                saved,
            } if mine(&session) => {
                self.compacting = false;
                let done = if what == "summary" {
                    "summarised"
                } else {
                    "trimmed"
                };
                self.say(format!(
                    "{turns} turns {done}, {} tokens saved",
                    view::tokens(saved)
                ));
            }
            Event::TurnEnd { session, error } => {
                self.busy_sessions.remove(&session);
                let bg = !mine(&session);
                let long = self
                    .think_since
                    .or(self.answer_since)
                    .is_some_and(|t| t.elapsed() >= Duration::from_secs(15));
                if bg || long {
                    self.ring_bell();
                }
                if mine(&session) {
                    self.open(&session, None).await?;
                    self.forget_live();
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
                let Some(gate) = &mut self.gate else {
                    return Ok(());
                };
                gate.working = false;
                match result {
                    Ok(Some((code, keyring_enrolled, keyring_err))) => {
                        gate.recovery = Some(code);
                        gate.keyring_enrolled = keyring_enrolled;
                        gate.error = keyring_err;
                    }
                    Ok(None) => self.refresh().await?,
                    Err(e) => {
                        gate.error = Some(format!("{e:#}"));
                        gate.first = None;
                    }
                }
            }
            Done::VaultStatus {
                has_keyring,
                has_passphrase,
                message,
            } => {
                self.has_keyring = has_keyring;
                self.has_passphrase = has_passphrase;
                self.say(message);
            }
            Done::Attached {
                label,
                path,
                result,
            } => {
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
                    let chip = Chip {
                        label,
                        tokens: v["tokens"].as_u64().unwrap_or(0) as usize,
                        parts: serde_json::from_value(v["parts"].clone())?,
                        path: (!path.is_empty()).then(|| PathBuf::from(&path)),
                    };
                    self.say(format!(
                        "{} attached, about {} tokens",
                        chip.label,
                        view::tokens(chip.tokens)
                    ));
                    self.chips.push(chip);
                }
            }
            Done::Hits(query, hits) => {
                if let Overlay::Pick(p) = &mut self.overlay
                    && p.kind == "search"
                    && p.query.text == query
                {
                    p.items = hits
                        .into_iter()
                        .map(|h| Item {
                            label: h.snippet.replace('\n', " "),
                            detail: h.title,
                            value: format!("{} {}", h.session, h.message),
                        })
                        .collect();
                    p.shown = (0..p.items.len()).collect();
                    p.index = 0;
                }
            }
            Done::Image(key, image) => {
                self.images.insert(key, image);
            }
            Done::Vram(v) => self.vram = v,
            Done::Files(files) => {
                if let Overlay::Pick(p) = &mut self.overlay
                    && p.kind == "file"
                {
                    p.items = files
                        .into_iter()
                        .map(|f| Item {
                            label: f.clone(),
                            detail: String::new(),
                            value: f,
                        })
                        .collect();
                    p.shown = fuzzy(&p.query.text, &p.items);
                }
            }
            Done::PickedFile(path) => profiles::picked_file(self, path)?,
            Done::Edited { what, result } => self.apply_edited(what, result).await?,
            Done::Said(Ok(text)) => {
                if !text.is_empty() {
                    self.say(text);
                }
            }
            Done::Said(Err(e)) => return Err(e),
            Done::Store(result) => {
                let failed = result.map(|list| self.store = list).err();
                let items = self.extension_items();
                if let Overlay::Pick(p) = &mut self.overlay
                    && p.kind == "extension"
                {
                    p.title = if failed.is_some() {
                        "Extensions (the store did not load)"
                    } else {
                        "Extensions"
                    }
                    .into();
                    p.shown = fuzzy(&p.query.text, &items);
                    p.index = p.index.min(p.shown.len().saturating_sub(1));
                    p.items = items;
                }
                if let Some(e) = failed {
                    return Err(e);
                }
            }
            Done::Extended(result) => {
                let text = result?;
                self.reload_config()?;
                self.say(text);
            }
            Done::Show(result) => {
                let (title, text) = result?;
                self.overlay = Overlay::Text {
                    title,
                    text,
                    scroll: 0,
                };
            }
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
        self.notice = self
            .notice
            .take()
            .filter(|n| n.2.elapsed() < Duration::from_millis(400));
        let key = combo(&k);
        if self.gate.is_some() {
            return self.gate_key(k);
        }
        let global = self.keymap.find(Scope::Global, key);
        if global == Some("quit") && !self.enhanced && self.has_selection() {
            // This terminal may send Ctrl+Shift+C as Ctrl+C, so copying wins while something is selected.
            return self.act("copy-selection", "").await;
        }
        if global == Some("quit")
            && let Overlay::Write(w) = &mut self.overlay
            && w.input.text != w.before
            && !w.warned
        {
            w.warned = true;
            w.hint =
                "Unsaved changes — Ctrl+S saves, or Ctrl+C again quits and discards them".into();
            return Ok(());
        }
        if matches!(global, Some("panic-lock" | "quit" | "detach")) {
            return self.act(global.unwrap_or(""), "").await;
        }
        if !matches!(self.overlay, Overlay::None) {
            if matches!(global, Some("paste" | "paste-path")) {
                return match tokio::task::spawn_blocking(clipboard::read).await? {
                    Clip::Files(paths) => self.insert(format_paths(&paths)).await,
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
            if self.has_selection() {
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
            if self.focus == Focus::Input && (self.accept_mention(false).await? || self.complete())
            {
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
            Some("paste" | "paste-path") => {
                if let (Clip::Text(text), Some(g)) = (clipboard::read(), &mut self.gate) {
                    g.input.insert(text.trim());
                }
                return Ok(());
            }
            _ => {}
        }
        let Some(gate) = &mut self.gate else {
            return Ok(());
        };
        if gate.working {
            return Ok(());
        }
        if gate.recovery.is_some() {
            if k.code == KeyCode::Enter {
                self.gate = None;
                let _ = self.done.send(Done::Gate(Ok(None)));
                self.gate = Some(Gate {
                    working: true,
                    ..Default::default()
                });
            }
            return Ok(());
        }
        if k.code != KeyCode::Enter {
            edit(&mut gate.input, k);
            return Ok(());
        }
        gate.error = None;
        let typed = gate.input.take();
        let (method, params) = if gate.create && gate.first.is_none() {
            if typed.is_empty() {
                ("vault.create", json!({"passphrase": "", "keyring": true}))
            } else if typed.chars().count() < 8 {
                gate.error = Some("Use at least 8 characters, or leave empty for keyring".into());
                return Ok(());
            } else {
                gate.first = Some(typed);
                return Ok(());
            }
        } else if gate.create {
            if gate.first.take().as_deref() != Some(&typed) {
                gate.error = Some("They differ. Choose a passphrase again.".into());
                return Ok(());
            }
            let enroll_keyring = self.cfg.security.unlock.iter().any(|u| u == "keyring");
            (
                "vault.create",
                json!({"passphrase": typed, "keyring": enroll_keyring}),
            )
        } else if typed.is_empty() {
            ("unlock", json!({}))
        } else {
            ("unlock", json!({"passphrase": typed}))
        };
        gate.working = true;
        let (client, done) = (self.client.clone(), self.done.clone());
        tokio::spawn(async move {
            let result = client.call(method, params).await;
            let _ = done.send(Done::Gate(result.map(|v| {
                v["recovery"].as_str().map(|code| {
                    (
                        code.to_string(),
                        v["keyring"].as_bool().unwrap_or(false),
                        v["keyring_error"].as_str().map(str::to_string),
                    )
                })
            })));
        });
        Ok(())
    }

    async fn approval_key(&mut self, k: KeyEvent) -> Result<()> {
        match k.code {
            KeyCode::Down | KeyCode::PageDown => {
                self.approval_scroll = self
                    .approval_scroll
                    .saturating_add(if k.code == KeyCode::Down { 1 } else { 10 })
            }
            KeyCode::Up | KeyCode::PageUp => {
                self.approval_scroll = self
                    .approval_scroll
                    .saturating_sub(if k.code == KeyCode::Up { 1 } else { 10 })
            }
            _ => {}
        }
        // The card can appear while the user is typing: a key in that moment must not approve anything.
        if self.approval_at.elapsed() < Duration::from_millis(700) {
            return Ok(());
        }
        let Some(a) = self.approval() else {
            return Ok(());
        };
        let (id, plain) = (a.id.clone(), a.tool == "continue");
        match k.code {
            KeyCode::Char('y') => self.send("approve", json!({"id": id, "allow": true}), ""),
            KeyCode::Char('n') => self.send("approve", json!({"id": id, "allow": false}), ""),
            KeyCode::Char('a') if !plain => self.send(
                "approve",
                json!({"id": id, "allow": true, "always": true}),
                "",
            ),
            KeyCode::Char('e') if !plain => self.open_editor = Some(Outside::Approval),
            _ => {}
        }
        Ok(())
    }

    async fn input_key(&mut self, k: KeyEvent) -> Result<()> {
        if self.select.is_some() && !matches!(k.code, KeyCode::PageUp | KeyCode::PageDown) {
            self.clear_selection();
        }
        if matches!(k.code, KeyCode::Up | KeyCode::Down) && self.move_hint(k.code == KeyCode::Down)
        {
            return Ok(());
        }
        let enter_sends = self.cfg.ui.send_key == "enter";
        if k.code == KeyCode::Enter {
            let changed = k
                .modifiers
                .intersects(KeyModifiers::ALT | KeyModifiers::SHIFT);
            if changed == enter_sends {
                self.history.reset();
                self.input.insert("\n");
                return Ok(());
            }
            if self.accept_mention(true).await? || self.take_hint() {
                return Ok(());
            }
            return self.submit().await;
        }
        match k.code {
            KeyCode::Esc if self.editing.is_some() => {
                self.editing = None;
                self.chips.clear();
                self.history.reset();
                self.input.take();
            }
            KeyCode::Esc => {
                if let Some(draft) = self.history.cancel() {
                    self.input.set(draft);
                    self.hint_closed = false;
                } else {
                    self.focus = Focus::Transcript;
                }
            }
            KeyCode::Backspace
                if self.input.cursor == 0
                    && !self.chips.is_empty()
                    && !k.modifiers.intersects(KeyModifiers::CONTROL | KeyModifiers::ALT) =>
            {
                self.chips.pop();
            }
            KeyCode::Up | KeyCode::Down => {
                let down = k.code == KeyCode::Down;
                let shift = k.modifiers.contains(KeyModifiers::SHIFT);
                if !self.input.vertical(self.input_width, down, shift) {
                    if shift {
                        self.input.anchor.get_or_insert(self.input.cursor);
                        self.input.cursor = if down { self.input.text.len() } else { 0 };
                    } else if self.editing.is_none() {
                        if !down {
                            if let Some(entry) = self.history.up(&self.input.text) {
                                let entry = entry.to_string();
                                self.input.set(entry);
                                self.hint_for = (self.input.text.clone(), self.input.cursor);
                                self.hint_closed = true;
                            } else if !self.history.is_browsing() {
                                self.focus = Focus::Transcript;
                            }
                        } else if let Some(entry) = self.history.down() {
                            self.input.set(entry);
                            if self.history.is_browsing() {
                                self.hint_for = (self.input.text.clone(), self.input.cursor);
                                self.hint_closed = true;
                            } else {
                                self.hint_closed = false;
                            }
                        }
                    } else if !down {
                        self.focus = Focus::Transcript;
                    }
                }
            }
            KeyCode::PageUp | KeyCode::PageDown => {
                self.scroll_by(if k.code == KeyCode::PageUp { -10 } else { 10 })
            }
            _ => {
                if edit(&mut self.input, k) {
                    self.history.reset();
                    self.draft_dirty = Some(Instant::now());
                }
            }
        }
        Ok(())
    }

    async fn submit(&mut self) -> Result<()> {
        self.submit_inner(true).await
    }

    async fn submit_inner(&mut self, record_history: bool) -> Result<()> {
        let text = self.input.text.trim().to_string();
        if let Some(command) = text.strip_prefix('/')
            && let Some(name) = command
                .split_whitespace()
                .next()
                .filter(|n| hints::is_word(n))
        {
            if hints::command(name).is_none() {
                self.say(format!(
                    "There is no command /{name}. Type / to see them all"
                ));
                return Ok(());
            }
            let rest = command[name.len()..].trim().to_string();
            if record_history {
                self.history.push(&text);
            }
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
        if record_history {
            self.history.push(&text);
        }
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
        self.submit_inner(false).await
    }

    fn scroll_by(&mut self, by: isize) {
        let height = self.areas.transcript.height as usize;
        let max = self.rows.total.saturating_sub(height);
        self.scroll = self.scroll.saturating_add_signed(by).min(max);
        self.follow = self.scroll == max;
        self.cursor = self.cursor.clamp(
            self.scroll,
            (self.scroll + height)
                .saturating_sub(1)
                .min(self.rows.total.saturating_sub(1))
                .max(self.scroll),
        );
    }

    fn move_cursor(&mut self, to: usize) {
        let last = self.rows.total.saturating_sub(1);
        self.cursor = to.min(last);
        let height = (self.areas.transcript.height as usize).max(1);
        self.scroll = self
            .scroll
            .clamp((self.cursor + 1).saturating_sub(height), self.cursor);
        self.follow = self.cursor == last && self.select.is_none();
    }

    async fn transcript_key(&mut self, key: keys::Combo) -> Result<()> {
        if let (KeyCode::Char(c @ '0'..='9'), KeyModifiers::NONE) = key
            && !(c == '0' && self.number.is_none())
        {
            let digit = c as usize - '0' as usize;
            self.number = Some(self.number.unwrap_or(0) % 100 * 10 + digit);
            self.say(format!(
                "Block {}: y copies it, Y copies all code",
                self.number.unwrap_or(0)
            ));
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
            KeyCode::PageDown => {
                self.move_cursor(self.cursor + self.areas.transcript.height as usize)
            }
            KeyCode::PageUp => self.move_cursor(
                self.cursor
                    .saturating_sub(self.areas.transcript.height as usize),
            ),
            KeyCode::Left | KeyCode::Char('h') if self.select.is_some() => {
                self.column = self.column.min(width).saturating_sub(1)
            }
            KeyCode::Right | KeyCode::Char('l') if self.select.is_some() => {
                self.column = (self.column + 1).min(width.saturating_sub(1))
            }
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
            KeyCode::Down | KeyCode::Char('j') => {
                self.side_index = (self.side_index + 1).min(count.saturating_sub(1))
            }
            KeyCode::Up | KeyCode::Char('k') => self.side_index = self.side_index.saturating_sub(1),
            KeyCode::Enter => {
                if let Some(id) = self
                    .shown_sessions()
                    .get(self.side_index)
                    .map(|s| s.id.clone())
                {
                    self.open(&id, None).await?;
                    self.focus = Focus::Input;
                }
            }
            _ => match self.keymap.find(Scope::Sidebar, key) {
                Some("filter") => self.filtering = true,
                Some("show-archived") => {
                    (self.show_archived, self.side_index) = (!self.show_archived, 0)
                }
                Some("help") => return self.act("help", "").await,
                Some(name) => {
                    // These act on the highlighted chat, so open it first.
                    if let Some(id) = self
                        .shown_sessions()
                        .get(self.side_index)
                        .map(|s| s.id.clone())
                    {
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
        let was_theme = matches!(&self.overlay, Overlay::Pick(p) if p.kind == "theme" || p.kind == "transparent-surfaces");
        if let Overlay::Write(w) = &mut self.overlay {
            match combo(&k) {
                (KeyCode::Char('s'), KeyModifiers::CONTROL) => {
                    let (text, kind) = (w.input.take(), w.kind.clone());
                    self.overlay = Overlay::None;
                    return self.save_write_target(kind, text).await;
                }
                (KeyCode::Char('e'), KeyModifiers::CONTROL) => {
                    // Keep the overlay open and intact until the external editor succeeds.
                    let (kind, text) = (w.kind.clone(), w.input.text.clone());
                    self.open_editor = Some(Outside::DirectWithText(kind, text));
                }
                (KeyCode::Tab | KeyCode::BackTab, _)
                    if matches!(w.kind, WriteTarget::Prompt(_)) =>
                {
                    let WriteTarget::Prompt(scope) = w.kind else {
                        unreachable!()
                    };
                    if w.input.text != w.before && !w.warned {
                        w.warned = true;
                        w.hint = "Unsaved changes here — Ctrl+S saves, or Tab again discards and switches".into();
                        return Ok(());
                    }
                    let next = scope.next(k.code == KeyCode::BackTab);
                    let (title, hint, text) = self.load_write_target(&WriteTarget::Prompt(next))?;
                    if let Overlay::Write(w) = &mut self.overlay {
                        w.kind = WriteTarget::Prompt(next);
                        w.title = title;
                        w.hint = hint;
                        w.before = text.clone();
                        w.input.set(text);
                        w.scroll = 0;
                        w.follow_cursor = true;
                        w.warned = false;
                    }
                }
                (KeyCode::Esc, _) if w.input.text != w.before && !w.warned => {
                    w.warned = true;
                    w.hint = "Not saved yet. Esc again throws your changes away, Ctrl+S saves them"
                        .into();
                }
                (KeyCode::Esc, _) => self.overlay = Overlay::None,
                (KeyCode::Enter, _) => {
                    w.input.insert("\n");
                    w.follow_cursor = true;
                    w.warned = false;
                }
                (code @ (KeyCode::Up | KeyCode::Down | KeyCode::PageUp | KeyCode::PageDown), _) => {
                    let down = matches!(code, KeyCode::Down | KeyCode::PageDown);
                    let rows = if matches!(code, KeyCode::PageUp | KeyCode::PageDown) {
                        15
                    } else {
                        1
                    };
                    (0..rows).for_each(|_| {
                        w.input
                            .vertical(w.width, down, k.modifiers.contains(KeyModifiers::SHIFT));
                    });
                    w.follow_cursor = true;
                }
                _ => {
                    if edit(&mut w.input, k) {
                        w.follow_cursor = true;
                        w.warned = false;
                    }
                }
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
                KeyCode::Down | KeyCode::Char('j') => *scroll = scroll.saturating_add(1),
                KeyCode::Up | KeyCode::Char('k') => *scroll = scroll.saturating_sub(1),
                KeyCode::PageDown | KeyCode::Char(' ') => *scroll = scroll.saturating_add(15),
                KeyCode::PageUp => *scroll = scroll.saturating_sub(15),
                _ => self.overlay = Overlay::None,
            },
            Overlay::Media(m) => match k.code {
                KeyCode::Char('q') => self.overlay = Overlay::None,
                KeyCode::Left | KeyCode::Char('h') | KeyCode::Char('p') if !m.slides.is_empty() => {
                    m.playing = false;
                    m.index = if m.index == 0 {
                        m.slides.len() - 1
                    } else {
                        m.index - 1
                    };
                }
                KeyCode::Right | KeyCode::Char('l') | KeyCode::Char('n')
                    if !m.slides.is_empty() =>
                {
                    m.playing = false;
                    m.index = (m.index + 1) % m.slides.len();
                }
                KeyCode::Char(' ') if m.slides.len() > 1 => {
                    m.playing = !m.playing;
                    m.last_tick = Instant::now();
                }
                KeyCode::Char('o') => {
                    let target = m
                        .slides
                        .get(m.index)
                        .and_then(|s| s.source_path.clone().map(|p| (p, s.is_video)));
                    match target {
                        Some((path, is_video)) if path.is_file() => {
                            let prog = if is_video && has_bin("mpv") {
                                "mpv"
                            } else {
                                "xdg-open"
                            };
                            let spawned = std::process::Command::new(prog)
                                .arg(&path)
                                .stdin(std::process::Stdio::null())
                                .stdout(std::process::Stdio::null())
                                .stderr(std::process::Stdio::null())
                                .spawn();
                            match spawned {
                                Ok(_) => {
                                    self.say(format!("Opening {}", crate::media::file_name(&path)))
                                }
                                Err(e) => self.fail(format!("{prog}: {e}")),
                            }
                        }
                        _ => self.say("No local source file (only encrypted blob is stored)"),
                    }
                }
                _ => {}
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
                let mut preview_surfaces: Option<Vec<String>> = None;
                let mut preview_theme: Option<String> = None;
                match combo(&k) {
                    (KeyCode::Enter, _) => {
                        let kind = p.kind;
                        if let Some(sel) = p.multi.take() {
                            let values: Vec<String> = p
                                .items
                                .iter()
                                .enumerate()
                                .filter(|(i, _)| sel.contains(i))
                                .map(|(_, item)| item.value.clone())
                                .collect();
                            self.overlay = Overlay::None;
                            return self.picked_multi(kind, values).await;
                        }
                        let chosen = p.shown.get(p.index).map(|i| p.items[*i].value.clone());
                        self.overlay = Overlay::None;
                        return match chosen {
                            Some(value) => self.picked(kind, value).await,
                            None => Ok(()),
                        };
                    }
                    (KeyCode::Char(' '), KeyModifiers::NONE) if p.multi.is_some() => {
                        if let (Some(sel), Some(&idx)) = (p.multi.as_mut(), p.shown.get(p.index)) {
                            if !sel.remove(&idx) {
                                sel.insert(idx);
                            }
                            if p.kind == "transparent-surfaces" {
                                preview_surfaces = Some(
                                    p.items
                                        .iter()
                                        .enumerate()
                                        .filter(|(i, _)| sel.contains(i))
                                        .map(|(_, item)| item.value.clone())
                                        .collect(),
                                );
                            }
                        }
                    }
                    (KeyCode::Char('a'), KeyModifiers::CONTROL) if p.multi.is_some() => {
                        if let Some(sel) = p.multi.as_mut() {
                            let all_on =
                                !p.shown.is_empty() && p.shown.iter().all(|i| sel.contains(i));
                            for &idx in &p.shown {
                                if all_on {
                                    sel.remove(&idx);
                                } else {
                                    sel.insert(idx);
                                }
                            }
                            if p.kind == "transparent-surfaces" {
                                preview_surfaces = Some(
                                    p.items
                                        .iter()
                                        .enumerate()
                                        .filter(|(i, _)| sel.contains(i))
                                        .map(|(_, item)| item.value.clone())
                                        .collect(),
                                );
                            }
                        }
                    }
                    (KeyCode::Down | KeyCode::Tab, _) => {
                        p.index = (p.index + 1).min(p.shown.len().saturating_sub(1))
                    }
                    (KeyCode::Up | KeyCode::BackTab, _) => p.index = p.index.saturating_sub(1),
                    _ => {
                        if edit(&mut p.query, k) {
                            p.index = 0;
                            if p.kind == "search" {
                                let (client, done, query) =
                                    (self.client.clone(), self.done.clone(), p.query.text.clone());
                                tokio::spawn(async move {
                                    if let Ok(hits) =
                                        client.get("search", json!({"query": query})).await
                                    {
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
                    preview_theme = Some(name);
                }
                if let Some(name) = preview_theme {
                    self.set_theme(&name)?;
                }
                if let Some(names) = preview_surfaces {
                    self.preview_surfaces(&names)?;
                }
            }
        }
        Ok(())
    }

    fn set_theme(&mut self, name: &str) -> Result<()> {
        self.theme = theme::load_with(&self.paths, name, theme::Appearance::from_ui(&self.cfg.ui))?;
        self.theme_name = name.into();
        self.sync_picker_bg();
        if self.cfg.ui.transparency == "off" {
            self.images.clear();
        }
        self.cache.clear();
        self.live_doc = None;
        Ok(())
    }

    fn sync_picker_bg(&mut self) {
        if let Some(picker) = &mut self.picker {
            let bg = match (self.cfg.ui.transparency.as_str(), self.theme.background) {
                ("off", ratatui::style::Color::Rgb(r, g, b)) => Some((r, g, b)),
                _ => None,
            };
            picker.set_background_color(bg);
        }
    }

    pub(super) fn image_protocol_name(&self) -> &'static str {
        match self.picker.as_ref().map(ImagePicker::protocol_type) {
            Some(ProtocolType::Kitty) => "kitty",
            Some(ProtocolType::Sixel) => "sixel",
            Some(ProtocolType::Iterm2) => "iterm2",
            _ => "halfblocks",
        }
    }

    fn chip_media_slides(&self) -> Vec<(usize, MediaSlide)> {
        let mut out = Vec::new();
        for (idx, chip) in self.chips.iter().enumerate() {
            for slide in media_slides_from_parts(&chip.parts, &chip.label, chip.path.as_deref()) {
                out.push((idx, slide));
            }
        }
        out
    }

    fn open_media_slides(&mut self, slides: Vec<MediaSlide>, index: usize) {
        if slides.is_empty() {
            self.say("No images or videos to preview");
            return;
        }
        self.overlay = Overlay::Media(MediaView {
            index: index.min(slides.len() - 1),
            slides,
            playing: false,
            last_tick: Instant::now(),
        });
    }

    fn open_media_preview(&mut self) {
        let chip_slides: Vec<MediaSlide> =
            self.chip_media_slides().into_iter().map(|(_, s)| s).collect();
        if !chip_slides.is_empty() {
            self.open_media_slides(chip_slides, 0);
            return;
        }
        if let Some(m) = self.selected() {
            let slides = media_slides_from_parts(&m.parts, "media", None);
            if !slides.is_empty() {
                self.open_media_slides(slides, 0);
                return;
            }
        }
        if let Some(v) = &self.view {
            for m in v.messages.iter().rev() {
                let slides = media_slides_from_parts(&m.parts, "media", None);
                if !slides.is_empty() {
                    self.open_media_slides(slides, 0);
                    return;
                }
            }
        }
        self.say("No images or videos to preview");
    }

    fn open_media_at_row(&mut self, row: usize) -> bool {
        let Some((block, i)) = self.rows.locate(row) else {
            return false;
        };
        let target_blob = block.doc.rows[i]
            .image
            .as_ref()
            .and_then(|img| img.slots.first().map(|s| s.0.clone()));
        let Some(msg_idx) = block.message else {
            return false;
        };
        let Some(m) = self.view.as_ref().and_then(|v| v.messages.get(msg_idx)) else {
            return false;
        };
        let slides = media_slides_from_parts(&m.parts, "media", None);
        if slides.is_empty() {
            return false;
        }
        let index = target_blob
            .as_deref()
            .and_then(|b| slides.iter().position(|s| s.blob == b))
            .unwrap_or(0);
        self.open_media_slides(slides, index);
        true
    }

    fn preview_surfaces(&mut self, names: &[String]) -> Result<()> {
        let mode = if names.is_empty() { "off" } else { "custom" };
        let appearance = theme::Appearance {
            transparent: theme::Surfaces::from_config(mode, names),
            surface_opacity: self.cfg.ui.surface_opacity.clamp(0.0, 1.0) as f32,
        };
        self.theme = theme::load_with(&self.paths, &self.cfg.ui.theme, appearance)?;
        self.cache.clear();
        self.live_doc = None;
        Ok(())
    }

    fn pick(&mut self, title: &str, kind: &'static str, items: Vec<Item>) {
        let index = if kind == "theme" {
            items
                .iter()
                .position(|i| i.value == self.theme_name)
                .unwrap_or(0)
        } else {
            0
        };
        let shown = (0..items.len()).collect();
        self.overlay = Overlay::Pick(Pick {
            title: title.into(),
            kind,
            items,
            shown,
            query: Editor::default(),
            index,
            multi: None,
        });
    }

    fn pick_multi(
        &mut self,
        title: &str,
        kind: &'static str,
        items: Vec<Item>,
        selected: HashSet<usize>,
    ) {
        let shown = (0..items.len()).collect();
        self.overlay = Overlay::Pick(Pick {
            title: title.into(),
            kind,
            items,
            shown,
            query: Editor::default(),
            index: 0,
            multi: Some(selected),
        });
    }

    async fn picked_multi(&mut self, kind: &str, values: Vec<String>) -> Result<()> {
        match kind {
            "bulk-delete" => {
                if values.is_empty() {
                    self.say("No chats selected");
                } else {
                    let n = values.len();
                    let word = if n == 1 { "chat" } else { "chats" };
                    self.pending_delete = values;
                    self.prompt(
                        &format!("Delete {n} selected {word}?"),
                        "This cannot be undone. Type delete to confirm.",
                        "bulk-delete",
                        "delete",
                        "",
                        false,
                    );
                }
            }
            "transparent-surfaces" => {
                let mode = if values.is_empty() { "off" } else { "custom" };
                Config::edit(
                    &self.paths,
                    "config.toml",
                    &[
                        (
                            &["ui", "transparency"],
                            Some(toml::Value::String(mode.into())),
                        ),
                        (
                            &["ui", "transparent_surfaces"],
                            Some(toml::Value::Array(
                                values.into_iter().map(toml::Value::String).collect(),
                            )),
                        ),
                    ],
                )?;
                self.reload_config()?;
                if self.profiles.is_some() {
                    profiles::reload(self);
                }
            }
            "skills" => {
                // Names that are not listed here, such as another project's skills, stay as they are.
                let listed: Vec<String> = self.skills().into_iter().map(|s| s.name).collect();
                let mut off = self.cfg.skills.off.clone();
                off.retain(|n| !listed.contains(n));
                off.extend(listed.into_iter().filter(|n| !values.contains(n)));
                Config::set(
                    &self.paths,
                    "config.toml",
                    &["skills", "off"],
                    toml::Value::Array(off.into_iter().map(Into::into).collect()),
                )?;
                self.reload_config()?;
                self.say(format!(
                    "The model knows about {} skills from the next message",
                    values.len()
                ));
            }
            _ => {}
        }
        Ok(())
    }

    fn prompt(
        &mut self,
        title: &str,
        hint: &str,
        kind: &'static str,
        about: &str,
        value: &str,
        secret: bool,
    ) {
        let mut input = Editor::default();
        input.set(value.into());
        self.overlay = Overlay::Prompt(Prompt {
            title: title.into(),
            hint: hint.into(),
            kind,
            about: about.into(),
            secret,
            input,
        });
    }

    async fn picked(&mut self, kind: &str, value: String) -> Result<()> {
        match kind {
            "palette" => Box::pin(self.act(&value, "")).await?,
            "theme" => {
                self.set_theme(&value)?;
                self.cfg.ui.theme = value.clone();
                Config::set(
                    &self.paths,
                    "config.toml",
                    &["ui", "theme"],
                    toml::Value::String(value),
                )?;
                if self.profiles.is_some() {
                    profiles::reload(self);
                }
            }
            "model" => Box::pin(self.act("model", &value)).await?,
            "personality" => Box::pin(self.act("personality", &value)).await?,
            "skill" => Box::pin(self.act("skill", &value)).await?,
            "extension" => Box::pin(self.act("extensions", &value)).await?,
            "extension-card" => {
                let mut words = value.splitn(3, ' ');
                let mut next = || words.next().unwrap_or("");
                self.extension_action(next(), next(), next())?;
            }
            "profile" => profiles::answered(self, value)?,
            "prompt-preset" => {
                let text = Config::read_preset(&self.paths, &value)?;
                self.save_write_target(WriteTarget::Prompt(PromptScope::Chat), text)
                    .await?;
            }
            "template" => {
                if value == "\u{0}new" {
                    self.prompt(
                        "New template name",
                        "Letters, digits, dots and dashes.",
                        "template-new",
                        "",
                        "",
                        false,
                    );
                } else {
                    let text = Config::read_preset(&self.paths, &value)?;
                    self.input.insert(text.trim_end());
                    self.draft_dirty = Some(Instant::now());
                    self.focus = Focus::Input;
                    self.say(format!("Inserted template {value}"));
                }
            }
            "compare" => Box::pin(self.act("compare", &value)).await?,
            "file" => self.attach(Path::new(&value), "").await?,
            "search" => {
                if let Some((session, message)) = value.split_once(' ') {
                    let v: SessionView = self
                        .client
                        .get("session.get", json!({"session": session}))
                        .await?;
                    // The hit may be on another branch than the one last used.
                    if !v.messages.iter().any(|m| m.id == message) {
                        self.client
                            .call(
                                "session.goto",
                                json!({"session": session, "message": message}),
                            )
                            .await?;
                    }
                    self.open(session, Some(message)).await?;
                }
            }
            "tree" => {
                let id = self.session_id().context("no chat is open")?;
                self.client
                    .call("session.goto", json!({"session": id, "message": value}))
                    .await?;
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
            "find" if text.trim().is_empty() => {
                self.find_query.clear();
                self.find_hits.clear();
                self.find_index = 0;
                self.say("Cleared search highlights");
            }
            "find" => Box::pin(self.act("find", &text)).await?,
            "template-new" => {
                let name = text.trim();
                if !name.is_empty() {
                    if !self.input.text.trim().is_empty() {
                        Config::save_preset(&self.paths, name, &self.input.text)?;
                        self.say(format!("Saved template {name}"));
                    } else {
                        self.open_write(WriteTarget::Template(name.to_string()))?;
                    }
                }
            }
            "personality-new" if !text.trim().is_empty() => {
                let name = text.trim();
                let file = Config::personality_file(name)?;
                let path = self.paths.config.join(&file);
                if !path.exists() {
                    Config::save_personality(
                        &self.paths,
                        name,
                        &crate::config::Personality::default(),
                    )?;
                }
                profiles::open_personality(self, Some(name));
            }
            "personality-delete" => {
                if text.trim() == "delete" {
                    self.delete_personality(about).await?;
                } else {
                    self.say("Not deleted");
                }
            }
            "personality-export" if !text.trim().is_empty() => {
                let raw = crate::model::clean_path(text.trim());
                let out_path = std::path::absolute(crate::config::expand(&raw))?;
                if out_path
                    .extension()
                    .is_some_and(|e| e.eq_ignore_ascii_case("png"))
                {
                    anyhow::bail!("use a .json filename for Character Card export");
                }
                let p = Config::personality(&self.paths, about)?;
                let json = crate::character::export_card_v2_json(about, &p)?;
                if let Some(parent) = out_path.parent() {
                    std::fs::create_dir_all(parent)?;
                }
                write_private(&out_path, json.as_bytes())?;
                self.say(format!(
                    "Exported {about} to {}",
                    view::tilde(&out_path.display().to_string())
                ));
            }
            "pages" if !text.trim().is_empty() => self.attach(Path::new(about), &text).await?,
            "rename" if !text.trim().is_empty() => self.send(
                "session.update",
                json!({"session": id, "title": text.trim()}),
                "",
            ),
            "delete" if text.trim() == "delete" => {
                self.send("session.delete", json!({"session": id}), "Deleted")
            }
            "delete" => self.say("Not deleted"),
            "vault-reset" => {
                if text.trim() == "reset vault" {
                    self.client.call("vault.reset", json!({})).await?;
                    self.has_keyring = false;
                    self.has_passphrase = false;
                    self.lock_screen(true);
                    self.resume = None;
                    self.say("Vault and chats wiped. Press Enter for a fresh keyring-encrypted vault.");
                } else {
                    self.say("Vault was not reset");
                }
            }
            "bulk-delete" => {
                let ids = std::mem::take(&mut self.pending_delete);
                if text.trim() != about || ids.is_empty() {
                    self.say("Nothing was deleted");
                } else {
                    let n = ids.len();
                    let word = if n == 1 { "chat" } else { "chats" };
                    self.send(
                        "sessions.delete",
                        json!({"ids": ids}),
                        &format!("Deleted {n} {word}"),
                    );
                }
            }
            "export" => self.send(
                "export",
                json!({"session": id, "path": about, "format": "age", "passphrase": text}),
                &format!("Encrypted export written to {about}"),
            ),
            "export-plain" if text.trim() == "yes" => {
                let format = if about.ends_with(".json") {
                    "json"
                } else {
                    "markdown"
                };
                self.send(
                    "export",
                    json!({"session": id, "path": about, "format": format}),
                    &format!("Readable export written to {about}"),
                );
            }
            "import" => self.send(
                "import",
                json!({"path": about, "passphrase": text}),
                "Imported",
            ),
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
            let _ = done.send(Done::Attached {
                label,
                path,
                result,
            });
        });
    }

    /// Text from the clipboard or a terminal paste goes to whatever is being typed in.
    async fn insert(&mut self, text: String) -> Result<()> {
        let cleaned = || {
            let paths = pasted_paths(&text);
            if !paths.is_empty() {
                format_paths(&paths)
            } else {
                text.clone()
            }
        };
        match (&mut self.gate, &mut self.overlay) {
            (Some(g), _) => g.input.insert(text.trim()),
            (_, Overlay::Write(w)) => {
                let s = cleaned();
                w.input
                    .insert(&s.replace("\r\n", "\n").replace('\r', "\n"));
                w.follow_cursor = true;
                w.warned = false;
            }
            (_, Overlay::Prompt(p)) => p.input.insert(cleaned().trim()),
            (_, Overlay::Pick(p)) => {
                p.query.insert(cleaned().trim());
                p.index = 0;
                if p.kind == "search" {
                    let (client, done, query) =
                        (self.client.clone(), self.done.clone(), p.query.text.clone());
                    tokio::spawn(async move {
                        if let Ok(hits) = client.get("search", json!({"query": query})).await {
                            let _ = done.send(Done::Hits(query, hits));
                        }
                    });
                } else {
                    p.shown = fuzzy(&p.query.text, &p.items);
                    if p.kind == "theme"
                        && let Some(name) = p.shown.first().map(|i| p.items[*i].value.clone())
                    {
                        self.set_theme(&name)?;
                    }
                }
            }
            _ if self.profiles.is_some() => {
                if let Some(path) = pasted_path(&text) {
                    return profiles::drop_file(self, path);
                }
            }
            // Bracketed paste (e.g. Ctrl+Shift+V in xfce4-terminal) inserts text/location without attaching.
            _ => self.paste_location(cleaned()),
        }
        Ok(())
    }

    fn paste_location(&mut self, text: String) {
        self.history.reset();
        self.input.insert(&text);
        self.draft_dirty = Some(Instant::now());
    }

    async fn paste_attach(&mut self, text: String) -> Result<()> {
        let paths = pasted_paths(&text);
        if !paths.is_empty() {
            for path in paths {
                self.attach(&path, "").await?;
            }
            return Ok(());
        }
        if text.chars().count() > 2000 {
            let label = format!("pasted text, {} lines", text.lines().count());
            let tokens = crate::context::rough_tokens(&text);
            self.chips.push(Chip {
                label,
                tokens,
                parts: vec![Part::Document {
                    name: "pasted text".into(),
                    text,
                }],
                path: None,
            });
        } else {
            self.paste_location(text);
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
        if let Overlay::Write(w) = &self.overlay {
            return w.input.selected().map(str::to_string);
        }
        self.input.selected().map(str::to_string).or_else(|| {
            self.selection_range()
                .map(|(a, b)| text_between(&self.rows, a, b))
        })
    }

    /// Open or close the section at a row. The cursor ends up on its header.
    fn toggle(&mut self, row: usize) -> bool {
        let Some((key, head)) = self.rows.locate(row).and_then(|(block, i)| {
            let here = block.doc.rows[i].fold.clone();
            // Anywhere else in a message, the first section is meant.
            let (key, _) = here.or_else(|| block.doc.rows.iter().find_map(|r| r.fold.clone()))?;
            let head = block
                .doc
                .rows
                .iter()
                .position(|r| r.fold.as_ref().is_some_and(|f| f.1 && f.0 == key))?;
            Some((key, row - i + head))
        }) else {
            return false;
        };
        let open = self.rows.row(head).is_some_and(|r| {
            r.line
                .spans
                .first()
                .is_some_and(|s| s.content.starts_with('▾'))
        });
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

    /// The place in the transcript under the mouse.
    fn spot(&self, column: u16, row: u16) -> (usize, usize) {
        let area = self.areas.transcript;
        let y = row.clamp(area.y, area.bottom().saturating_sub(1)) - area.y;
        let x = if row < area.y {
            0
        } else {
            column
                .saturating_sub(area.x)
                .min(area.width.saturating_sub(1))
        };
        (
            (self.scroll + y as usize).min(self.rows.total.saturating_sub(1)),
            x as usize,
        )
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

    fn input_spot(&self, column: u16, row: u16) -> usize {
        let area = self.areas.input_field;
        let r = if row < area.y {
            self.input_scroll.saturating_sub(1)
        } else if row >= area.bottom() {
            self.input_scroll + area.height as usize
        } else {
            self.input_scroll + (row - area.y) as usize
        };
        let c = column.saturating_sub(area.x) as usize;
        self.input.offset_at(self.input_width, r, c)
    }

    async fn on_mouse(&mut self, m: event::MouseEvent) -> Result<()> {
        if self.gate.is_some() {
            return Ok(());
        }
        if let Overlay::Write(w) = &mut self.overlay {
            let area = self.areas.write_body;
            let at = Position::new(m.column, m.row);
            match m.kind {
                MouseEventKind::ScrollUp | MouseEventKind::ScrollDown => {
                    let total = w.input.lines(w.width).len();
                    let max = total.saturating_sub(area.height.max(1) as usize);
                    w.follow_cursor = false;
                    w.scroll = if m.kind == MouseEventKind::ScrollUp {
                        w.scroll.saturating_sub(3)
                    } else {
                        (w.scroll + 3).min(max)
                    };
                }
                MouseEventKind::Down(MouseButton::Left) if area.contains(at) => {
                    let r = w.scroll + (m.row - area.y) as usize;
                    let c = (m.column - area.x) as usize;
                    let pos = w.input.offset_at(w.width, r, c);
                    let again = self.click.1 == (m.column, m.row)
                        && self.click.2.elapsed() < Duration::from_millis(400);
                    self.click = (
                        if again { self.click.0 % 3 + 1 } else { 1 },
                        (m.column, m.row),
                        Instant::now(),
                    );
                    match self.click.0 {
                        2 => match w.input.word_range(pos) {
                            Some((a, b)) => (w.input.anchor, w.input.cursor) = (Some(a), b),
                            None => (w.input.anchor, w.input.cursor) = (Some(pos), pos),
                        },
                        3 => {
                            let (a, b) = w.input.line_range(pos);
                            (w.input.anchor, w.input.cursor) = (Some(a), b);
                        }
                        _ => (w.input.anchor, w.input.cursor) = (Some(pos), pos),
                    }
                    w.drag = true;
                    w.follow_cursor = true;
                }
                MouseEventKind::Drag(MouseButton::Left) if w.drag => {
                    let r = if m.row < area.y {
                        w.scroll.saturating_sub(1)
                    } else if m.row >= area.bottom() {
                        w.scroll + area.height as usize
                    } else {
                        w.scroll + (m.row - area.y) as usize
                    };
                    let c = m.column.saturating_sub(area.x) as usize;
                    w.input.cursor = w.input.offset_at(w.width, r, c);
                }
                MouseEventKind::Up(MouseButton::Left) if w.drag => {
                    w.drag = false;
                    if let Some(text) = w.input.selected().map(str::to_string) {
                        if self.cfg.ui.copy_on_select {
                            self.copy(text, "selection");
                        }
                    } else {
                        w.input.clear_selection();
                    }
                }
                _ => {}
            }
            return Ok(());
        }
        if matches!(
            m.kind,
            MouseEventKind::ScrollUp | MouseEventKind::ScrollDown
        ) {
            let up = m.kind == MouseEventKind::ScrollUp;
            match &mut self.overlay {
                Overlay::Text { scroll, .. } => {
                    *scroll = if up {
                        scroll.saturating_sub(3)
                    } else {
                        scroll.saturating_add(3)
                    };
                    return Ok(());
                }
                Overlay::Media(m) if !m.slides.is_empty() => {
                    m.playing = false;
                    m.index = if up {
                        if m.index == 0 {
                            m.slides.len() - 1
                        } else {
                            m.index - 1
                        }
                    } else {
                        (m.index + 1) % m.slides.len()
                    };
                    return Ok(());
                }
                Overlay::Pick(p) => {
                    p.index = if up {
                        p.index.saturating_sub(1)
                    } else {
                        (p.index + 1).min(p.shown.len().saturating_sub(1))
                    };
                    let preview = (p.kind == "theme")
                        .then(|| p.shown.get(p.index).map(|i| p.items[*i].value.clone()))
                        .flatten();
                    if let Some(name) = preview {
                        self.set_theme(&name)?;
                    }
                    return Ok(());
                }
                _ => {}
            }
        }
        if let (MouseEventKind::Down(MouseButton::Left), Overlay::Pick(p)) =
            (m.kind, &mut self.overlay)
        {
            let at = Position::new(m.column, m.row);
            if self.areas.pick_area.contains(at) {
                let clicked = self.areas.pick_skip + (m.row - self.areas.pick_area.y) as usize;
                if clicked < p.shown.len() {
                    let same = clicked == p.index;
                    p.index = clicked;
                    if let Some(sel) = p.multi.as_mut() {
                        let idx = p.shown[clicked];
                        if !sel.remove(&idx) {
                            sel.insert(idx);
                        }
                        if p.kind == "transparent-surfaces" {
                            let names: Vec<String> = p
                                .items
                                .iter()
                                .enumerate()
                                .filter(|(i, _)| sel.contains(i))
                                .map(|(_, it)| it.value.clone())
                                .collect();
                            self.preview_surfaces(&names)?;
                        }
                    } else if same {
                        let kind = p.kind;
                        let value = p.items[p.shown[clicked]].value.clone();
                        self.overlay = Overlay::None;
                        return self.picked(kind, value).await;
                    } else if p.kind == "theme" {
                        let name = p.items[p.shown[clicked]].value.clone();
                        self.set_theme(&name)?;
                    }
                }
            }
            return Ok(());
        }
        if !matches!(self.overlay, Overlay::None) {
            return Ok(());
        }
        if self.profiles.is_some() {
            return profiles::on_mouse(self, m);
        }
        let at = Position::new(m.column, m.row);
        let area = self.areas.transcript;
        match m.kind {
            MouseEventKind::ScrollUp | MouseEventKind::ScrollDown => {
                self.scroll_by(if m.kind == MouseEventKind::ScrollUp {
                    -3
                } else {
                    3
                });
                if self.drag.is_some() {
                    self.drag_on();
                }
            }
            MouseEventKind::Down(MouseButton::Left) => {
                if let Some(&(_, slide_idx)) = self
                    .areas
                    .preview_thumbs
                    .iter()
                    .find(|(rect, _)| rect.contains(at))
                {
                    let slides: Vec<MediaSlide> =
                        self.chip_media_slides().into_iter().map(|(_, s)| s).collect();
                    self.open_media_slides(slides, slide_idx);
                    return Ok(());
                }
                if self.areas.sidebar.contains(at) {
                    self.input.clear_selection();
                    self.input_drag = false;
                    self.focus = Focus::Sidebar;
                    if let Some(Some(i)) = self
                        .areas
                        .side_rows
                        .get((m.row - self.areas.sidebar.y) as usize)
                        .copied()
                    {
                        self.side_index = i;
                        if let Some(id) = self.shown_sessions().get(i).map(|s| s.id.clone()) {
                            self.open(&id, None).await?;
                        }
                    }
                } else if self.approval().is_none() && self.areas.input.contains(at) {
                    self.focus = Focus::Input;
                    self.select = None;
                    self.drag = None;
                    if self.areas.input_field.contains(at) && !self.input.text.is_empty() {
                        let again = self.click.1 == (m.column, m.row)
                            && self.click.2.elapsed() < Duration::from_millis(400);
                        self.click = (
                            if again { self.click.0 % 3 + 1 } else { 1 },
                            (m.column, m.row),
                            Instant::now(),
                        );
                        let pos = self.input_spot(m.column, m.row);
                        match self.click.0 {
                            2 => match self.input.word_range(pos) {
                                Some((a, b)) => {
                                    (self.input.anchor, self.input.cursor) = (Some(a), b)
                                }
                                None => (self.input.anchor, self.input.cursor) = (Some(pos), pos),
                            },
                            3 => {
                                let (a, b) = self.input.line_range(pos);
                                (self.input.anchor, self.input.cursor) = (Some(a), b);
                            }
                            _ => (self.input.anchor, self.input.cursor) = (Some(pos), pos),
                        }
                        self.input_drag = true;
                    } else {
                        self.input.clear_selection();
                        self.input_drag = false;
                    }
                } else if area.contains(at) && self.rows.total > 0 {
                    self.input.clear_selection();
                    self.input_drag = false;
                    let again = self.click.1 == (m.column, m.row)
                        && self.click.2.elapsed() < Duration::from_millis(400);
                    self.click = (
                        if again { self.click.0 % 3 + 1 } else { 1 },
                        (m.column, m.row),
                        Instant::now(),
                    );
                    self.select = None;
                    let spot = self.spot(m.column, m.row);
                    let range = match self.click.0 {
                        2 => word_at(&self.rows, spot),
                        3 => Some(line_at(&self.rows, spot.0)),
                        _ => None,
                    };
                    self.drag = Some(Drag {
                        anchor: range.map_or(spot, |r| r.0),
                        moved: range.is_some(),
                        edge: 0,
                        mouse: (m.column, m.row),
                    });
                    if let Some((from, to)) = range {
                        self.follow = false;
                        self.select = Some(from);
                        (self.cursor, self.column) = to;
                    }
                }
            }
            MouseEventKind::Drag(MouseButton::Left) => {
                if self.input_drag {
                    self.input.cursor = self.input_spot(m.column, m.row);
                } else if let Some(d) = &mut self.drag {
                    d.mouse = (m.column, m.row);
                    d.edge = if m.row < area.y {
                        -1
                    } else {
                        isize::from(m.row >= area.bottom())
                    };
                    d.moved = true;
                    self.drag_on();
                }
            }
            MouseEventKind::Up(MouseButton::Left) => {
                if self.input_drag {
                    self.input_drag = false;
                    if let Some(text) = self.input.selected().map(str::to_string) {
                        if self.cfg.ui.copy_on_select {
                            self.copy(text, "selection");
                        }
                    } else {
                        self.input.clear_selection();
                    }
                    return Ok(());
                }
                let Some(d) = self.drag.take() else {
                    return Ok(());
                };
                if d.moved {
                    if self.cfg.ui.copy_on_select
                        && let Some(text) = self.selected_text()
                    {
                        self.copy(text, "selection");
                    }
                    return Ok(());
                }
                // Ctrl+Click opens a link if one is on the clicked row.
                let row = d.anchor.0;
                if m.modifiers.contains(KeyModifiers::CONTROL) && self.open_link_at(row) {
                    return Ok(());
                }
                let found = self.rows.locate(row).map(|(b, i)| {
                    let r = &b.doc.rows[i];
                    (
                        r.fold.as_ref().is_some_and(|f| f.1),
                        r.code.and_then(|c| b.doc.codes.get(c)).cloned(),
                        r.image.is_some(),
                    )
                });
                match found {
                    Some((true, _, _)) => drop(self.toggle(row)),
                    Some((_, Some(code), _)) => self.copy(code, "code block"),
                    Some((_, _, true)) => {
                        self.open_media_at_row(row);
                    }
                    // The focus stays, so typing after a click still goes to the message box. Tab goes to this row.
                    _ => self.move_cursor(row),
                }
            }
            _ => {}
        }
        Ok(())
    }

    fn load_images(&mut self) {
        let mut seen = HashSet::new();
        let wanted: Vec<(String, u16, u16)> = std::mem::take(&mut self.wanted_images)
            .into_iter()
            .filter(|k| k.1 > 0 && k.2 > 0 && seen.insert(k.clone()))
            .collect();
        if wanted.is_empty() {
            return;
        }
        if self.images.len() > 96 {
            let active_blob = match &self.overlay {
                Overlay::Media(m) => m.slides.get(m.index).map(|s| s.blob.clone()),
                _ => None,
            };
            self.images
                .retain(|k, _| active_blob.as_deref() == Some(k.0.as_str()));
        }
        for key in wanted {
            if self.images.contains_key(&key) {
                continue;
            }
            self.images.insert(key.clone(), None);
            let Some(picker) = self.picker.clone().filter(|_| self.cfg.ui.images) else {
                continue;
            };
            let (client, done) = (self.client.clone(), self.done.clone());
            let (id, cols, rows) = key.clone();
            tokio::spawn(async move {
                let Ok(v) = client.call("blob", json!({"id": id})).await else {
                    return;
                };
                let made = tokio::task::spawn_blocking(move || {
                    let img = image::load_from_memory(&B64.decode(v.as_str()?).ok()?).ok()?;
                    picker
                        .new_protocol(
                            img,
                            ratatui::layout::Size::new(cols.max(1), rows.max(1)),
                            ratatui_image::Resize::Fit(None),
                        )
                        .ok()
                });
                let _ = done.send(Done::Image(key, made.await.ok().flatten()));
            });
        }
    }

    /// True while something on screen moves by itself.
    fn moving(&self) -> bool {
        !self.busy_sessions.is_empty()
            || self.gate.as_ref().is_some_and(|g| g.working)
            || matches!(&self.overlay, Overlay::Media(m) if m.playing && m.slides.len() > 1)
    }

    /// True while something on screen needs smooth frames.
    fn gliding(&self) -> bool {
        self.busy()
            || self.fold_anim.is_some()
            || self.drag.as_ref().is_some_and(|d| d.edge != 0)
            || (self.overlay_open && self.overlay_since.elapsed() < view::UNFOLD_TIME)
    }
}

/// Whether a folder is opened to the tools just by working in it.
fn opens(cfg: &Config, dir: &Path) -> bool {
    let reach = Reach {
        cwd: Some(dir.into()),
        ..Default::default()
    };
    crate::tools::scoped(cfg, &reach, &[])
        .tools
        .roots
        .first()
        .is_some_and(|r| Path::new(r) == dir.canonicalize().unwrap_or_default())
}

/// Apply a key to a text field. False if the key means nothing here.
fn edit(e: &mut Editor, k: KeyEvent) -> bool {
    let (ctrl, alt, shift) = (
        k.modifiers.contains(KeyModifiers::CONTROL),
        k.modifiers.contains(KeyModifiers::ALT),
        k.modifiers.contains(KeyModifiers::SHIFT),
    );
    match k.code {
        KeyCode::Char('a') if ctrl => e.home(false),
        KeyCode::Char('w') if ctrl => e.delete_word(),
        KeyCode::Char('h') if ctrl => e.delete_word(),
        KeyCode::Char('u') if ctrl => e.delete_to_start(),
        KeyCode::Char('b') if alt => e.word_left(shift),
        KeyCode::Char('f') if alt => e.word_right(shift),
        KeyCode::Char('d') if alt => e.delete_word_forward(),
        KeyCode::Char(c) if !ctrl && !alt => e.insert(c.encode_utf8(&mut [0; 4])),
        KeyCode::Left if ctrl => e.word_left(shift),
        KeyCode::Right if ctrl => e.word_right(shift),
        KeyCode::Left => e.left(shift),
        KeyCode::Right => e.right(shift),
        KeyCode::Home => e.home(shift),
        KeyCode::End => e.end(shift),
        KeyCode::Backspace if ctrl || alt => e.delete_word(),
        KeyCode::Backspace => e.backspace(),
        KeyCode::Delete if ctrl || alt => e.delete_word_forward(),
        KeyCode::Delete => e.delete(),
        _ => return false,
    }
    true
}

pub(super) fn has_bin(name: &str) -> bool {
    if name.contains('/') {
        return Path::new(name).is_file();
    }
    std::env::split_paths(&std::env::var_os("PATH").unwrap_or_default())
        .any(|d| d.join(name).is_file())
}

fn is_vi(raw: &str) -> bool {
    let first = raw.split_whitespace().next().unwrap_or("");
    let bin = first.rsplit('/').next().unwrap_or(first);
    matches!(bin, "vi" | "vim" | "nvim")
}

fn gui_editor_spec(bin: &str) -> Option<&'static str> {
    match bin {
        "kate" => Some("kate -b"),
        "kwrite" => Some("kwrite"),
        "gnome-text-editor" => Some("gnome-text-editor --standalone"),
        "gedit" => Some("gedit --standalone"),
        "mousepad" => Some("mousepad --disable-server"),
        "xed" => Some("xed --standalone"),
        "featherpad" => Some("featherpad --standalone"),
        "code" => Some("code --wait"),
        "codium" => Some("codium --wait"),
        "zed" => Some("zed --wait"),
        "zeditor" => Some("zeditor --wait"),
        "subl" => Some("subl --wait"),
        _ => None,
    }
}

fn normalize_editor(raw: &str, gui_display: bool) -> ChosenEditor {
    let trimmed = raw.trim();
    let first = trimmed.split_whitespace().next().unwrap_or(trimmed);
    let bin = first.rsplit('/').next().unwrap_or(first);
    let has_flags = trimmed.split_whitespace().count() > 1;
    let spec = gui_editor_spec(bin);
    if !has_flags && let Some(cmd) = spec {
        return ChosenEditor {
            cmd: cmd.into(),
            label: bin.into(),
            gui: gui_display,
        };
    }
    ChosenEditor {
        cmd: trimmed.into(),
        label: bin.into(),
        gui: gui_display && spec.is_some(),
    }
}

fn desktop_editor_bin(desktop: &str) -> Option<&'static str> {
    let d = desktop.to_lowercase();
    for (needle, bin) in [
        ("kate", "kate"),
        ("kwrite", "kwrite"),
        ("texteditor", "gnome-text-editor"),
        ("gnome-text-editor", "gnome-text-editor"),
        ("gedit", "gedit"),
        ("mousepad", "mousepad"),
        ("xed", "xed"),
        ("featherpad", "featherpad"),
        ("codium", "codium"),
        ("code", "code"),
        ("zed", "zed"),
        ("subl", "subl"),
    ] {
        if d.contains(needle) {
            return Some(bin);
        }
    }
    None
}

fn resolve_editor(
    cfg_editor: &str,
    visual: Option<&str>,
    editor_env: Option<&str>,
    gui_display: bool,
    xdg_desktop: Option<&str>,
    mut exists: impl FnMut(&str) -> bool,
) -> Option<ChosenEditor> {
    if !cfg_editor.trim().is_empty() {
        return Some(normalize_editor(cfg_editor, gui_display));
    }
    if let Some(v) = visual.map(str::trim).filter(|v| !v.is_empty() && !is_vi(v)) {
        return Some(normalize_editor(v, gui_display));
    }
    if gui_display {
        if let Some(bin) = xdg_desktop
            .and_then(desktop_editor_bin)
            .filter(|b| exists(b))
        {
            return Some(normalize_editor(bin, true));
        }
        for bin in [
            "kate",
            "kwrite",
            "gnome-text-editor",
            "gedit",
            "mousepad",
            "xed",
            "featherpad",
            "zed",
            "zeditor",
            "code",
            "codium",
            "subl",
        ] {
            if exists(bin) {
                return Some(normalize_editor(bin, true));
            }
        }
    }
    if let Some(e) = editor_env
        .map(str::trim)
        .filter(|e| !e.is_empty() && !is_vi(e))
    {
        return Some(normalize_editor(e, gui_display));
    }
    for bin in ["nano", "micro"] {
        if exists(bin) {
            return Some(normalize_editor(bin, false));
        }
    }
    if let Some(v) = visual.map(str::trim).filter(|v| !v.is_empty()) {
        return Some(normalize_editor(v, gui_display));
    }
    if let Some(e) = editor_env.map(str::trim).filter(|e| !e.is_empty()) {
        return Some(normalize_editor(e, gui_display));
    }
    ["nvim", "vim", "vi"]
        .into_iter()
        .find(|b| exists(b))
        .map(|b| normalize_editor(b, false))
}

pub(super) fn chosen_editor(cfg: &Config) -> Option<ChosenEditor> {
    let gui_display = std::env::var_os("SSH_CONNECTION").is_none()
        && (std::env::var_os("WAYLAND_DISPLAY").is_some() || std::env::var_os("DISPLAY").is_some());
    let env_nonempty = |k| std::env::var(k).ok().filter(|v| !v.trim().is_empty());
    let visual = env_nonempty("VISUAL");
    let editor_env = env_nonempty("EDITOR");
    let xdg = if gui_display && cfg.ui.editor.trim().is_empty() {
        ["text/markdown", "text/plain"]
            .into_iter()
            .find_map(|mime| {
                let out = std::process::Command::new("xdg-mime")
                    .args(["query", "default", mime])
                    .stdin(std::process::Stdio::null())
                    .stderr(std::process::Stdio::null())
                    .output()
                    .ok()?;
                let s = String::from_utf8(out.stdout).ok()?.trim().to_string();
                (!s.is_empty()).then_some(s)
            })
    } else {
        None
    };
    resolve_editor(
        &cfg.ui.editor,
        visual.as_deref(),
        editor_env.as_deref(),
        gui_display,
        xdg.as_deref(),
        has_bin,
    )
}

fn editor_temp_path(paths: &Paths, what: &Outside) -> PathBuf {
    let id = crate::store::new_id();
    let short = &id[..8.min(id.len())];
    let (prefix, ext) = match what {
        Outside::Approval => ("approval", "json"),
        Outside::Message => ("message", "md"),
        Outside::Direct(t) | Outside::DirectWithText(t, _) => match t {
            WriteTarget::Prompt(PromptScope::Rules) => ("rules", "md"),
            WriteTarget::Prompt(_) | WriteTarget::ProfileNamed(_) => ("system-prompt", "md"),
            WriteTarget::Notes => ("chat-notes", "md"),
            WriteTarget::Template(_) => ("template", "md"),
            WriteTarget::PersonalityField { .. } => ("personality", "md"),
        },
    };
    paths.runtime.join(format!("{prefix}-{short}.{ext}"))
}

fn run_editor_command(cmd: &str, label: &str, path: &Path, gui: bool) -> Result<String> {
    let mut command = std::process::Command::new("sh");
    command
        .arg("-c")
        .arg(format!("{cmd} \"$1\""))
        .arg("sh")
        .arg(path);
    if gui {
        command
            .stdin(std::process::Stdio::null())
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null());
    }
    let status = command.status();
    let content = std::fs::read_to_string(path);
    let _ = std::fs::remove_file(path);
    let status = status?;
    anyhow::ensure!(
        status.success(),
        "{label} did not finish normally; nothing was changed"
    );
    Ok(content?)
}

fn enter_screen() -> Result<()> {
    terminal::enable_raw_mode()?;
    let mut out = std::io::stdout();
    execute!(
        out,
        terminal::EnterAlternateScreen,
        event::EnableBracketedPaste,
        event::EnableMouseCapture
    )?;
    // Lets Shift+Enter arrive as its own key where the terminal can do that.
    let _ = execute!(
        out,
        event::PushKeyboardEnhancementFlags(
            event::KeyboardEnhancementFlags::DISAMBIGUATE_ESCAPE_CODES
        )
    );
    Ok(())
}

fn leave_screen() {
    let mut out = std::io::stdout();
    let _ = execute!(out, event::PopKeyboardEnhancementFlags);
    let _ = execute!(
        out,
        event::DisableMouseCapture,
        event::DisableBracketedPaste,
        terminal::LeaveAlternateScreen,
        crossterm::cursor::Show
    );
    let _ = terminal::disable_raw_mode();
}

struct Screen;
impl Drop for Screen {
    fn drop(&mut self) {
        leave_screen();
    }
}

pub async fn run(
    paths: Paths,
    client: Client,
    mut events: mpsc::UnboundedReceiver<Event>,
    profile: Option<String>,
    mode: Mode,
) -> Result<()> {
    // The daemon unloads the model when the last window is gone, so it has to know that this is one.
    if client.call("window.open", json!({})).await.is_err() {
        anyhow::bail!(
            "lostrad is still running an older version. Restart it with: systemctl --user restart lostrad"
        );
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
    // Probe once before EventStream starts reading stdin; toggling ui.images later reuses this picker.
    app.picker =
        Some(ImagePicker::from_query_stdio().unwrap_or_else(|_| ImagePicker::halfblocks()));
    app.sync_picker_bg();
    let mut screen =
        ratatui::Terminal::new(ratatui::backend::CrosstermBackend::new(std::io::stdout()))?;
    let mut keys = EventStream::new();
    app.refresh().await?;
    let mut polled = Instant::now() - Duration::from_secs(60);
    let mut slow = 0;
    while !app.quit {
        let last = Instant::now();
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
        if let Overlay::Media(m) = &mut app.overlay
            && m.playing
            && !app.reduced
            && m.slides.len() > 1
            && m.last_tick.elapsed() >= Duration::from_millis(650)
        {
            m.index = (m.index + 1) % m.slides.len();
            m.last_tick = Instant::now();
        }
        let _ = execute!(std::io::stdout(), terminal::BeginSynchronizedUpdate);
        screen.draw(|f| view::draw(f, &mut app))?;
        let _ = execute!(std::io::stdout(), terminal::EndSynchronizedUpdate);
        // Over a slow connection, motion only adds lag.
        slow = if last.elapsed() > Duration::from_millis(80) {
            slow + 1
        } else {
            0
        };
        if slow >= 5 && !app.reduced && std::env::var_os("SSH_CONNECTION").is_some() {
            app.reduced = true;
        }
        app.load_images();
        if app.gate.is_none() && polled.elapsed() > Duration::from_secs(5) {
            polled = Instant::now();
            let done = app.done.clone();
            tokio::spawn(async move {
                let _ = done.send(Done::Vram(crate::setup::vram().await));
            });
        }
        let wait = Duration::from_millis(match () {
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
                // Take everything that is already waiting (capped), so fast streams do not lag input or redraw per token.
                for _ in 0..32 {
                    match events.try_recv() {
                        Ok(event) => result = result.and(app.on_event(event).await),
                        Err(_) => break,
                    }
                }
                result
            }
            Some(d) = done.recv() => app.on_done(d).await,
            _ = tokio::time::sleep(wait) => Ok(()),
        };
        if let Err(e) = result {
            app.fail(e);
        }
        if app
            .notice
            .as_ref()
            .is_some_and(|n| n.2.elapsed() > Duration::from_secs(if n.1 { 30 } else { 6 }))
        {
            app.notice = None;
        }
        if app
            .draft_dirty
            .is_some_and(|d| d.elapsed() > Duration::from_secs(1))
        {
            app.save_draft().await;
        }
        if let Some(what) = app.open_editor.take() {
            let Some(chosen) = chosen_editor(&app.cfg) else {
                app.fail("no editor was found; set ui.editor or install nano");
                continue;
            };
            let text = match (&what, app.approval()) {
                (Outside::Approval, Some(a)) => Ok(serde_json::to_string_pretty(&a.args)?),
                (Outside::Direct(target), _) => app.load_write_target(target).map(|(_, _, t)| t),
                (Outside::DirectWithText(_, t), _) => Ok(t.clone()),
                _ => Ok(app.input.text.clone()),
            };
            let text = match text {
                Ok(t) => t,
                Err(e) => {
                    app.fail(e);
                    continue;
                }
            };
            let path = editor_temp_path(&app.paths, &what);
            if let Err(e) = write_private(&path, text.as_bytes()) {
                app.fail(e);
                continue;
            }
            if chosen.gui {
                app.say(format!(
                    "Opened in {} — save and close the file there when done",
                    chosen.label
                ));
                let (done, cmd, label) = (app.done.clone(), chosen.cmd, chosen.label);
                tokio::task::spawn_blocking(move || {
                    let result = run_editor_command(&cmd, &label, &path, true);
                    let _ = done.send(Done::Edited { what, result });
                });
            } else {
                drop(keys);
                leave_screen();
                let edited = run_editor_command(&chosen.cmd, &chosen.label, &path, false);
                enter_screen()?;
                screen.clear()?;
                keys = EventStream::new();
                app.apply_edited(what, edited).await?;
            }
        }
    }
    // Ctrl+C closes at once, so a text that was never sent has to survive it.
    if app.gate.is_none()
        && app.view.is_none()
        && !app.input.text.trim().is_empty()
        && !app.input.text.starts_with('/')
        && app.ensure_session().await.is_ok()
    {
        app.draft_dirty = Some(Instant::now());
    }
    app.save_draft().await;
    if app.detach {
        let _ = app.client.call("window.detach", json!({})).await;
    }
    drop(guard);
    if matches!(app.engine, State::Ready { .. } | State::Starting { .. }) {
        println!(
            "{}",
            if app.detach {
                "The model keeps running. `lostra stop` frees its memory."
            } else {
                "Unloading the model."
            }
        );
    }
    Ok(())
}

fn media_slides_from_parts(
    parts: &[Part],
    fallback_label: &str,
    source_path: Option<&Path>,
) -> Vec<MediaSlide> {
    let mut out = Vec::new();
    let src = source_path.map(Path::to_path_buf);
    let mut i = 0;
    while i < parts.len() {
        if let Part::Text { text } = &parts[i]
            && let Some((vname, dur)) = view::parse_video_header(text)
        {
            let mut j = i + 1;
            let mut frames = Vec::new();
            while j + 1 < parts.len() {
                if let (Part::Text { text: ts_text }, Part::Image { blob, w, h, .. }) =
                    (&parts[j], &parts[j + 1])
                    && let Some(ts) = view::parse_timestamp(ts_text)
                {
                    frames.push((blob.clone(), ts.to_string(), *w, *h));
                    j += 2;
                } else {
                    break;
                }
            }
            if !frames.is_empty() {
                let total = frames.len();
                for (k, (blob, ts, w, h)) in frames.into_iter().enumerate() {
                    out.push(MediaSlide {
                        blob,
                        title: vname.to_string(),
                        detail: format!("frame {}/{total} · {ts} / {dur} · {w}×{h}", k + 1),
                        source_path: src.clone(),
                        is_video: true,
                    });
                }
                i = j;
                continue;
            }
        }
        if let Part::Image { blob, name, w, h } = &parts[i] {
            let is_video = src
                .as_deref()
                .is_some_and(|p| crate::media::kind(p) == "video");
            out.push(MediaSlide {
                blob: blob.clone(),
                title: if name.is_empty() {
                    fallback_label.to_string()
                } else {
                    name.clone()
                },
                detail: format!("{w}×{h}"),
                source_path: src.clone(),
                is_video,
            });
        }
        i += 1;
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    fn dusk() -> Theme {
        theme::load(
            &crate::config::test_paths(tempfile::tempdir().unwrap().path()),
            "lostra-dusk",
        )
        .unwrap()
    }

    #[test]
    fn sections_open_and_close() {
        let t = dusk();
        let m = |role, parts| Message::new("s", None, role, parts);
        let call = m(
            Role::Assistant,
            vec![
                Part::Reasoning {
                    text: "hm\nyes".into(),
                    secs: 3.0,
                },
                Part::ToolCall {
                    id: "1".into(),
                    name: "shell".into(),
                    args: r#"{"command":"ls -l"}"#.into(),
                },
            ],
        );
        let result = |ok, text: &str| {
            m(
                Role::Tool,
                vec![Part::ToolResult {
                    id: "1".into(),
                    name: "shell".into(),
                    text: text.into(),
                    ok,
                    handle: None,
                }],
            )
        };
        let args = HashMap::from([("1", r#"{"command":"ls -l"}"#)]);
        let draw = |m: &Message, open: bool, answered: &HashSet<&str>| {
            let look = view::Look {
                t: &t,
                width: 60,
                sibling: None,
                open: &|_, _| open,
                args: &args,
                answered,
                show_thinking: false,
                tight: false,
                busy: false,
                show_images: true,
                full_media: false,
                session_profile: "",
                speaker: "",
            };
            view::message_block(m, &look)
                .rows
                .iter()
                .map(|r| r.line.to_string())
                .collect::<Vec<_>>()
                .join("\n")
        };
        let (none, one) = (HashSet::new(), HashSet::from(["1"]));
        assert_eq!(draw(&call, false, &one), "▸ ◈ Thought for 3s\n");
        assert_eq!(draw(&call, true, &one), "▾ ◈ Thought for 3s\n  hm\n  yes\n");
        let unanswered = draw(&call, false, &none);
        assert!(
            unanswered.contains("shell  ls -l") && unanswered.contains("did not run"),
            "{unanswered}"
        );
        let head = |mark: &str, sum: &str| {
            format!(
                "{:<width$}{sum}\n",
                format!("{mark} ✓ shell  ls -l"),
                width = 60 - sum.len()
            )
        };
        assert_eq!(
            draw(&result(true, "a\nb"), false, &one),
            head("▸", "2 lines")
        );
        assert_eq!(
            draw(&result(true, "a\nb"), true, &one),
            head("▾", "2 lines") + "  $ ls -l\n  a\n  b\n"
        );
        assert!(
            draw(&result(false, "boom\nmore"), false, &one).contains("failed\n  boom"),
            "a failure shows its reason while closed"
        );
    }

    #[test]
    fn thoughts_and_answers_do_not_touch() {
        let t = dusk();
        let m = Message::new(
            "s",
            None,
            Role::Assistant,
            vec![
                Part::Reasoning {
                    text: "hm".into(),
                    secs: 3.0,
                },
                Part::Text {
                    text: "Answer\n\n```\ncode\n```".into(),
                },
            ],
        );
        let (args, answered) = Default::default();
        let look = view::Look {
            t: &t,
            width: 40,
            sibling: None,
            open: &|_, _| true,
            args: &args,
            answered: &answered,
            show_thinking: false,
            tight: false,
            busy: false,
            show_images: true,
            full_media: false,
            session_profile: "",
            speaker: "",
        };
        let rows = view::message_block(&m, &look).rows;
        let seen: Vec<(String, Option<markdown::Fill>)> = rows
            .iter()
            .map(|r| (r.line.to_string(), r.card.map(|c| c.fill)))
            .collect();
        use markdown::Fill::{Body, Head};
        let want = [
            ("▾ ◈ Thought for 3s", Some(Head)),
            ("  hm", Some(Body)),
            ("", None),
            ("Answer", None),
            ("╭ 1 text  ⧉ copy", Some(Body)),
            ("│ code", Some(Body)),
            ("╰", Some(Body)),
            ("", None),
        ];
        assert_eq!(seen, want.map(|(s, f)| (s.to_string(), f)));
    }

    #[test]
    fn editor_prefers_desktop_and_nano_never_default_vi() {
        let has = |list: &'static [&'static str]| move |name: &str| list.contains(&name);
        assert_eq!(
            resolve_editor(
                "",
                None,
                Some("vim"),
                true,
                Some("org.kde.kate.desktop"),
                has(&["kate", "nano", "vim"])
            ),
            Some(ChosenEditor {
                cmd: "kate -b".into(),
                label: "kate".into(),
                gui: true
            })
        );
        assert_eq!(
            resolve_editor(
                "",
                None,
                Some("vim"),
                false,
                Some("org.kde.kate.desktop"),
                has(&["kate", "nano", "vim"])
            ),
            Some(ChosenEditor {
                cmd: "nano".into(),
                label: "nano".into(),
                gui: false
            })
        );
        assert_eq!(
            resolve_editor("kate", None, None, true, None, has(&[])),
            Some(ChosenEditor {
                cmd: "kate -b".into(),
                label: "kate".into(),
                gui: true
            })
        );
        assert_eq!(
            resolve_editor("kwrite", None, None, true, None, has(&[])),
            Some(ChosenEditor {
                cmd: "kwrite".into(),
                label: "kwrite".into(),
                gui: true
            })
        );
        assert_eq!(
            resolve_editor("nano", None, None, true, None, has(&[])),
            Some(ChosenEditor {
                cmd: "nano".into(),
                label: "nano".into(),
                gui: false
            })
        );
        assert_eq!(
            resolve_editor("", Some("nvim"), None, false, None, has(&["nvim"])),
            Some(ChosenEditor {
                cmd: "nvim".into(),
                label: "nvim".into(),
                gui: false
            })
        );
    }

    #[test]
    fn edit_handles_ctrl_h_ctrl_backspace_ctrl_delete_and_alt_d() {
        let mut e = Editor::default();
        e.set("one two three four".into());
        assert!(edit(&mut e, KeyEvent::new(KeyCode::Char('h'), KeyModifiers::CONTROL)));
        assert_eq!(e.text, "one two three ");
        assert!(edit(&mut e, KeyEvent::new(KeyCode::Backspace, KeyModifiers::CONTROL)));
        assert_eq!(e.text, "one two ");
        e.cursor = 0;
        assert!(edit(&mut e, KeyEvent::new(KeyCode::Delete, KeyModifiers::CONTROL)));
        assert_eq!(e.text, " two ");
        assert!(edit(&mut e, KeyEvent::new(KeyCode::Char('d'), KeyModifiers::ALT)));
        assert_eq!(e.text, " ");
    }
}
