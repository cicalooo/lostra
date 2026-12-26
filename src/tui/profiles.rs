//! The profile editor: every setting of a model, with what it does. Changes are saved as they are made.
use super::{App, Editor, Focus, Item, Overlay, Prompt, view};
use crate::config::{Config, DEFAULT_CONFIG, EngineKind, Paths, expand, write_private};
use crate::engine;
use crate::model::{self, ModelInfo};
use anyhow::{Context, Result, bail};
use crossterm::event::{KeyCode, KeyEvent, MouseButton, MouseEvent, MouseEventKind};
use ratatui::Frame;
use ratatui::layout::{Constraint, Layout, Margin, Position, Rect};
use ratatui::style::{Modifier, Style};
use ratatui::text::{Line, Span};
use ratatui::widgets::{Block, Paragraph, Wrap};
use std::path::{Path, PathBuf};
use toml::{Table, Value};

type Options = &'static [(&'static str, &'static str)];

#[derive(Clone, Copy, PartialEq)]
enum Kind {
    /// Value and meaning; an empty value switches the setting off.
    Choice(Options),
    Steps(&'static [i64]),
    /// From, to, step, and where it starts when it was not set.
    Slide(f64, f64, f64, f64),
    Switch,
    Model,
    Table,
    Projector,
    Profile,
    /// A list of words or folders.
    Words,
    Program,
    Editor,
    Prompt,
    PromptFile,
}

#[derive(Clone, Copy)]
struct Field {
    section: &'static str,
    label: &'static str,
    key: &'static [&'static str],
    kind: Kind,
    about: &'static str,
}

const fn f(section: &'static str, label: &'static str, key: &'static [&'static str], kind: Kind, about: &'static str) -> Field {
    Field { section, label, key, kind, about }
}

const SHARED: &[Field] = &[
    f("Chats", "Default profile", &["session", "default_profile"], Kind::Profile, "New chats start with this profile."),
    f("Chats", "System prompt", &["session", "system_prompt"], Kind::Prompt, "Every profile without a prompt of its own uses this one. Your RULES.md is added after it."),
    f("Chats", "Prompt file", &["session", "system_prompt_file"], Kind::PromptFile, "A markdown file used instead of the text above. It is read again for every reply, so you can edit it anywhere."),
    f("Chats", "Compact by itself", &["session", "auto_compact"], Kind::Switch, "Shortens old turns for the model when the context fills up. You keep the whole chat."),
    f("Folders", "Model folders", &["models", "dirs"], Kind::Words, "Where model files are looked for, in this order. Separate folders with spaces and put quotes around a name with spaces."),
    f("Folders", "Open folders", &["tools", "roots"], Kind::Words, "Folders every chat may use. The folder you start Lostra in is added by itself, and the model can ask for others."),
    f("Engines", "NInfer", &["engines", "ninfer"], Kind::Program, "Path of the program. Empty: the bundled one, then the one in $PATH."),
    f("Engines", "llama.cpp", &["engines", "llama"], Kind::Program, "Path of llama-server. Empty: the bundled one, then the one in $PATH."),
    f("Engines", "Strata", &["engines", "strata"], Kind::Program, "Path of the program. Empty: the bundled one, then the one in $PATH."),
    f("Engines", "Basalt", &["engines", "basalt"], Kind::Program, "Path of the program. Empty: the one in $PATH."),
    f("This window", "Copy on select", &["ui", "copy_on_select"], Kind::Switch, "Text you select with the mouse goes to the clipboard as soon as you let go."),
    f("This window", "Bell when waiting", &["ui", "bell"], Kind::Switch, "Rings the terminal bell when a reply finishes in another chat or asks for permission."),
    f("This window", "Editor", &["ui", "editor"], Kind::Editor, "Program opened by Ctrl+E and /prompt edit. Empty picks your desktop text editor, or nano in a terminal."),
    f("This window", "Less motion", &["ui", "reduced_motion"], Kind::Switch, "Turns the animations off. Takes effect the next time you start Lostra."),
    f("This window", "Send with", &["ui", "send_key"], Kind::Choice(&[("enter", "Alt+Enter adds a line"), ("alt+enter", "Enter adds a line")]), "The key that sends a message."),
];

const CONTEXTS: &[i64] = &[8192, 16384, 32768, 49152, 65536, 98304, 131072, 196608, 262144];
const ON_OFF: &str = "Lets the model see images, PDF pages and video frames. Needs memory for the vision part.";
const NINFER_KV: Options = &[("", "engine decides"), ("bf16", "16 bits, the largest"), ("int8", "8 bits"), ("fp8", "8 bits"), ("rk8v4", "8-bit keys, 4-bit values"), ("k8v4", "8-bit keys, 4-bit values"), ("nvfp4", "4 bits"), ("rk4v4", "4 bits"), ("rk4v4-e8", "4 bits"), ("rk2v4-e8", "2-bit keys, 4-bit values"), ("sk4v4", "4 bits"), ("sk4v2", "4-bit keys, 2-bit values"), ("sk2v2", "2 bits, the smallest"), ("bf16p", "16 bits")];
const BASALT_KV: Options = &[("", "engine decides"), ("fp16", "16 bits, the largest"), ("int8", "8 bits"), ("fp8", "8 bits"), ("k8v5", "8-bit keys, 5-bit values"), ("k8v4", "8-bit keys, 4-bit values"), ("nvfp4", "4 bits"), ("q4_0", "4 bits")];
const MEMORY: &str = "Context and memory";
const THINKING: &str = "Sampling while thinking is on";
const DIRECT: &str = "Sampling while thinking is off";

fn sampling(section: &'static str, keys: [&'static [&'static str]; 5]) -> [Field; 5] {
    [
        f(section, "Temperature", keys[0], Kind::Slide(0.0, 2.0, 0.05, 1.0), "Lower is steadier, higher is more varied. 0 always takes the likeliest word."),
        f(section, "Top P", keys[1], Kind::Slide(0.0, 1.0, 0.05, 1.0), "Only the likeliest words that together reach this share are considered. 1 considers all."),
        f(section, "Top K", keys[2], Kind::Steps(&[0, 1, 5, 10, 20, 40, 64, 100, 200]), "Only this many of the likeliest words are considered. 0 sets no limit."),
        f(section, "Min P", keys[3], Kind::Slide(0.0, 0.5, 0.01, 0.0), "Drops words that are less likely than this share of the likeliest one. 0 drops none."),
        f(section, "Presence penalty", keys[4], Kind::Slide(-2.0, 2.0, 0.1, 0.0), "Above 0 the model avoids words it has used before, which helps against loops."),
    ]
}

fn fields(engine: EngineKind) -> Vec<Field> {
    use EngineKind::*;
    let mut all = vec![
        f("Model", "Engine", &["engine"], Kind::Choice(&[("ninfer", "runs .ninfer files"), ("llama", "llama.cpp, runs .gguf files"), ("strata", "runs .gguf files"), ("basalt", "runs .basalt packs")]), "The program that runs the model."),
        f("Model", "Model file", &["model"], Kind::Model, "Found in your model folders, or a full path."),
    ];
    if engine == Ninfer {
        all.push(f("Model", "N-gram table", &["ngram_table"], Kind::Table, "The table Qwen4 looks words up in. It has to belong to the model."));
    }
    if matches!(engine, Llama | Strata) {
        all.push(f("Model", "Vision file", &["mmproj"], Kind::Projector, "The mmproj file that goes with the model. Only used while vision is on."));
    }
    all.push(f("Model", "Vision", &["vision"], Kind::Switch, ON_OFF));
    all.push(f(MEMORY, "Context", &["ctx"], Kind::Steps(CONTEXTS), "How many tokens the model can see at once. More context needs more memory. Enter takes an exact number, or 96K."));
    match engine {
        Ninfer => all.push(f(MEMORY, "Context cache", &["kv_dtype"], Kind::Choice(NINFER_KV), "How the context is stored in VRAM. Fewer bits fit more context and cost some precision.")),
        Basalt => all.push(f(MEMORY, "Context cache", &["kv_dtype"], Kind::Choice(BASALT_KV), "How the context is stored in VRAM. Fewer bits fit more context and cost some precision.")),
        _ => {}
    }
    if engine == Ninfer {
        all.push(f(MEMORY, "Experts", &["expert_residency"], Kind::Choice(&[("", "engine decides"), ("device", "in VRAM, fastest"), ("host", "in RAM"), ("disk", "read from disk, slowest")]), "Where the expert layers stay, which are most of the model."));
        all.push(f(MEMORY, "N-gram table", &["ngram_residency"], Kind::Choice(&[("", "engine decides"), ("disk", "read from disk"), ("ram", "all of it in RAM"), ("ram-hot", "the busy part in RAM")]), "Where the n-gram table stays."));
        all.push(f(MEMORY, "Guess ahead", &["spec"], Kind::Choice(&[("", "off"), ("mtp", "with the model's own prediction heads"), ("dmtp", ""), ("dflash", ""), ("dflash2", ""), ("dspark", ""), ("dspine", "")]), "Speculative decoding: writes several tokens per step when the guesses are right. The model file has to support the method."));
        all.push(f(MEMORY, "Tokens guessed", &["draft_tokens"], Kind::Steps(&[1, 2, 3, 4, 5, 6, 7, 8, 10, 12, 15]), "How many tokens are guessed at a time, 1 to 15."));
    }
    if engine == Basalt {
        all.push(f(MEMORY, "Embedding table", &["ngram_residency"], Kind::Choice(&[("", "engine decides"), ("disk", "read from disk"), ("ram", "all of it in RAM")]), "Where the large per-layer table stays."));
    }
    all.push(f(MEMORY, "Image size", &["image_budget_px"], Kind::Steps(&[250_000, 500_000, 1_000_000, 2_000_000, 4_000_000]), "Images are scaled down to this many pixels. More pixels show small text and cost more tokens."));
    all.push(f("Thinking", "Effort", &["reasoning_effort"], Kind::Choice(&[("low", "brief"), ("medium", ""), ("high", "thorough")]), "How long the model thinks while /think is on high."));
    all.extend(sampling(THINKING, [&["sampling", "thinking", "temperature"], &["sampling", "thinking", "top_p"], &["sampling", "thinking", "top_k"], &["sampling", "thinking", "min_p"], &["sampling", "thinking", "presence_penalty"]]));
    all.extend(sampling(DIRECT, [&["sampling", "direct", "temperature"], &["sampling", "direct", "top_p"], &["sampling", "direct", "top_k"], &["sampling", "direct", "min_p"], &["sampling", "direct", "presence_penalty"]]));
    all.push(f("System prompt", "Prompt", &["system_prompt"], Kind::Prompt, "Used instead of the shared prompt while this profile answers. Save an empty text to use the shared one again."));
    all.push(f("System prompt", "Prompt file", &["system_prompt_file"], Kind::PromptFile, "A markdown file used instead of the text above. It is read again for every reply, so you can edit it anywhere."));
    all.push(f("Advanced", "Extra options", &["extra_args"], Kind::Words, "Added to the engine's command line as they are. l shows the whole command."));
    all
}

/// What the open question is about.
#[derive(Clone, Default, PartialEq)]
enum Ask {
    #[default]
    Nothing,
    Field,
    /// A path typed by hand instead of picked.
    Typed,
    New,
    /// Picking a model file to start a new profile from.
    NewFile,
    /// Copy this profile, or start from this engine's template.
    Name(String),
    /// Name a new profile created from a chosen model file.
    NameFile(PathBuf, ModelInfo),
    Delete,
}

#[derive(Default)]
pub struct State {
    /// 0 is the shared settings.
    index: usize,
    field: usize,
    form: bool,
    names: Vec<(String, Result<(), String>)>,
    fields: Vec<Field>,
    values: Table,
    base: Table,
    ask: Ask,
    list_area: Rect,
    form_area: Rect,
    form_rows: Vec<Option<usize>>,
    scroll: usize,
}

const TYPE_A_PATH: &str = "\u{0}type";
const OPEN_DIALOG: &str = "\u{0}dialog";
const BROWSE_FOLDERS: &str = "\u{0}browse";
const CLEAR_FIELD: &str = "\u{0}clear";
const NEW_FROM_FILE: &str = "\u{0}new_file";
const BROWSE_DIR_PREFIX: &str = "\u{0}dir:";

fn clear_key(built_in: bool, base: &Table, key: &[&str]) -> Option<Value> {
    (built_in && get(base, key).is_some()).then(|| Value::String(String::new()))
}

fn is_required_key(key: &[&str]) -> bool {
    matches!(key, ["engine"] | ["model"] | ["ctx"]) || key.first() == Some(&"sampling")
}

fn file_dialog_bin() -> Option<&'static str> {
    if std::env::var_os("SSH_CONNECTION").is_some()
        || (std::env::var_os("WAYLAND_DISPLAY").is_none() && std::env::var_os("DISPLAY").is_none())
    {
        return None;
    }
    ["kdialog", "zenity"].into_iter().find(|p| {
        std::env::split_paths(&std::env::var_os("PATH").unwrap_or_default()).any(|d| d.join(p).is_file())
    })
}

fn start_browse_dir(app: &App, current: Option<&str>) -> PathBuf {
    if let Some(cur) = current.filter(|c| !c.is_empty()) {
        let p = app.cfg.find_model(cur).unwrap_or_else(|_| expand(&model::clean_path(cur)));
        if let Some(parent) = p.parent().filter(|d| d.is_dir()) {
            return parent.to_path_buf();
        }
    }
    for dir in &app.cfg.models.dirs {
        let p = expand(dir);
        if p.is_dir() {
            return p;
        }
    }
    let mnt = Path::new("/mnt");
    if mnt.is_dir() { mnt.to_path_buf() } else { expand("~") }
}

fn filter_exts(engine: Option<EngineKind>) -> &'static [&'static str] {
    match engine {
        None => &["ninfer", "gguf", "basalt"],
        Some(EngineKind::Ninfer) => &["ninfer"],
        Some(EngineKind::Basalt) => &["basalt"],
        Some(EngineKind::Llama | EngineKind::Strata) => &["gguf"],
    }
}

fn open_browser(app: &mut App, dir: &Path, exts: &[&str], kind: Option<Kind>) {
    let mut items = Vec::new();
    if let Some(parent) = dir.parent() {
        items.push(Item {
            label: "../".into(),
            detail: "parent folder".into(),
            value: format!("{BROWSE_DIR_PREFIX}{}", parent.display()),
        });
    }
    let mut dirs = Vec::new();
    let mut files = Vec::new();
    for e in std::fs::read_dir(dir).into_iter().flatten().flatten() {
        let path = e.path();
        let name = e.file_name().to_string_lossy().into_owned();
        if name.starts_with('.') {
            continue;
        }
        let Ok(meta) = std::fs::metadata(&path) else { continue };
        if meta.is_dir() {
            dirs.push((name, path));
        } else {
            let lower = name.to_lowercase();
            let ext_ok = exts.is_empty() || path.extension().is_some_and(|x| exts.contains(&x.to_string_lossy().to_lowercase().as_str()));
            let role_ok = match kind {
                Some(Kind::Table) => lower.contains("ngram"),
                Some(Kind::Projector) => lower.contains("mmproj"),
                _ => true,
            };
            if ext_ok && role_ok {
                files.push((name, path, meta.len()));
            }
        }
    }
    dirs.sort_by_key(|a| a.0.to_lowercase());
    files.sort_by_key(|a| a.0.to_lowercase());
    for (name, path) in dirs {
        items.push(Item { label: format!("{name}/"), detail: "folder".into(), value: format!("{BROWSE_DIR_PREFIX}{}", path.display()) });
    }
    for (name, path, size) in files {
        items.push(Item { label: name, detail: format!("{:.1} GiB", size as f64 / (1u64 << 30) as f64), value: path.display().to_string() });
    }
    app.pick(&format!("Browse {}", view::tilde(&dir.display().to_string())), "profile", items);
}

fn spawn_file_dialog(app: &App, title: &str, start_dir: PathBuf, exts: &[&str]) {
    let Some(bin) = file_dialog_bin() else { return };
    let done = app.done.clone();
    let title = title.to_string();
    let patterns: Vec<String> = exts.iter().map(|e| format!("*.{e}")).collect();
    let joined = patterns.join(" ");
    tokio::task::spawn_blocking(move || {
        let mut cmd = std::process::Command::new(bin);
        if bin == "kdialog" {
            cmd.args(["--title", &title, "--getopenfilename"])
                .arg(&start_dir)
                .arg(format!("{joined}|Model files"));
        } else {
            cmd.args(["--file-selection", &format!("--title={title}")])
                .arg(format!("--filename={}/", start_dir.display()))
                .arg(format!("--file-filter=Model files | {joined}"));
        }
        let picked = cmd
            .stdin(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .output()
            .ok()
            .filter(|o| o.status.success())
            .and_then(|o| String::from_utf8(o.stdout).ok())
            .map(|s| s.trim().to_string())
            .filter(|s| !s.is_empty())
            .map(PathBuf::from);
        let _ = done.send(super::Done::PickedFile(picked));
    });
}

fn get<'a>(table: &'a Table, key: &[&str]) -> Option<&'a Value> {
    let (first, rest) = key.split_first()?;
    let value = table.get(*first)?;
    if rest.is_empty() { Some(value) } else { get(value.as_table()?, rest) }
}

fn show(value: &Value) -> String {
    match value {
        Value::String(s) => view::tilde(s),
        Value::Boolean(b) => if *b { "on" } else { "off" }.into(),
        Value::Integer(n) if *n >= 1024 && n % 1024 == 0 => format!("{n}  ({}K)", n / 1024),
        Value::Float(x) => format!("{x}"),
        Value::Array(a) => a.iter().map(|v| quote(v.as_str().unwrap_or(""))).collect::<Vec<_>>().join(" "),
        other => other.to_string(),
    }
}

fn quote(word: &str) -> String {
    if word.is_empty() || word.contains([' ', '\'', '"', '\\']) { format!("'{}'", word.replace('\'', "'\\''")) } else { word.into() }
}

/// Split like a shell does, so options and folders can hold spaces.
fn words(text: &str) -> Result<Vec<String>> {
    let (mut out, mut word, mut inside, mut open) = (Vec::new(), String::new(), false, None);
    let mut chars = text.chars();
    while let Some(c) = chars.next() {
        match (c, open) {
            (c, Some(q)) if c == q => open = None,
            (c, Some(_)) => word.push(c),
            ('\'' | '"', None) => (open, inside) = (Some(c), true),
            ('\\', None) => (inside, word) = (true, word + &chars.next().map(String::from).unwrap_or_default()),
            (c, None) if c.is_whitespace() => {
                if std::mem::take(&mut inside) {
                    out.push(std::mem::take(&mut word));
                }
            }
            (c, None) => (inside, word) = (true, word + c.encode_utf8(&mut [0; 4])),
        }
    }
    if open.is_some() {
        bail!("a quote is not closed");
    }
    if inside {
        out.push(word);
    }
    Ok(out)
}

/// Whether a profile could start now, and if not, why in a few words.
fn ready(paths: &Paths, cfg: &Config, name: &str) -> Result<(), String> {
    let p = Config::profile(paths, name).map_err(|_| "has a mistake".to_string())?;
    if p.model.is_empty() {
        return Err("no model yet".into());
    }
    if crate::setup::needed(&p).into_iter().any(|f| cfg.find_model(f).is_err()) {
        return Err("file missing".into());
    }
    engine::engine_binary(cfg, p.engine).map(drop).map_err(|_| format!("no {}", p.engine.name()))
}

/// Model files in the folders where they are looked for, as (what to store, size).
fn model_files(cfg: &Config, engine: EngineKind, kind: Kind) -> Vec<(String, u64)> {
    let mut dirs: Vec<(String, bool)> = cfg.models.dirs.iter().map(|d| (d.clone(), true)).collect();
    if engine == EngineKind::Basalt {
        dirs.push(("/opt/basalt/models".into(), false));
    }
    let wanted = |name: &str| {
        let name = name.to_lowercase();
        let extension = match engine {
            EngineKind::Ninfer => ".ninfer",
            EngineKind::Basalt => ".basalt",
            _ => ".gguf",
        };
        let special = if kind == Kind::Projector { "mmproj" } else { "ngram" };
        name.ends_with(extension) && match kind {
            Kind::Model => !name.contains("ngram-table") && !name.contains("mmproj"),
            _ => name.contains(special),
        }
    };
    let mut out: Vec<(String, u64)> = Vec::new();
    for (dir, named) in dirs {
        let root = expand(&dir);
        let mut queue = vec![(root.clone(), 0)];
        while let Some((at, depth)) = queue.pop() {
            for e in std::fs::read_dir(&at).into_iter().flatten().flatten() {
                let path = e.path();
                // Follows links: a pack is often one.
                let Ok(meta) = std::fs::metadata(&path) else { continue };
                if meta.is_dir() {
                    if depth < 2 {
                        queue.push((path, depth + 1));
                    }
                } else if wanted(&e.file_name().to_string_lossy()) {
                    let short = path.strip_prefix(&root).ok().filter(|_| named).unwrap_or(&path).display().to_string();
                    if !out.iter().any(|o| o.0 == short) {
                        out.push((short, meta.len()));
                    }
                }
            }
        }
    }
    out.sort();
    out
}

/// Open the editor, at the prompt of a profile if one is given.
pub fn open(app: &mut App, prompt_of: Option<&str>) {
    let name = prompt_of.map_or_else(|| app.profile_name(), str::to_string);
    app.profiles = Some(State::default());
    load(app);
    let Some(s) = &mut app.profiles else { return };
    s.index = s.names.iter().position(|n| n.0 == name).map_or(0, |i| i + 1);
    load(app);
    if prompt_of.is_some()
        && let Some(s) = &mut app.profiles
    {
        s.form = true;
        s.field = s.fields.iter().position(|f| f.kind == Kind::Prompt).unwrap_or(0);
    }
}

/// Read everything again from the settings files.
pub fn reload(app: &mut App) {
    load(app);
}

fn load(app: &mut App) {
    let Some(s) = &mut app.profiles else { return };
    s.names = Config::profile_names(&app.paths).into_iter().map(|n| (n.clone(), ready(&app.paths, &app.cfg, &n))).collect();
    s.index = s.index.min(s.names.len());
    match s.index.checked_sub(1).map(|i| s.names[i].0.clone()) {
        None => {
            s.values = Table::try_from(&app.cfg).unwrap_or_default();
            s.base = DEFAULT_CONFIG.parse().unwrap_or_default();
            s.fields = SHARED.to_vec();
        }
        Some(name) => {
            s.values = Config::profile_table(&app.paths, &name).unwrap_or_default();
            let engine = engine_of(&s.values);
            s.base = Config::built_in(&name).unwrap_or_else(|| Config::template(engine));
            // What Lostra uses when a profile leaves these out.
            for table in [&mut s.values, &mut s.base] {
                table.entry("reasoning_effort").or_insert_with(|| "high".into());
                table.entry("image_budget_px").or_insert(Value::Integer(1_000_000));
            }
            s.fields = fields(engine);
        }
    }
    s.field = s.field.min(s.fields.len().saturating_sub(1));
}

fn engine_of(values: &Table) -> EngineKind {
    let name = values.get("engine").and_then(Value::as_str).unwrap_or("");
    EngineKind::ALL.into_iter().find(|k| k.name() == name).unwrap_or(EngineKind::Ninfer)
}

impl State {
    fn name(&self) -> Option<&str> {
        self.index.checked_sub(1).and_then(|i| self.names.get(i)).map(|n| n.0.as_str())
    }
    fn file(&self) -> String {
        self.name().map_or("config.toml".into(), |n| format!("profiles/{n}.toml"))
    }
    fn built_in(&self) -> bool {
        self.name().is_none_or(|n| Config::built_in(n).is_some())
    }
    fn current(&self) -> Option<Field> {
        self.fields.get(self.field).copied()
    }
    fn value(&self, f: &Field) -> Option<&Value> {
        // An empty text switches off what the built-in profile sets.
        get(&self.values, f.key).filter(|v| v.as_str() != Some("") || matches!(f.kind, Kind::Choice(_)))
    }
    fn changed(&self, f: &Field) -> bool {
        self.value(f) != get(&self.base, f.key).filter(|v| v.as_str() != Some(""))
    }
}

/// Write settings. If the result cannot be read back, the file is put back as it was.
fn save(app: &mut App, changes: &[(&[&str], Option<Value>)]) -> Result<()> {
    let Some(s) = &app.profiles else { return Ok(()) };
    let (file, name) = (s.file(), s.name().map(str::to_string));
    let path = app.paths.config.join(&file);
    let before = std::fs::read(&path).ok();
    let after = Config::edit(&app.paths, &file, changes).and_then(|()| Config::load(&app.paths)).and_then(|_| match &name {
        Some(n) => Config::profile(&app.paths, n).map(drop),
        None => Ok(()),
    });
    if let Err(e) = after {
        match before {
            Some(text) => write_private(&path, &text)?,
            None => drop(std::fs::remove_file(&path)),
        }
        return Err(e.context("not saved"));
    }
    app.reload_config()?;
    load(app);
    Ok(())
}

/// Store a value, or go back to the default with None.
fn set(app: &mut App, f: &Field, value: Option<Value>) -> Result<()> {
    let Some(s) = &app.profiles else { return Ok(()) };
    let base = get(&s.base, f.key).cloned();
    let value = match value {
        Some(v) if v.as_str() == Some("") && base.is_none() => None,
        Some(v) => Some(v),
        None if s.built_in() => None,
        None if is_required_key(f.key) => base,
        None => None,
    };
    if f.key == ["engine"] {
        let Some(kind) = value.as_ref().and_then(Value::as_str).and_then(|n| EngineKind::ALL.into_iter().find(|k| k.name() == n)) else { return Ok(()) };
        // Another engine reads other files and knows other formats, so those settings start over.
        let template = Config::template(kind);
        let keys = ["model", "ngram_table", "ngram_residency", "expert_residency", "mmproj", "spec", "draft_tokens", "kv_dtype", "extra_args"];
        let keys: Vec<[&str; 1]> = keys.iter().map(|k| [*k]).collect();
        let mut changes: Vec<(&[&str], Option<Value>)> = keys.iter().map(|k| (&k[..], template.get(k[0]).cloned())).collect();
        changes.push((f.key, value));
        return save(app, &changes);
    }
    save(app, &[(f.key, value)])
}

/// Left and right: the next value of a setting.
fn step(app: &mut App, up: bool) -> Result<()> {
    let Some((f, now)) = app.profiles.as_ref().and_then(|s| s.current().map(|f| (f, s.value(&f).cloned()))) else { return Ok(()) };
    let next = match f.kind {
        Kind::Switch => Value::Boolean(!now.and_then(|v| v.as_bool()).unwrap_or(false)),
        Kind::Choice(options) => {
            if f.key == ["engine"] && app.profiles.as_ref().is_some_and(State::built_in) {
                bail!("a built-in profile keeps its engine; press n to make a new one");
            }
            let now = now.as_ref().and_then(Value::as_str).unwrap_or("");
            let at = options.iter().position(|o| o.0 == now);
            let to = match (at, up) {
                (None, _) => 0,
                (Some(i), true) => (i + 1) % options.len(),
                (Some(i), false) => (i + options.len() - 1) % options.len(),
            };
            options[to].0.into()
        }
        Kind::Steps(list) => {
            let to = match now.and_then(|v| v.as_integer()) {
                None => list.first(),
                Some(n) if up => list.iter().find(|x| **x > n),
                Some(n) => list.iter().rev().find(|x| **x < n),
            };
            let Some(to) = to else { return Ok(()) };
            Value::Integer(*to)
        }
        Kind::Slide(min, max, by, start) => {
            let now = now.and_then(|v| v.as_float().or(v.as_integer().map(|n| n as f64)));
            let to = now.map_or(start, |n| if up { n + by } else { n - by }).clamp(min, max);
            Value::Float((to * 1000.0).round() / 1000.0)
        }
        Kind::Profile => {
            let names = Config::profile_names(&app.paths);
            let at = names.iter().position(|n| Some(n.as_str()) == now.as_ref().and_then(Value::as_str)).unwrap_or(0);
            let to = if up { at + 1 } else { at + names.len() - 1 } % names.len();
            names[to].clone().into()
        }
        _ => return enter(app),
    };
    set(app, &f, Some(next))
}

fn ask(app: &mut App, title: &str, hint: &str, value: String, about: Ask) {
    if let Some(s) = &mut app.profiles {
        s.ask = about;
    }
    let mut input = Editor::default();
    input.set(value);
    app.overlay = Overlay::Prompt(Prompt { title: title.into(), hint: hint.into(), kind: "profile", about: String::new(), secret: false, input });
}

/// Enter: change the value in the way that suits it.
fn enter(app: &mut App) -> Result<()> {
    let Some((f, now, engine)) = app.profiles.as_ref().and_then(|s| s.current().map(|f| (f, s.value(&f).map(show), engine_of(&s.values)))) else { return Ok(()) };
    let raw = app.profiles.as_ref().and_then(|s| s.value(&f)).and_then(Value::as_str).unwrap_or("").to_string();
    match f.kind {
        Kind::Switch => return step(app, true),
        Kind::Choice(options) => {
            if f.key == ["engine"] && app.profiles.as_ref().is_some_and(State::built_in) {
                return step(app, true);
            }
            let items = options.iter().map(|(v, about)| Item { label: if v.is_empty() { "off" } else { v }.into(), detail: if v.is_empty() { "" } else { about }.to_string(), value: v.to_string() });
            app.pick(f.label, "profile", items.collect());
        }
        Kind::Profile => {
            let items = Config::profile_names(&app.paths).into_iter().map(|n| Item { label: n.clone(), detail: String::new(), value: n });
            app.pick(f.label, "profile", items.collect());
        }
        Kind::Model | Kind::Table | Kind::Projector => {
            let mut items: Vec<Item> = model_files(&app.cfg, engine, f.kind)
                .into_iter()
                .map(|(v, size)| Item { label: v.clone(), detail: format!("{:.1} GiB", size as f64 / (1u64 << 30) as f64), value: v })
                .collect();
            if file_dialog_bin().is_some() {
                items.push(Item { label: "Open file picker…".into(), detail: "desktop dialog".into(), value: OPEN_DIALOG.into() });
            }
            items.push(Item { label: "Browse folders…".into(), detail: "in terminal".into(), value: BROWSE_FOLDERS.into() });
            items.push(Item { label: "Type or paste a path".into(), detail: "file:// URLs work too".into(), value: TYPE_A_PATH.into() });
            if matches!(f.kind, Kind::Table | Kind::Projector) && !raw.is_empty() {
                items.push(Item { label: "None (clear)".into(), detail: "remove this file".into(), value: CLEAR_FIELD.into() });
            }
            app.pick(&format!("{} for {}", f.label, engine.name()), "profile", items);
        }
        Kind::PromptFile => {
            let mut items = Vec::new();
            for dir in [app.paths.config.clone(), app.paths.config.join("prompts")] {
                for e in std::fs::read_dir(&dir).into_iter().flatten().flatten() {
                    let p = e.path();
                    if p.is_file() && p.extension().and_then(|x| x.to_str()).is_some_and(|x| matches!(x, "md" | "txt")) {
                        let shown = view::tilde(&p.display().to_string());
                        items.push(Item { label: shown, detail: "markdown".into(), value: p.display().to_string() });
                    }
                }
            }
            items.sort_by(|a, b| a.label.cmp(&b.label));
            if file_dialog_bin().is_some() {
                items.push(Item { label: "Open file picker…".into(), detail: "desktop dialog".into(), value: OPEN_DIALOG.into() });
            }
            items.push(Item { label: "Browse folders…".into(), detail: "in terminal".into(), value: BROWSE_FOLDERS.into() });
            items.push(Item { label: "Type or paste a path".into(), detail: "file:// URLs work too".into(), value: TYPE_A_PATH.into() });
            if !raw.is_empty() {
                items.push(Item { label: "None (clear)".into(), detail: "remove prompt file".into(), value: CLEAR_FIELD.into() });
            }
            app.pick("Prompt file", "profile", items);
        }
        Kind::Editor => {
            let mut items = vec![Item { label: "Automatic".into(), detail: "desktop editor, or nano in terminal".into(), value: CLEAR_FIELD.into() }];
            for (cmd, about) in [
                ("kate -b", "KDE Kate (wait for tab close)"),
                ("kate --startanon", "KDE Kate (standalone window)"),
                ("kwrite", "KDE KWrite"),
                ("gnome-text-editor --standalone", "GNOME Text Editor"),
                ("gedit --standalone", "gedit"),
                ("code --wait", "VS Code"),
                ("zed --wait", "Zed"),
                ("nano", "nano in terminal"),
                ("micro", "micro in terminal"),
            ] {
                let bin = cmd.split_whitespace().next().unwrap_or(cmd);
                if super::has_bin(bin) {
                    items.push(Item { label: cmd.into(), detail: about.into(), value: cmd.into() });
                }
            }
            items.push(Item { label: "Type a command…".into(), detail: "custom editor command".into(), value: TYPE_A_PATH.into() });
            app.pick("External editor", "profile", items);
        }
        Kind::Prompt => {
            let target = match app.profiles.as_ref().and_then(State::name) {
                Some(name) => super::WriteTarget::ProfileNamed(name.to_string()),
                None => super::WriteTarget::Prompt(super::PromptScope::Shared),
            };
            return app.open_write(target);
        }
        _ => {
            let hint = match f.kind {
                Kind::Steps(_) => "A whole number, or one with K. Empty goes back to the default.",
                Kind::Slide(min, max, ..) => &format!("{min} to {max}. Empty goes back to the default."),
                Kind::PromptFile => "Path of a markdown file. Empty uses no file.",
                Kind::Program => "Path of the program. Empty finds it by itself.",
                _ => "Separate with spaces; quote what contains spaces. Empty goes back to the default.",
            };
            let text = match f.kind {
                Kind::Steps(_) => now.map_or(String::new(), |n| n.split(' ').next().unwrap_or("").into()),
                Kind::Words | Kind::Slide(..) => now.unwrap_or_default(),
                _ => raw,
            };
            ask(app, f.label, hint, text, Ask::Field);
            return Ok(());
        }
    }
    if let Some(s) = &mut app.profiles {
        s.ask = Ask::Field;
    }
    Ok(())
}

/// What the user typed for a field, checked.
fn parse(f: &Field, text: &str) -> Result<Option<Value>> {
    let t = text.trim();
    if t.is_empty() && !matches!(f.kind, Kind::Choice(_)) {
        return Ok(None);
    }
    Ok(Some(match f.kind {
        Kind::Steps(_) => {
            let (number, unit) = t.strip_suffix(['k', 'K']).map_or((t, 1), |n| (n, 1024));
            let n = number.trim().parse::<i64>().ok().and_then(|n| n.checked_mul(unit)).context("that is not a whole number")?;
            let range = match f.key {
                ["ctx"] => 1024..=1_048_576,
                ["draft_tokens"] => 1..=15,
                ["image_budget_px"] => 50_000..=20_000_000,
                _ => 0..=1000,
            };
            if !range.contains(&n) {
                bail!("{} goes from {} to {}", f.label, range.start(), range.end());
            }
            Value::Integer(n)
        }
        Kind::Slide(min, max, ..) => {
            let x: f64 = t.replace(',', ".").parse().ok().context("that is not a number")?;
            if !(min..=max).contains(&x) {
                bail!("{} goes from {min} to {max}", f.label);
            }
            Value::Float(x)
        }
        Kind::Words => {
            let clean = matches!(f.key, ["models", "dirs"] | ["tools", "roots"]);
            let list = words(t)?.into_iter().map(|w| Value::String(if clean { model::clean_path(&w) } else { w })).collect();
            Value::Array(list)
        }
        Kind::PromptFile => {
            let t = model::clean_path(t);
            std::fs::read_to_string(expand(&t)).with_context(|| format!("cannot use {t}"))?;
            full_path(&t)?
        }
        Kind::Program | Kind::Model | Kind::Table | Kind::Projector => {
            let t = model::clean_path(t);
            if t.contains('/') {
                let path = expand(&t);
                if path.is_absolute() && !path.is_file() {
                    bail!("there is no file {t}");
                }
            }
            t.into()
        }
        _ => t.into(),
    }))
}

/// Settings are read by lostrad, which runs in another folder, so a relative path would not survive.
fn full_path(text: &str) -> Result<Value> {
    Ok(if text.starts_with('~') { text.into() } else { std::path::absolute(text)?.display().to_string().into() })
}

fn stored_model_path(cfg: &Config, real: &Path) -> String {
    for dir in &cfg.models.dirs {
        let root = expand(dir).canonicalize().unwrap_or_else(|_| expand(dir));
        if let Ok(rel) = real.strip_prefix(&root) {
            return rel.display().to_string();
        }
    }
    real.display().to_string()
}

/// Attach a model file, inspect its header, and auto-fill compatible dense/MoE settings for its engine.
fn attach_model(app: &mut App, raw_path: &str) -> Result<()> {
    let cleaned = model::clean_path(raw_path);
    if cleaned.is_empty() {
        bail!("no model file given");
    }
    let real = app.cfg.find_model(&cleaned).ok().or_else(|| {
        let p = expand(&cleaned);
        p.exists().then_some(p)
    });
    if real.is_none() && (cleaned.contains('/') || expand(&cleaned).is_absolute()) {
        bail!("there is no file {cleaned}");
    }
    let stored = real.as_ref().map_or_else(|| cleaned.clone(), |p| stored_model_path(&app.cfg, p));
    let info = real.as_ref().map(|p| model::inspect(p)).unwrap_or_default();
    let (cur_engine, built_in, base) = {
        let s = app.profiles.as_ref().context("no profile is open")?;
        (engine_of(&s.values), s.built_in(), s.base.clone())
    };
    let engine = match (built_in, info.engine) {
        (false, Some(det)) if det != cur_engine && !(cur_engine == EngineKind::Strata && det == EngineKind::Llama) => det,
        _ => cur_engine,
    };
    let mut notes: Vec<String> = Vec::new();
    let model_val = Some(Value::String(stored));
    let engine_val = (engine != cur_engine).then(|| Value::String(engine.name().into()));
    let mut changes: Vec<(&[&str], Option<Value>)> = vec![(&["model"], model_val)];
    if engine_val.is_some() {
        changes.push((&["engine"], engine_val));
    }
    let big_moe = info.is_moe == Some(true) && info.file_bytes > 18 * (1 << 30);
    if let Some(moe) = info.is_moe {
        notes.push(if moe { "MoE".into() } else { "Dense".into() });
    }
    notes.push(engine.name().into());
    let (vision_val, expert_val, ngram_table_val, ngram_res_val, spec_val, draft_val, kv_val, mmproj_val, ctx_val, extra_val);
    match engine {
        EngineKind::Ninfer => {
            let vision = info.vision.unwrap_or(false);
            vision_val = Some(Value::Boolean(vision));
            if vision {
                notes.push("vision".into());
            }
            expert_val = if big_moe {
                notes.push("experts in RAM".into());
                Some(Value::String("host".into()))
            } else {
                clear_key(built_in, &base, &["expert_residency"])
            };
            let aux = real.as_ref().filter(|_| info.needs_ngram).and_then(|p| model::sibling_aux(p, "ngram", "ninfer"));
            ngram_table_val = match aux {
                Some(p) => {
                    notes.push("n-gram table found".into());
                    Some(Value::String(stored_model_path(&app.cfg, &p)))
                }
                None => {
                    if info.needs_ngram {
                        notes.push("pick n-gram table".into());
                    }
                    clear_key(built_in, &base, &["ngram_table"])
                }
            };
            ngram_res_val = if info.needs_ngram {
                get(&base, &["ngram_residency"]).cloned()
            } else {
                clear_key(built_in, &base, &["ngram_residency"])
            };
            spec_val = match &info.spec {
                Some(s) => {
                    notes.push(s.clone());
                    Some(Value::String(s.clone()))
                }
                None => clear_key(built_in, &base, &["spec"]),
            };
            draft_val = clear_key(built_in, &base, &["draft_tokens"]);
            kv_val = clear_key(built_in, &base, &["kv_dtype"]);
            let ctx = info.max_ctx.map_or(65_536, |m| m.clamp(4096, 65_536)) as i64;
            notes.push(format!("{}K ctx", ctx / 1024));
            ctx_val = Some(Value::Integer(ctx));
            changes.extend([
                (&["vision"][..], vision_val),
                (&["expert_residency"], expert_val),
                (&["ngram_table"], ngram_table_val),
                (&["ngram_residency"], ngram_res_val),
                (&["spec"], spec_val),
                (&["draft_tokens"], draft_val),
                (&["kv_dtype"], kv_val),
                (&["ctx"], ctx_val),
            ]);
        }
        EngineKind::Llama => {
            let mm = real.as_ref().and_then(|p| model::sibling_aux(p, "mmproj", "gguf"));
            let has_mm = mm.is_some();
            mmproj_val = match mm {
                Some(p) => {
                    notes.push("vision".into());
                    Some(Value::String(stored_model_path(&app.cfg, &p)))
                }
                None => clear_key(built_in, &base, &["mmproj"]),
            };
            vision_val = Some(Value::Boolean(has_mm));
            let args: Vec<&str> = if big_moe {
                notes.push("cpu-moe".into());
                vec!["--load-mode", "mmap", "--lazy-mode", "on", "--cpu-moe"]
            } else {
                vec!["--load-mode", "mmap"]
            };
            extra_val = Some(Value::Array(args.into_iter().map(|s| Value::String(s.into())).collect()));
            let ctx = info.max_ctx.map_or(32_768, |m| m.clamp(4096, 65_536)) as i64;
            notes.push(format!("{}K ctx", ctx / 1024));
            ctx_val = Some(Value::Integer(ctx));
            changes.extend([
                (&["vision"][..], vision_val),
                (&["mmproj"], mmproj_val),
                (&["extra_args"], extra_val),
                (&["ctx"], ctx_val),
            ]);
        }
        EngineKind::Strata => {
            let mm = real.as_ref().and_then(|p| model::sibling_aux(p, "mmproj", "gguf"));
            let has_mm = mm.is_some();
            mmproj_val = match mm {
                Some(p) => {
                    notes.push("vision".into());
                    Some(Value::String(stored_model_path(&app.cfg, &p)))
                }
                None => clear_key(built_in, &base, &["mmproj"]),
            };
            vision_val = Some(Value::Boolean(has_mm));
            let ctx = info.max_ctx.map_or(32_768, |m| m.clamp(4096, 32_768)) as i64;
            notes.push(format!("{}K ctx", ctx / 1024));
            ctx_val = Some(Value::Integer(ctx));
            changes.extend([
                (&["vision"][..], vision_val),
                (&["mmproj"], mmproj_val),
                (&["ctx"], ctx_val),
            ]);
        }
        EngineKind::Basalt => {
            let vision = info.vision.unwrap_or(false);
            vision_val = Some(Value::Boolean(vision));
            if vision {
                notes.push("vision".into());
            }
            ngram_res_val = if info.needs_ngram {
                notes.push("PLE on disk".into());
                Some(Value::String("disk".into()))
            } else {
                clear_key(built_in, &base, &["ngram_residency"])
            };
            ctx_val = Some(Value::Integer(65_536));
            notes.push("64K ctx".into());
            changes.extend([
                (&["vision"][..], vision_val),
                (&["ngram_residency"], ngram_res_val),
                (&["ctx"], ctx_val),
            ]);
        }
    }
    save(app, &changes)?;
    app.say(format!("{} model — settings filled", notes.join(", ")));
    Ok(())
}

/// Handle a file selected by an external desktop dialog (`kdialog`/`zenity`).
pub fn picked_file(app: &mut App, path: Option<PathBuf>) -> Result<()> {
    match path {
        Some(p) => answered(app, p.display().to_string()),
        None => {
            if let Some(s) = &mut app.profiles {
                s.ask = Ask::Nothing;
            }
            app.say("No file selected");
            Ok(())
        }
    }
}

/// Handle a model file path pasted or dragged directly onto the profile editor.
pub fn drop_file(app: &mut App, path: PathBuf) -> Result<()> {
    let Some(index) = app.profiles.as_ref().map(|s| s.index) else { return Ok(()) };
    if index == 0 {
        let info = model::inspect(&path);
        let suggested = model::suggested_name(&path, &info);
        ask(app, "Name of the new profile", "Letters, digits, dots and dashes.", suggested, Ask::NameFile(path, info));
        Ok(())
    } else {
        attach_model(app, &path.display().to_string())
    }
}

/// The answer to the question that was open: typed, picked, or a saved prompt.
pub fn answered(app: &mut App, text: String) -> Result<()> {
    let Some(s) = &mut app.profiles else { return Ok(()) };
    let about = std::mem::take(&mut s.ask);
    let current = s.current();
    let (engine, raw, built_in, base) = (engine_of(&s.values), current.as_ref().and_then(|f| s.value(f)).and_then(Value::as_str).unwrap_or("").to_string(), s.built_in(), s.base.clone());
    let title = current.as_ref().map_or("Choose a model file", |f| f.label);
    match about {
        Ask::Nothing => Ok(()),
        Ask::Field | Ask::NewFile if text == OPEN_DIALOG => {
            let for_new = about == Ask::NewFile;
            let is_prompt_file = !for_new && current.is_some_and(|f| f.kind == Kind::PromptFile);
            let exts = if is_prompt_file { &["md", "txt"][..] } else { filter_exts((!for_new).then_some(engine)) };
            let dir = if is_prompt_file {
                let p = expand(&model::clean_path(&raw));
                p.parent().filter(|d| !raw.is_empty() && d.is_dir()).map_or_else(|| app.paths.config.clone(), Path::to_path_buf)
            } else {
                start_browse_dir(app, (!for_new).then_some(raw.as_str()))
            };
            if let Some(s) = &mut app.profiles {
                s.ask = about;
            }
            spawn_file_dialog(app, title, dir, exts);
            app.say("Choose a file in the dialog…");
            Ok(())
        }
        Ask::Field | Ask::NewFile if text == BROWSE_FOLDERS => {
            let for_new = about == Ask::NewFile;
            let is_prompt_file = !for_new && current.is_some_and(|f| f.kind == Kind::PromptFile);
            let exts = if is_prompt_file { &["md", "txt"][..] } else { filter_exts((!for_new).then_some(engine)) };
            let dir = if is_prompt_file {
                let p = expand(&model::clean_path(&raw));
                p.parent().filter(|d| !raw.is_empty() && d.is_dir()).map_or_else(|| app.paths.config.clone(), Path::to_path_buf)
            } else {
                start_browse_dir(app, (!for_new).then_some(raw.as_str()))
            };
            let kind = (!for_new && !is_prompt_file).then(|| current.map(|f| f.kind)).flatten();
            if let Some(s) = &mut app.profiles {
                s.ask = about;
            }
            open_browser(app, &dir, exts, kind);
            Ok(())
        }
        Ask::Field | Ask::NewFile if text.starts_with(BROWSE_DIR_PREFIX) => {
            let dir = PathBuf::from(&text[BROWSE_DIR_PREFIX.len()..]);
            let for_new = about == Ask::NewFile;
            let is_prompt_file = !for_new && current.is_some_and(|f| f.kind == Kind::PromptFile);
            let exts = if is_prompt_file { &["md", "txt"][..] } else { filter_exts((!for_new).then_some(engine)) };
            let kind = (!for_new && !is_prompt_file).then(|| current.map(|f| f.kind)).flatten();
            if let Some(s) = &mut app.profiles {
                s.ask = about;
            }
            open_browser(app, &dir, exts, kind);
            Ok(())
        }
        Ask::NewFile => {
            let cleaned = model::clean_path(&text);
            let path = expand(&cleaned);
            if !path.is_file() {
                bail!("there is no file {cleaned}");
            }
            let info = model::inspect(&path);
            let suggested = model::suggested_name(&path, &info);
            ask(app, "Name of the new profile", "Letters, digits, dots and dashes.", suggested, Ask::NameFile(path, info));
            Ok(())
        }
        Ask::Field if text == CLEAR_FIELD => {
            let f = current.context("no field selected")?;
            set(app, &f, clear_key(built_in, &base, f.key))
        }
        Ask::Field if text == TYPE_A_PATH => {
            let f = current.context("no field selected")?;
            ask(app, f.label, "A full path, file:// URL, or a name in one of your model folders.", raw, Ask::Typed);
            Ok(())
        }
        Ask::Field | Ask::Typed if current.is_some_and(|f| f.kind == Kind::Model) => attach_model(app, &text),
        Ask::Field | Ask::Typed => {
            let f = current.context("no field selected")?;
            let value = parse(&f, &text)?;
            set(app, &f, value)
        }
        Ask::New if text == NEW_FROM_FILE => {
            if let Some(s) = &mut app.profiles {
                s.ask = Ask::NewFile;
            }
            let dir = start_browse_dir(app, None);
            if file_dialog_bin().is_some() {
                spawn_file_dialog(app, "Choose a model file", dir, filter_exts(None));
                app.say("Choose a model file in the dialog…");
            } else {
                open_browser(app, &dir, filter_exts(None), None);
            }
            Ok(())
        }
        Ask::New => {
            let start = if EngineKind::ALL.iter().any(|k| k.name() == text) { format!("my-{text}") } else { format!("{text}-copy") };
            ask(app, "Name of the new profile", "Letters, digits, dots and dashes.", start, Ask::Name(text));
            Ok(())
        }
        Ask::Name(from) => create(app, text.trim(), &from),
        Ask::NameFile(path, info) => create_from_file(app, text.trim(), &path, &info),
        Ask::Delete => {
            let (name, file) = (s.name().unwrap_or("").to_string(), app.paths.config.join(s.file()));
            let word = if s.built_in() { "reset" } else { "delete" };
            if text.trim() != word {
                app.say("Nothing was changed");
                return Ok(());
            }
            std::fs::remove_file(&file)?;
            app.reload_config()?;
            load(app);
            app.say(if word == "reset" { format!("{name} is back to its defaults") } else { format!("Deleted {name}") });
            Ok(())
        }
    }
}

fn create_from_file(app: &mut App, name: &str, path: &Path, info: &ModelInfo) -> Result<()> {
    if name.is_empty() || name.starts_with('.') || !name.chars().all(|c| c.is_ascii_alphanumeric() || ".-_".contains(c)) {
        bail!("use letters, digits, dots and dashes for the name");
    }
    if Config::profile_names(&app.paths).iter().any(|n| n == name) {
        bail!("there is already a profile called {name}");
    }
    let engine = info.engine.unwrap_or(EngineKind::Ninfer);
    let table = Config::template(engine);
    let out_path = app.paths.config.join(format!("profiles/{name}.toml"));
    std::fs::create_dir_all(out_path.parent().context("no parent")?)?;
    write_private(&out_path, toml::to_string(&table)?.as_bytes())?;
    load(app);
    if let Some(s) = &mut app.profiles {
        s.index = s.names.iter().position(|n| n.0 == name).map_or(0, |i| i + 1);
        (s.form, s.scroll) = (true, 0);
    }
    load(app);
    attach_model(app, &path.display().to_string())
}

fn create(app: &mut App, name: &str, from: &str) -> Result<()> {
    if name.is_empty() || name.starts_with('.') || !name.chars().all(|c| c.is_ascii_alphanumeric() || ".-_".contains(c)) {
        bail!("use letters, digits, dots and dashes for the name");
    }
    if Config::profile_names(&app.paths).iter().any(|n| n == name) {
        bail!("there is already a profile called {name}");
    }
    let table = match EngineKind::ALL.into_iter().find(|k| k.name() == from) {
        Some(kind) => Config::template(kind),
        None => {
            let mut table = Config::profile_table(&app.paths, from)?;
            table.remove("measured");
            table
        }
    };
    let path = app.paths.config.join(format!("profiles/{name}.toml"));
    std::fs::create_dir_all(path.parent().context("no parent")?)?;
    write_private(&path, toml::to_string(&table)?.as_bytes())?;
    load(app);
    if let Some(s) = &mut app.profiles {
        s.index = s.names.iter().position(|n| n.0 == name).map_or(0, |i| i + 1);
        (s.form, s.scroll) = (true, 0);
    }
    load(app);
    if let Some(s) = &mut app.profiles {
        s.field = s.fields.iter().position(|f| f.kind == Kind::Model).unwrap_or(0);
    }
    app.say(format!("Created {name}. Pick its model file next"));
    Ok(())
}

/// The command a profile would run, one option per line.
fn launch_text(app: &App, name: &str) -> String {
    let shown = || -> Result<String> {
        let p = Config::profile(&app.paths, name)?;
        let mut out = String::new();
        for file in crate::setup::needed(&p) {
            let size = std::fs::metadata(app.cfg.find_model(file)?)?.len() as f64 / (1u64 << 30) as f64;
            out.push_str(&format!("{size:>6.1} GiB  {file}\n"));
        }
        let program = engine::engine_binary(&app.cfg, p.engine)?;
        let args = engine::launch_args(&app.cfg, &p, 0, "(secret)", Path::new("(key file)"))?;
        out.push_str(&format!("\n{}", program.display()));
        let mut after_port = false;
        for a in &args {
            let a = if std::mem::replace(&mut after_port, a == "--port") { "(free port)".into() } else { quote(a) };
            out.push_str(&if a.starts_with('-') { format!("\n    {a}") } else { format!(" {a}") });
        }
        if let Some(m) = &p.measured {
            out.push_str(&format!("\n\nMeasured with {} tokens: reads {:.0} tok/s, writes {:.1} tok/s, {} MiB of VRAM at most.", m.prompt_tokens, m.prefill_tps, m.decode_tps, m.vram_peak_mib));
        } else {
            out.push_str("\n\nNot measured yet. `lostra bench` times it and saves the result here.");
        }
        Ok(out)
    };
    shown().unwrap_or_else(|e| format!("This profile cannot start yet:\n{e:#}"))
}

pub async fn on_key(app: &mut App, k: KeyEvent) -> Result<()> {
    let Some(s) = &mut app.profiles else { return Ok(()) };
    let name = s.name().map(str::to_string);
    let rows = if s.form { s.fields.len() } else { s.names.len() + 1 };
    let at = if s.form { s.field } else { s.index };
    let to = match k.code {
        KeyCode::Down | KeyCode::Char('j') => Some((at + 1) % rows.max(1)),
        KeyCode::Up | KeyCode::Char('k') => Some((at + rows.max(1) - 1) % rows.max(1)),
        KeyCode::PageDown => Some((at + 8).min(rows.saturating_sub(1))),
        KeyCode::PageUp => Some(at.saturating_sub(8)),
        KeyCode::Home => Some(0),
        KeyCode::End => Some(rows.saturating_sub(1)),
        _ => None,
    };
    if let Some(to) = to {
        if s.form {
            s.field = to;
        } else {
            (s.index, s.field, s.scroll) = (to, 0, 0);
            load(app);
        }
        return Ok(());
    }
    match (k.code, name) {
        (KeyCode::Esc, _) if s.form => s.form = false,
        (KeyCode::Esc | KeyCode::Char('q'), _) => {
            app.profiles = None;
            app.focus = Focus::Input;
        }
        (KeyCode::Tab | KeyCode::BackTab, _) => s.form = !s.form,
        (KeyCode::Enter | KeyCode::Right, _) if !s.form => s.form = true,
        (KeyCode::Enter | KeyCode::Char(' '), _) => return enter(app),
        (KeyCode::Left | KeyCode::Right, _) if s.form => return step(app, k.code == KeyCode::Right),
        (KeyCode::Backspace | KeyCode::Delete, _) if s.form => {
            if let Some(f) = s.current() {
                return set(app, &f, None);
            }
        }
        (KeyCode::Char('e'), name) if s.form && s.current().is_some_and(|f| f.kind == Kind::Prompt) => {
            let target = match name {
                Some(n) => super::WriteTarget::ProfileNamed(n),
                None => super::WriteTarget::Prompt(super::PromptScope::Shared),
            };
            app.open_editor = Some(super::Outside::Direct(target));
        }
        (KeyCode::Char('n'), _) => {
            s.ask = Ask::New;
            let default = app.cfg.session.default_profile.clone();
            let mut items = vec![
                Item { label: "From a model file…".into(), detail: "auto-detect engine & settings".into(), value: NEW_FROM_FILE.into() },
                Item { label: format!("Like {default}"), detail: "all of its settings".into(), value: default },
            ];
            let about = ["for .ninfer files", "llama.cpp, for .gguf files", "for .gguf files", "for .basalt packs"];
            items.extend(EngineKind::ALL.iter().zip(about).map(|(k, about)| Item { label: format!("New {}", k.name()), detail: about.into(), value: k.name().into() }));
            app.pick("New profile", "profile", items);
        }
        (KeyCode::Char('c'), Some(name)) => {
            s.ask = Ask::New;
            return answered(app, name);
        }
        (KeyCode::Char('d'), Some(name)) => {
            Config::set(&app.paths, "config.toml", &["session", "default_profile"], name.clone().into())?;
            if app.view.is_none() {
                app.profile = name.clone();
            }
            app.reload_config()?;
            load(app);
            app.say(format!("New chats start with {name}"));
        }
        (KeyCode::Char('u'), Some(name)) => {
            app.profiles = None;
            app.focus = Focus::Input;
            Box::pin(app.act("model", &name)).await?;
            if app.view.is_none() {
                app.say(format!("{name} answers in this new chat"));
            }
        }
        (KeyCode::Char('l'), Some(name)) => app.overlay = Overlay::Text { title: format!("How {name} starts"), text: launch_text(app, &name), scroll: 0 },
        (KeyCode::Char('x'), Some(name)) => {
            if !app.paths.config.join(s.file()).exists() {
                bail!("{name} is built in and has no changes to take back");
            }
            let built_in = s.built_in();
            if !built_in && name == app.cfg.session.default_profile {
                bail!("{name} is the default profile; make another one the default first");
            }
            let (title, hint) = if built_in {
                (format!("Reset {name}?"), "Takes back every change you made to it. Type reset to confirm.")
            } else {
                (format!("Delete {name}?"), "Chats that use it will need another profile. The model file stays. Type delete to confirm.")
            };
            ask(app, &title, hint, String::new(), Ask::Delete);
        }
        (KeyCode::Char('c' | 'd' | 'u' | 'l' | 'x'), None) => app.say("Choose a profile on the left first"),
        _ => {}
    }
    Ok(())
}

pub fn on_mouse(app: &mut App, m: MouseEvent) -> Result<()> {
    let Some(s) = &mut app.profiles else { return Ok(()) };
    let at = Position::new(m.column, m.row);
    let on_form = s.form_area.contains(at);
    match m.kind {
        MouseEventKind::ScrollDown if on_form => s.field = (s.field + 1).min(s.fields.len().saturating_sub(1)),
        MouseEventKind::ScrollUp if on_form => s.field = s.field.saturating_sub(1),
        MouseEventKind::Down(MouseButton::Left) if on_form => {
            if let Some(Some(i)) = s.form_rows.get((m.row - s.form_area.y) as usize).copied() {
                let again = s.form && s.field == i;
                (s.form, s.field) = (true, i);
                if again {
                    return enter(app);
                }
            }
        }
        MouseEventKind::Down(MouseButton::Left) if s.list_area.contains(at) => {
            let row = (m.row - s.list_area.y) as usize;
            let row = if row == 0 { Some(0) } else { row.checked_sub(1).filter(|r| (1..=s.names.len()).contains(r)) };
            if let Some(row) = row {
                (s.index, s.form, s.field, s.scroll) = (row, false, 0, 0);
                load(app);
            }
        }
        _ => {}
    }
    Ok(())
}

fn slider(share: f64) -> String {
    let at = (share.clamp(0.0, 1.0) * 11.0).round() as usize;
    format!("{}●{}", "━".repeat(at), "─".repeat(11 - at))
}

pub fn draw(frame: &mut Frame, area: Rect, app: &mut App) {
    let Some(mut s) = app.profiles.take() else { return };
    let t = &app.theme;
    let muted = Style::new().fg(t.muted);
    let said = view::notice_lines(app, area.width.saturating_sub(4)).clamp(1, 4);
    let [body, notice, keys] = Layout::vertical([Constraint::Min(4), Constraint::Length(said), Constraint::Length(1)]).areas(area);
    let [left, right] = Layout::horizontal([Constraint::Length(if area.width >= 90 { 34 } else { 24 }), Constraint::Min(20)]).areas(body);
    frame.render_widget(Block::new().style(Style::new().bg(t.surface)), left);
    let list = left.inner(Margin::new(1, 1));
    s.list_area = list;
    let width = list.width as usize;
    let mark = |on: bool, focused: bool| match (on, focused) {
        (true, true) => Style::new().bg(t.accent).fg(t.background),
        (true, false) => Style::new().fg(t.accent).add_modifier(Modifier::BOLD),
        _ => Style::new().fg(t.text),
    };
    let mut lines = vec![Line::styled(format!("{:<width$}", "Shared settings"), mark(s.index == 0, !s.form)), Line::default()];
    for (i, (name, state)) in s.names.iter().enumerate() {
        let on = s.index == i + 1;
        let style = mark(on, !s.form);
        let star = if *name == app.cfg.session.default_profile { "default " } else { "" };
        let (note, color) = match state {
            Ok(()) => ("ready".to_string(), t.user),
            Err(e) => (e.clone(), t.warning),
        };
        let side = format!("{star}{note}");
        let label = view::clip_width(name, width.saturating_sub(side.len() + 1));
        let pad = width.saturating_sub(label.chars().count() + side.len());
        lines.push(Line::from(vec![Span::styled(format!("{label}{}", " ".repeat(pad)), style), Span::styled(side, if on && !s.form { style } else { Style::new().fg(color) })]));
    }
    frame.render_widget(Paragraph::new(lines), list);

    // The explanation keeps its place at the bottom, so the form does not jump.
    let [form, about] = Layout::vertical([Constraint::Min(3), Constraint::Length(6)]).areas(right.inner(Margin::new(2, 1)));
    s.form_area = form;
    let label = 18usize;
    let room = (form.width as usize).saturating_sub(label + 2);
    let mut rows: Vec<(Line, Option<usize>)> = Vec::new();
    let mut section = "";
    for (i, f) in s.fields.iter().enumerate() {
        if f.section != section {
            if !section.is_empty() {
                rows.push((Line::default(), None));
            }
            section = f.section;
            rows.push((Line::styled(section, Style::new().fg(t.accent).add_modifier(Modifier::BOLD)), None));
        }
        let on = s.form && i == s.field;
        let value = s.value(f);
        let number = value.and_then(|v| v.as_float().or(v.as_integer().map(|n| n as f64)));
        let shown = match (f.kind, value) {
            (Kind::Slide(min, max, ..), Some(_)) => format!("{} {}", slider((number.unwrap_or(min) - min) / (max - min)), number.unwrap_or(0.0)),
            (Kind::Choice(options), _) => {
                let now = value.and_then(Value::as_str).unwrap_or("");
                match options.iter().find(|o| o.0 == now) {
                    Some((v, about)) if about.is_empty() || v.is_empty() => if v.is_empty() { about.to_string() } else { v.to_string() },
                    Some((v, about)) => format!("{v}  {about}"),
                    None if now.is_empty() => "the engine decides".into(),
                    None => now.into(),
                }
            }
            (Kind::Prompt, v) => match (prompt_file_of(&s), v.and_then(Value::as_str)) {
                (Some(_), _) => "in the file below".into(),
                (_, Some(text)) => text.lines().next().unwrap_or("").into(),
                _ => "the shared prompt".into(),
            },
            (_, Some(v)) => show(v),
            (Kind::Switch, None) => "off".into(),
            (Kind::Model, None) => "Choose a file".into(),
            (Kind::Editor, None) => format!("auto ({})", super::chosen_editor(&app.cfg).map_or_else(|| "none".into(), |e| e.cmd)),
            (Kind::Program, None) => EngineKind::ALL.into_iter().find(|k| Some(&k.name()) == f.key.last()).and_then(|k| engine::engine_binary(&app.cfg, k).ok()).map_or("not installed".into(), |p| format!("found: {}", p.display())),
            (Kind::Slide(..) | Kind::Steps(_), None) => "the engine decides".into(),
            _ => "none".into(),
        };
        // A profile of your own has nothing to differ from.
        let changed = s.built_in() && s.changed(f);
        let style = if on { Style::new().bg(t.surface).fg(t.text).add_modifier(Modifier::BOLD) } else { Style::new().fg(t.text) };
        let color = match (value.is_some(), f.kind) {
            (false, Kind::Model) => t.warning,
            (false, _) => t.muted,
            _ => t.text,
        };
        let note = if changed { "  changed" } else { "" };
        let shown = view::clip_width(&shown, room.saturating_sub(note.len()));
        let mut line = Line::from(vec![
            Span::styled(if on { "▌ " } else { "  " }, Style::new().fg(t.accent)),
            Span::styled(format!("{:<label$}", f.label), if on { style } else { muted }),
            Span::styled(shown, style.fg(color)),
            Span::styled(note, Style::new().fg(t.warning)),
        ]);
        if on {
            line = line.style(Style::new().bg(t.surface));
        }
        rows.push((line, Some(i)));
    }
    let height = form.height as usize;
    let at = rows.iter().position(|r| r.1 == Some(s.field)).unwrap_or(0);
    // Keep the section's title in sight when its first setting is marked.
    let top = if s.field == 0 { 0 } else { at.saturating_sub(1) };
    s.scroll = s.scroll.clamp((at + 1).saturating_sub(height), top).min(rows.len().saturating_sub(height));
    s.form_rows = rows.iter().skip(s.scroll).take(height).map(|r| r.1).collect();
    let more = rows.len() > s.scroll + height;
    for (y, (line, _)) in rows.iter().skip(s.scroll).take(height).enumerate() {
        frame.render_widget(line, Rect { y: form.y + y as u16, height: 1, ..form });
    }
    if more {
        frame.render_widget(Line::styled("┄ more below ┄", muted).right_aligned(), Rect { y: form.bottom(), height: 1, ..form });
    }
    if let Some(f) = s.current() {
        let default = get(&s.base, f.key).filter(|v| v.as_str() != Some(""));
        let mut text = vec![Line::raw(f.about)];
        match default {
            _ if f.kind == Kind::Prompt => {}
            Some(d) if s.changed(&f) => text.push(Line::styled(format!("Default: {}. Backspace goes back to it.", view::clip_width(&show(d), 70)), muted)),
            None if s.changed(&f) => text.push(Line::styled("Not set by default. Backspace clears it.", muted)),
            _ => {}
        }
        frame.render_widget(Paragraph::new(text).wrap(Wrap { trim: true }), Rect { y: about.y + 1, height: about.height.saturating_sub(1), ..about });
    }
    if app.notice.is_some() {
        view::draw_notice(frame, notice, app);
    }
    frame.render_widget(Block::new().style(Style::new().bg(t.surface)), keys);
    let hints: &[(&str, &str)] = if s.form && s.current().is_some_and(|f| f.kind == Kind::Prompt) {
        &[("Enter", "edit inline"), ("e", "external editor"), ("Backspace", "default"), ("l", "see command"), ("u", "use"), ("Esc", "back")]
    } else if s.form {
        &[("←→", "change"), ("Enter", "edit"), ("Backspace", "default"), ("l", "see command"), ("u", "use"), ("Esc", "back")]
    } else {
        &[("Enter", "open"), ("n", "new"), ("c", "copy"), ("d", "make default"), ("u", "use"), ("l", "see command"), ("x", "delete or reset"), ("Esc", "close")]
    };
    let hints = hints.iter().flat_map(|(k, what)| [Span::styled(format!(" {k}"), Style::new().fg(t.accent)), Span::styled(format!(" {what} "), muted)]);
    frame.render_widget(Line::from(hints.collect::<Vec<_>>()), keys);
    app.profiles = Some(s);
}

fn prompt_file_of(s: &State) -> Option<&str> {
    let key: &[&str] = if s.name().is_some() { &["system_prompt_file"] } else { &["session", "system_prompt_file"] };
    get(&s.values, key)?.as_str().filter(|f| !f.is_empty())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn values_are_split_and_checked() {
        let line = "--a 'two words' \"x y\" z\\ z ''";
        assert_eq!(words(line).unwrap(), ["--a", "two words", "x y", "z z", ""]);
        assert_eq!(words(&words(line).unwrap().iter().map(|w| quote(w)).collect::<Vec<_>>().join(" ")).unwrap(), words(line).unwrap());
        assert!(words("'open").is_err());

        let all = fields(EngineKind::Ninfer);
        let field = |label: &str| all.iter().find(|f| f.label == label).copied().unwrap();
        assert_eq!(parse(&field("Context"), "96K").unwrap(), Some(Value::Integer(98_304)));
        assert_eq!(parse(&field("Temperature"), "0,65").unwrap(), Some(Value::Float(0.65)));
        assert_eq!(parse(&field("Temperature"), " ").unwrap(), None);
        for (label, text) in [("Context", "12"), ("Context", "x"), ("Temperature", "3"), ("Tokens guessed", "16"), ("Prompt file", "/no/such.md")] {
            assert!(parse(&field(label), text).is_err(), "{label} {text}");
        }
    }

    #[test]
    fn every_engine_shows_only_what_it_uses() {
        for kind in EngineKind::ALL {
            let template = Config::template(kind);
            let shown = fields(kind);
            for key in template.keys().filter(|k| *k != "sampling") {
                assert!(shown.iter().any(|f| f.key == [key.as_str()]), "{} sets {key}, which the editor does not show", kind.name());
            }
            for f in &shown {
                if let (Kind::Choice(options), Some(v)) = (f.kind, get(&template, f.key).and_then(Value::as_str)) {
                    assert!(options.iter().any(|o| o.0 == v), "{v} is not a choice for {}", f.label);
                }
            }
        }
        let has = |k, label: &str| fields(k).iter().any(|f| f.label == label);
        assert!(has(EngineKind::Ninfer, "Experts") && !has(EngineKind::Basalt, "Experts") && has(EngineKind::Llama, "Vision file"));
    }

    #[test]
    fn model_files_are_found_by_engine() {
        let dir = tempfile::tempdir().unwrap();
        let p = crate::config::test_paths(dir.path());
        let mut cfg = Config::load(&p).unwrap();
        let models = dir.path().join("m");
        std::fs::create_dir_all(models.join("sub")).unwrap();
        for f in ["a.ninfer", "x-ngram-table.ninfer", "sub/b.gguf", "sub/mmproj-b.gguf"] {
            std::fs::write(models.join(f), "x").unwrap();
        }
        cfg.models.dirs = vec![models.display().to_string()];
        let names = |engine, kind| model_files(&cfg, engine, kind).into_iter().map(|f| f.0).collect::<Vec<_>>();
        assert_eq!(names(EngineKind::Ninfer, Kind::Model), ["a.ninfer"]);
        assert_eq!(names(EngineKind::Ninfer, Kind::Table), ["x-ngram-table.ninfer"]);
        assert_eq!(names(EngineKind::Llama, Kind::Model), ["sub/b.gguf"]);
        assert_eq!(names(EngineKind::Llama, Kind::Projector), ["sub/mmproj-b.gguf"]);
        assert!(cfg.find_model("sub/b.gguf").is_ok(), "what is stored can be found again");
    }

    #[test]
    fn parse_cleans_file_urls_and_attach_handles_dense_and_moe() {
        use std::io::Write;
        let dir = tempfile::tempdir().unwrap();
        let p = crate::config::test_paths(dir.path());
        std::fs::create_dir_all(p.config.join("profiles")).unwrap();
        let weights = dir.path().join("weights");
        std::fs::create_dir_all(&weights).unwrap();

        let dense_ninfer = weights.join("glimmer.ninfer");
        {
            let json = r#"{"components":{"dflash2":{},"text":{"config":{"model_type":"muse_glimmer","max_position_embeddings":1048576}},"vision":{}},"metadata":{"name":"Glimmer"}}"#;
            let hdr_len = (16 + 16 + json.len()) as u64;
            let mut f = std::fs::File::create(&dense_ninfer).unwrap();
            f.write_all(b"NINFER\x00\x04").unwrap();
            f.write_all(&hdr_len.to_le_bytes()).unwrap();
            f.write_all(&[0u8; 16]).unwrap();
            f.write_all(json.as_bytes()).unwrap();
        }
        let all = fields(EngineKind::Ninfer);
        let model_field = all.iter().find(|f| f.label == "Model file").copied().unwrap();
        let url = format!("file://{}", dense_ninfer.display());
        assert_eq!(parse(&model_field, &url).unwrap(), Some(Value::String(dense_ninfer.display().to_string())));

        let (done, _) = tokio::sync::mpsc::unbounded_channel();
        let client = crate::client::Client::dummy();
        let mut app = App::new(p.clone(), client, done, None, crate::config::Mode::Default).unwrap();
        open(&mut app, None);
        let info = model::inspect(&dense_ninfer);
        create_from_file(&mut app, "glimmer", &dense_ninfer, &info).unwrap();
        let prof = Config::profile(&p, "glimmer").unwrap();
        assert_eq!((prof.engine, prof.vision, prof.spec.as_deref(), prof.ngram_table, prof.ngram_residency, prof.expert_residency, prof.ctx), (EngineKind::Ninfer, true, Some("dflash2"), None, None, None, 65_536));

        // Clearing optional field on custom profile removes it rather than restoring defaults.
        let kv_field = all.iter().find(|f| f.label == "Context cache").copied().unwrap();
        set(&mut app, &kv_field, None).unwrap();
        assert!(Config::profile(&p, "glimmer").unwrap().kv_dtype.is_none());

        // Dense GGUF omits --cpu-moe and sets vision=false when no mmproj exists.
        let dense_gguf = weights.join("llama8b.gguf");
        {
            let mut buf = Vec::new();
            buf.extend_from_slice(b"GGUF");
            buf.extend_from_slice(&3u32.to_le_bytes());
            buf.extend_from_slice(&0u64.to_le_bytes());
            buf.extend_from_slice(&2u64.to_le_bytes());
            for (k, v) in [("general.architecture", "llama"), ("general.name", "Llama 8B")] {
                buf.extend_from_slice(&(k.len() as u64).to_le_bytes());
                buf.extend_from_slice(k.as_bytes());
                buf.extend_from_slice(&8u32.to_le_bytes());
                buf.extend_from_slice(&(v.len() as u64).to_le_bytes());
                buf.extend_from_slice(v.as_bytes());
            }
            std::fs::write(&dense_gguf, buf).unwrap();
        }
        let ginfo = model::inspect(&dense_gguf);
        create_from_file(&mut app, "llama8b", &dense_gguf, &ginfo).unwrap();
        let gprof = Config::profile(&p, "llama8b").unwrap();
        assert_eq!(gprof.engine, EngineKind::Llama);
        assert!(!gprof.vision && !gprof.extra_args.iter().any(|a| a == "--cpu-moe"));
    }
}
