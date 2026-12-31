use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use toml::{Table, Value};

pub const DEFAULT_CONFIG: &str = include_str!("../share/config.toml");

#[derive(Clone, Debug)]
pub struct Paths {
    pub config: PathBuf,
    pub data: PathBuf,
    pub runtime: PathBuf,
}

impl Paths {
    pub fn from_env() -> Result<Self> {
        let home = PathBuf::from(std::env::var("HOME").context("HOME is not set")?);
        let dir = |var: &str, fallback: &str| {
            std::env::var_os(var)
                .filter(|v| !v.is_empty())
                .map_or_else(|| home.join(fallback), PathBuf::from)
                .join("lostra")
        };
        // No fallback to /tmp: the runtime dir holds sockets and keys, and must be a private tmpfs.
        let runtime = std::env::var_os("XDG_RUNTIME_DIR").context("XDG_RUNTIME_DIR is not set")?;
        Ok(Self {
            config: dir("XDG_CONFIG_HOME", ".config"),
            data: dir("XDG_DATA_HOME", ".local/share"),
            runtime: PathBuf::from(runtime).join("lostra"),
        })
    }
    pub fn socket(&self) -> PathBuf {
        self.runtime.join("lostrad.sock")
    }
}

pub fn private_dir(path: &Path) -> Result<()> {
    use std::os::unix::fs::PermissionsExt;
    std::fs::create_dir_all(path).with_context(|| format!("create {}", path.display()))?;
    std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o700))?;
    Ok(())
}

/// Write a 0600 file through a unique synced temp file, so a crash leaves the old one or the new one.
pub fn write_private(path: &Path, bytes: &[u8]) -> Result<()> {
    use std::io::Write;
    use std::os::unix::fs::OpenOptionsExt;
    let mut name = std::ffi::OsString::from(".");
    name.push(path.file_name().context("path has no file name")?);
    name.push(format!(".tmp.{}", crate::store::new_id()));
    let tmp = path.with_file_name(name);
    let mut f = std::fs::OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(0o600)
        .open(&tmp)?;
    let res = (|| -> Result<()> {
        f.write_all(bytes)?;
        f.sync_all()?;
        std::fs::rename(&tmp, path).with_context(|| format!("write {}", path.display()))
    })();
    if res.is_err() {
        let _ = std::fs::remove_file(&tmp);
    }
    res
}

pub fn expand(path: &str) -> PathBuf {
    match path.strip_prefix('~') {
        Some(rest) if rest.is_empty() || rest.starts_with('/') => {
            PathBuf::from(std::env::var_os("HOME").unwrap_or_default())
                .join(rest.trim_start_matches('/'))
        }
        _ => PathBuf::from(path),
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Config {
    pub ui: Ui,
    pub session: Session,
    pub security: Security,
    pub tools: Tools,
    pub skills: Skills,
    pub extensions: Extensions,
    pub web: Web,
    pub media: Media,
    pub models: Models,
    pub engines: Engines,
    pub rea: Rea,
    #[serde(default)]
    pub mcp: BTreeMap<String, McpServer>,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Ui {
    pub theme: String,
    #[serde(default = "off_mode")]
    pub transparency: String,
    #[serde(default)]
    pub transparent_surfaces: Vec<String>,
    #[serde(default = "one")]
    pub surface_opacity: f64,
    pub reduced_motion: bool,
    pub send_key: String,
    pub images: bool,
    #[serde(default = "compact_mode")]
    pub image_preview: String,
    #[serde(default = "compact_mode")]
    pub attachment_preview: String,
    pub copy_on_select: bool,
    #[serde(default)]
    pub bell: bool,
    #[serde(default)]
    pub editor: String,
}
fn off_mode() -> String {
    "off".into()
}
fn compact_mode() -> String {
    "compact".into()
}
fn one() -> f64 {
    1.0
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Session {
    pub default_profile: String,
    pub default_personality: String,
    pub auto_compact: bool,
    pub compact_at: [f64; 3],
    pub keep_recent_turns: usize,
    pub system_prompt: String,
    pub system_prompt_file: String,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Security {
    pub unlock: Vec<String>,
    pub idle_lock_minutes: u64,
    pub clipboard_clear_seconds: u64,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Permission {
    Allow,
    Ask,
    Deny,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Tools {
    pub roots: Vec<String>,
    pub deny: Vec<String>,
    pub max_rounds: usize,
    pub timeout_seconds: u64,
    pub permissions: BTreeMap<String, Permission>,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Skills {
    pub dirs: Vec<String>,
    pub off: Vec<String>,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Extensions {
    pub index: String,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Web {
    pub searxng_url: String,
    pub firecrawl_url: String,
    pub firecrawl_key_file: String,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Media {
    pub max_frames: usize,
    pub tokens_per_frame: usize,
    pub whisper_model: String,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Models {
    pub dirs: Vec<String>,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Engines {
    pub ninfer: String,
    pub llama: String,
    pub strata: String,
    pub basalt: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Rea {
    pub enabled: bool,
    pub command: String,
    pub permission: Permission,
    pub catalog: String,
    pub pack: String,
    #[serde(default)]
    pub families: Vec<String>,
    pub timeout_seconds: u64,
    pub startup_timeout_seconds: u64,
    pub ghidra_home: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct McpServer {
    pub command: String,
    #[serde(default)]
    pub args: Vec<String>,
    #[serde(default)]
    pub env: BTreeMap<String, String>,
    #[serde(default = "ask")]
    pub permission: Permission,
    #[serde(default)]
    pub timeout_seconds: Option<u64>,
    #[serde(default)]
    pub startup_timeout_seconds: Option<u64>,
}
fn ask() -> Permission {
    Permission::Ask
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum EngineKind {
    Ninfer,
    Llama,
    Strata,
    Basalt,
}

impl EngineKind {
    pub const ALL: [Self; 4] = [Self::Ninfer, Self::Llama, Self::Strata, Self::Basalt];
    pub fn name(self) -> &'static str {
        match self {
            Self::Ninfer => "ninfer",
            Self::Llama => "llama",
            Self::Strata => "strata",
            Self::Basalt => "basalt",
        }
    }
}

/// How much the model may do by itself. It belongs to the window, so a new window always starts in Default.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Mode {
    #[default]
    Default,
    /// Looks at everything, changes nothing.
    Plan,
    /// No sandbox, no folder limits, no questions.
    Yeet,
}

/// Where a request came from: the window's mode, its folder and its PATH.
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default)]
pub struct Scope {
    pub mode: Mode,
    pub cwd: Option<PathBuf>,
    pub path: Option<String>,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Profile {
    pub engine: EngineKind,
    pub model: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ngram_table: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ngram_residency: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expert_residency: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub mmproj: Option<String>,
    #[serde(default)]
    pub vision: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub spec: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub draft_model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub draft_tokens: Option<u32>,
    pub ctx: usize,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub kv_dtype: Option<String>,
    #[serde(default = "high")]
    pub reasoning_effort: String,
    #[serde(default = "megapixel")]
    pub image_budget_px: u32,
    #[serde(default)]
    pub extra_args: Vec<String>,
    /// Replaces the shared system prompt for this profile. The file wins over the text.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub system_prompt: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub system_prompt_file: Option<String>,
    pub sampling: Sampling,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub download: Vec<Download>,
    /// Filled in by `lostra bench`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub measured: Option<Measured>,
}
fn high() -> String {
    "high".into()
}
fn megapixel() -> u32 {
    1_000_000
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Sampling {
    pub thinking: Table,
    pub direct: Table,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Download {
    pub repo: String,
    pub file: String,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Measured {
    pub prompt_tokens: u64,
    pub prefill_tps: f64,
    pub decode_tps: f64,
    pub vram_peak_mib: u64,
}

/// How much of a personality shows in its replies.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Verbosity {
    Low,
    #[default]
    Medium,
    High,
}

impl Verbosity {
    pub fn name(self) -> &'static str {
        match self {
            Self::Low => "low",
            Self::Medium => "medium",
            Self::High => "high",
        }
    }
}

/// Who answers: a saved personality or imported Character Card (V1/V2/V3) in personalities/NAME.toml.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Personality {
    #[serde(default)]
    pub verbosity: Verbosity,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub prompt: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub personality: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub scenario: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub first_mes: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub mes_example: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub system_prompt: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub post_history_instructions: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub alternate_greetings: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tags: Vec<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub creator: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub creator_notes: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub character_version: String,
}

impl Personality {
    pub fn display_name<'a>(&'a self, slug: &'a str) -> &'a str {
        if self.name.trim().is_empty() {
            slug
        } else {
            self.name.trim()
        }
    }

    pub fn is_card(&self) -> bool {
        !self.description.trim().is_empty()
            || !self.personality.trim().is_empty()
            || !self.scenario.trim().is_empty()
            || !self.mes_example.trim().is_empty()
            || !self.first_mes.trim().is_empty()
            || !self.system_prompt.trim().is_empty()
            || !self.post_history_instructions.trim().is_empty()
    }

    pub fn get_field(&self, field: &str) -> &str {
        match field {
            "prompt" => &self.prompt,
            "name" => &self.name,
            "description" => &self.description,
            "personality" => &self.personality,
            "scenario" => &self.scenario,
            "first_mes" => &self.first_mes,
            "mes_example" => &self.mes_example,
            "system_prompt" => &self.system_prompt,
            "post_history_instructions" => &self.post_history_instructions,
            "creator" => &self.creator,
            "creator_notes" => &self.creator_notes,
            "character_version" => &self.character_version,
            _ => "",
        }
    }

    pub fn set_field(&mut self, field: &str, value: String) {
        let slot = match field {
            "prompt" => &mut self.prompt,
            "name" => &mut self.name,
            "description" => &mut self.description,
            "personality" => &mut self.personality,
            "scenario" => &mut self.scenario,
            "first_mes" => &mut self.first_mes,
            "mes_example" => &mut self.mes_example,
            "system_prompt" => &mut self.system_prompt,
            "post_history_instructions" => &mut self.post_history_instructions,
            "creator" => &mut self.creator,
            "creator_notes" => &mut self.creator_notes,
            "character_version" => &mut self.character_version,
            _ => return,
        };
        *slot = value;
    }

    /// Replace common Character Card macros (`{{char}}`, `{{user}}`, `<CHAR>`, `<USER>`).
    fn expand_macros(&self, slug: &str, text: &str) -> String {
        let char_name = self.display_name(slug);
        text.replace("{{char}}", char_name)
            .replace("{{CHAR}}", char_name)
            .replace("<CHAR>", char_name)
            .replace("{{user}}", "the user")
            .replace("{{USER}}", "the user")
            .replace("<USER>", "the user")
    }

    /// Render this personality (or Character Card) into system-prompt text.
    pub fn render_prompt(&self, slug: &str) -> String {
        if !self.is_card() {
            return self.expand_macros(slug, self.prompt.trim());
        }
        let mut sections: Vec<String> = Vec::new();
        if !self.name.trim().is_empty() {
            sections.push(format!("Character: {}", self.name.trim()));
        }
        for (label, text) in [
            ("Description", &self.description),
            ("Personality", &self.personality),
            ("Scenario", &self.scenario),
            ("Instructions", &self.prompt),
            ("System prompt", &self.system_prompt),
            ("Example dialogue", &self.mes_example),
            ("Additional instructions", &self.post_history_instructions),
        ] {
            let trimmed = text.trim();
            if !trimmed.is_empty() {
                sections.push(format!("## {label}\n{}", self.expand_macros(slug, trimmed)));
            }
        }
        sections.join("\n\n")
    }

    /// Concise single-line summary for lists and pickers.
    pub fn summary(&self, slug: &str) -> String {
        let first = [
            &self.personality,
            &self.description,
            &self.prompt,
            &self.system_prompt,
        ]
        .into_iter()
        .find_map(|s| s.lines().map(str::trim).find(|l| !l.is_empty()))
        .unwrap_or("");
        let kind = if self.is_card() { "card · " } else { "" };
        if first.is_empty() {
            format!("{kind}{} verbosity", self.verbosity.name())
        } else {
            let expanded = self.expand_macros(slug, first);
            format!("{kind}{} verbosity: {expanded}", self.verbosity.name())
        }
    }
}

fn merge(base: &mut Table, over: Table) {
    for (key, value) in over {
        match (base.get_mut(&key), value) {
            (Some(Value::Table(b)), Value::Table(o)) => merge(b, o),
            (_, value) => {
                base.insert(key, value);
            }
        }
    }
}

fn read_table(path: &Path) -> Result<Table> {
    match std::fs::read_to_string(path) {
        Ok(text) => text
            .parse()
            .with_context(|| format!("parse {}", path.display())),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(Table::new()),
        Err(e) => Err(e).with_context(|| format!("read {}", path.display())),
    }
}

impl Config {
    pub fn load(paths: &Paths) -> Result<Self> {
        let file = paths.config.join("config.toml");
        let mut table: Table = DEFAULT_CONFIG.parse()?;
        merge(&mut table, read_table(&file)?);
        let cfg: Config = table
            .try_into()
            .with_context(|| format!("invalid setting in {}", file.display()))?;
        let [a, b, c] = cfg.session.compact_at;
        if !(0.0 < a && a <= b && b <= c && c < 1.0) {
            bail!("session.compact_at must be three rising fractions below 1");
        }
        if !["enter", "alt+enter"].contains(&cfg.ui.send_key.as_str()) {
            bail!("ui.send_key must be \"enter\" or \"alt+enter\"");
        }
        if !["off", "canvas", "panels", "full", "custom"].contains(&cfg.ui.transparency.as_str()) {
            bail!(
                "ui.transparency must be \"off\", \"canvas\", \"panels\", \"full\" or \"custom\""
            );
        }
        for s in &cfg.ui.transparent_surfaces {
            if !["canvas", "sidebar", "status", "cards", "popups"].contains(&s.as_str()) {
                bail!("unknown surface {s:?} in ui.transparent_surfaces");
            }
        }
        if !(0.0..=1.0).contains(&cfg.ui.surface_opacity) {
            bail!("ui.surface_opacity must be between 0.0 and 1.0");
        }
        if !["hot-cold", "full"].contains(&cfg.rea.catalog.as_str()) {
            bail!("rea.catalog must be \"hot-cold\" or \"full\"");
        }
        if ![
            "all", "native", "web", "android", "dotnet", "firmware", "files", "evidence", "custom",
        ]
        .contains(&cfg.rea.pack.as_str())
        {
            bail!("unknown rea.pack {:?}", cfg.rea.pack);
        }
        if !(1..=3600).contains(&cfg.rea.timeout_seconds) {
            bail!("rea.timeout_seconds must be between 1 and 3600");
        }
        if !(1..=600).contains(&cfg.rea.startup_timeout_seconds) {
            bail!("rea.startup_timeout_seconds must be between 1 and 600");
        }
        if cfg.security.unlock.is_empty()
            || !cfg
                .security
                .unlock
                .iter()
                .all(|u| matches!(u.as_str(), "keyring" | "passphrase"))
        {
            bail!("security.unlock must contain \"keyring\" and/or \"passphrase\"");
        }
        Ok(cfg)
    }

    /// Set one dotted key in the user's file, keeping the rest of it, comments included.
    pub fn set(paths: &Paths, file: &str, dotted: &[&str], value: Value) -> Result<()> {
        Self::edit(paths, file, &[(dotted, Some(value))])
    }

    /// Set or remove (`None`) several dotted keys in one write.
    pub fn edit(paths: &Paths, file: &str, changes: &[(&[&str], Option<Value>)]) -> Result<()> {
        let path = paths.config.join(file);
        let text = if path.exists() {
            std::fs::read_to_string(&path)?
        } else {
            String::new()
        };
        let mut root: toml_edit::DocumentMut = text
            .parse()
            .with_context(|| format!("parse {}", path.display()))?;
        for (dotted, value) in changes {
            let (last, parents) = dotted.split_last().context("empty key")?;
            let mut table = root.as_table_mut() as &mut dyn toml_edit::TableLike;
            for part in parents {
                table = table
                    .entry(part)
                    .or_insert_with(toml_edit::table)
                    .as_table_like_mut()
                    .with_context(|| format!("{part} is not a table"))?;
            }
            match value {
                Some(value) => {
                    let value: toml_edit::Value = value.to_string().parse()?;
                    table.insert(last, toml_edit::value(value));
                }
                None => {
                    table.remove(last);
                }
            }
        }
        private_dir(path.parent().context("no parent")?)?;
        write_private(&path, root.to_string().as_bytes())
    }

    pub fn profile_names(paths: &Paths) -> Vec<String> {
        Self::names_in(paths, "profiles")
    }

    pub fn personality_names(paths: &Paths) -> Vec<String> {
        Self::names_in(paths, "personalities")
            .into_iter()
            .filter(|n| !Self::RESERVED_PERSONALITY.contains(&n.as_str()))
            .collect()
    }

    fn names_in(paths: &Paths, folder: &str) -> Vec<String> {
        let mut names = Vec::new();
        for entry in std::fs::read_dir(paths.config.join(folder))
            .into_iter()
            .flatten()
            .flatten()
        {
            let path = entry.path();
            if path.is_file()
                && path.extension().is_some_and(|e| e == "toml")
                && let Some(stem) = path.file_stem().and_then(|s| s.to_str())
                && !stem.starts_with('.')
                && !names.iter().any(|n| n == stem)
            {
                names.push(stem.into());
            }
        }
        names.sort();
        names
    }

    /// Use `preferred` when it exists; otherwise fall back to the first user profile (or empty).
    pub fn resolve_profile(paths: &Paths, preferred: &str) -> String {
        if !preferred.is_empty() && Self::profile_table(paths, preferred).is_ok() {
            return preferred.to_string();
        }
        Self::profile_names(paths)
            .into_iter()
            .next()
            .unwrap_or_default()
    }

    /// Where a new profile for an engine starts. Dense-safe defaults; attaching a model fills the rest.
    pub fn template(engine: EngineKind) -> Table {
        let special = match engine {
            EngineKind::Ninfer => "ctx = 65536\n",
            EngineKind::Llama => "ctx = 32768\n",
            EngineKind::Strata => "ctx = 32768\n",
            // The values of /opt/basalt/configs/rtx3090-parasyte-vision.json, without assuming vision or PLE.
            EngineKind::Basalt => {
                "ctx = 65536\nkv_dtype = \"int8\"\n\
                 extra_args = [\"--max-running\", \"2\", \"--vram-reserve-mib\", \"700\", \"--ram-reserve-mib\", \"6144\"]\n"
            }
        };
        let sampling = "[sampling.thinking]\ntemperature = 1.0\ntop_p = 0.95\ntop_k = 20\n\
                        [sampling.direct]\ntemperature = 0.7\ntop_p = 0.8\ntop_k = 20\npresence_penalty = 1.5\n";
        format!(
            "engine = {:?}\nmodel = \"\"\nreasoning_effort = \"high\"\n{special}{sampling}",
            engine.name()
        )
        .parse()
        .expect("valid template")
    }

    /// A profile's settings before they are checked.
    pub fn profile_table(paths: &Paths, name: &str) -> Result<Table> {
        if name.is_empty() || name.contains(['/', '\\']) || name.starts_with('.') {
            bail!("bad profile name {name:?}");
        }
        let table = read_table(&paths.config.join(format!("profiles/{name}.toml")))?;
        if table.is_empty() {
            let known = Self::profile_names(paths);
            if known.is_empty() {
                bail!(
                    "no model profiles yet; open /profiles (Ctrl+P) to add one from a model file"
                );
            }
            bail!("no profile named {name:?}; known: {}", known.join(", "));
        }
        Ok(table)
    }

    pub fn profile(paths: &Paths, name: &str) -> Result<Profile> {
        let table = Self::profile_table(paths, name)?;
        let p: Profile = table
            .try_into()
            .with_context(|| format!("invalid profile {name}"))?;
        if p.ctx < 512 {
            bail!("profile {name}: ctx must be at least 512");
        }
        if p.image_budget_px < 50_000 {
            bail!("profile {name}: image_budget_px must be at least 50000");
        }
        if let Some(d) = p.draft_tokens
            && !(1..=64).contains(&d)
        {
            bail!("profile {name}: draft_tokens must be between 1 and 64");
        }
        Ok(p)
    }

    pub const RESERVED_PERSONALITY: &'static [&'static str] = &[
        "new", "edit", "default", "off", "import", "export", "delete",
    ];

    /// Where a personality is saved, below the config folder. The words /personality uses itself cannot be names.
    pub fn personality_file(name: &str) -> Result<String> {
        if name.is_empty()
            || name.starts_with('.')
            || !name
                .chars()
                .all(|c| c.is_ascii_alphanumeric() || ".-_".contains(c))
        {
            bail!("use letters, digits, dots and dashes for the personality name");
        }
        if Self::RESERVED_PERSONALITY.contains(&name) {
            bail!("{name} is a command of /personality; choose another name");
        }
        Ok(format!("personalities/{name}.toml"))
    }

    pub fn personality(paths: &Paths, name: &str) -> Result<Personality> {
        let table = read_table(&paths.config.join(Self::personality_file(name)?))?;
        if table.is_empty() {
            bail!("no personality named {name:?}; choose another with /personality");
        }
        table
            .try_into()
            .with_context(|| format!("invalid personality {name}"))
    }

    pub fn save_personality(paths: &Paths, name: &str, p: &Personality) -> Result<()> {
        let path = paths.config.join(Self::personality_file(name)?);
        private_dir(path.parent().context("no parent")?)?;
        write_private(&path, toml::to_string_pretty(p)?.as_bytes())
    }

    pub fn find_model(&self, file: &str) -> Result<PathBuf> {
        if file.is_empty() {
            bail!("no model file is chosen yet; pick one in /profiles");
        }
        let direct = expand(file);
        if direct.is_absolute() && direct.exists() {
            return Ok(direct);
        }
        self.models
            .dirs
            .iter()
            .map(|d| expand(d).join(file))
            .find(|p| p.exists())
            .with_context(|| {
                format!(
                    "{file} is not in {}; run `lostra setup`",
                    self.models.dirs.join(", ")
                )
            })
    }

    pub fn permission(&self, tool: &str) -> Permission {
        self.tools
            .permissions
            .get(tool)
            .copied()
            .unwrap_or(Permission::Ask)
    }

    pub fn prompt_presets(paths: &Paths) -> Vec<(String, PathBuf)> {
        let mut out: Vec<(String, PathBuf)> = std::fs::read_dir(paths.config.join("prompts"))
            .into_iter()
            .flatten()
            .flatten()
            .filter_map(|e| {
                let p = e.path();
                let ext = p.extension()?.to_str()?;
                if !matches!(ext, "md" | "txt") || !p.is_file() {
                    return None;
                }
                let stem = p.file_stem()?.to_str()?.to_string();
                (!stem.starts_with('.')).then_some((stem, p))
            })
            .collect();
        out.sort_by(|a, b| a.0.cmp(&b.0));
        out
    }

    pub fn read_preset(paths: &Paths, name: &str) -> Result<String> {
        if name.is_empty()
            || name.starts_with('.')
            || name.contains(['/', '\\'])
            || name.contains("..")
        {
            bail!("bad template name {name:?}");
        }
        let dir = paths.config.join("prompts");
        for ext in ["md", "txt"] {
            let p = dir.join(format!("{name}.{ext}"));
            if p.is_file() {
                return std::fs::read_to_string(&p)
                    .with_context(|| format!("read {}", p.display()));
            }
        }
        bail!("no template named {name:?}")
    }

    pub fn save_preset(paths: &Paths, name: &str, text: &str) -> Result<PathBuf> {
        if name.is_empty()
            || name.starts_with('.')
            || !name
                .chars()
                .all(|c| c.is_ascii_alphanumeric() || ".-_".contains(c))
        {
            bail!("use letters, digits, dots and dashes for the template name");
        }
        let dir = paths.config.join("prompts");
        private_dir(&dir)?;
        let path = dir.join(format!("{name}.md"));
        let body = if text.is_empty() || text.ends_with('\n') {
            text.to_string()
        } else {
            format!("{text}\n")
        };
        write_private(&path, body.as_bytes())?;
        Ok(path)
    }
}

#[cfg(test)]
pub fn test_paths(dir: &Path) -> Paths {
    Paths {
        config: dir.join("c"),
        data: dir.join("d"),
        runtime: dir.join("r"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn layers_merge_and_typos_fail() {
        let dir = tempfile::tempdir().unwrap();
        let p = test_paths(dir.path());
        assert_eq!(Config::load(&p).unwrap().tools.max_rounds, 25);
        Config::set(
            &p,
            "config.toml",
            &["tools", "max_rounds"],
            Value::Integer(3),
        )
        .unwrap();
        Config::set(
            &p,
            "config.toml",
            &["tools", "permissions", "shell"],
            Value::String("deny".into()),
        )
        .unwrap();
        std::fs::write(
            p.config.join("config.toml"),
            format!(
                "# mine\n{}",
                std::fs::read_to_string(p.config.join("config.toml")).unwrap()
            ),
        )
        .unwrap();
        Config::set(
            &p,
            "config.toml",
            &["ui", "theme"],
            Value::String("ember".into()),
        )
        .unwrap();
        assert!(
            std::fs::read_to_string(p.config.join("config.toml"))
                .unwrap()
                .starts_with("# mine\n"),
            "comments survive"
        );
        let mut tpl = Config::template(EngineKind::Ninfer);
        tpl.insert("model".into(), Value::String("test.ninfer".into()));
        let measured = Value::try_from(Measured {
            prompt_tokens: 9,
            prefill_tps: 1.0,
            decode_tps: 2.5,
            vram_peak_mib: 3,
        })
        .unwrap();
        std::fs::create_dir_all(p.config.join("profiles")).unwrap();
        std::fs::write(p.config.join("profiles/test-model.toml"), tpl.to_string()).unwrap();
        Config::set(&p, "profiles/test-model.toml", &["measured"], measured).unwrap();
        assert_eq!(
            Config::profile(&p, "test-model")
                .unwrap()
                .measured
                .unwrap()
                .decode_tps,
            2.5
        );
        let c = Config::load(&p).unwrap();
        assert_eq!(
            (c.tools.max_rounds, c.permission("shell")),
            (3, Permission::Deny)
        );
        assert_eq!(c.permission("web_search"), Permission::Allow);
        assert_eq!(c.permission("never_heard_of_it"), Permission::Ask);
        std::fs::write(p.config.join("config.toml"), "[tools]\nmax_round = 3\n").unwrap();
        assert!(Config::load(&p).is_err());
    }

    #[test]
    fn profiles_load_and_override() {
        let dir = tempfile::tempdir().unwrap();
        let p = test_paths(dir.path());
        assert!(Config::profile_names(&p).is_empty());
        assert_eq!(Config::resolve_profile(&p, ""), "");
        std::fs::create_dir_all(p.config.join("profiles")).unwrap();
        std::fs::write(
            p.config.join("profiles/test-model.toml"),
            Config::template(EngineKind::Ninfer).to_string(),
        )
        .unwrap();
        assert_eq!(Config::profile_names(&p), ["test-model"]);
        assert_eq!(Config::resolve_profile(&p, ""), "test-model");
        assert_eq!(Config::resolve_profile(&p, "missing"), "test-model");
        Config::set(
            &p,
            "profiles/test-model.toml",
            &["ctx"],
            Value::Integer(131_072),
        )
        .unwrap();
        Config::set(
            &p,
            "profiles/test-model.toml",
            &["spec"],
            Value::String("mtp".into()),
        )
        .unwrap();
        let prof = Config::profile(&p, "test-model").unwrap();
        assert_eq!((prof.ctx, prof.spec.as_deref()), (131_072, Some("mtp")));
        Config::edit(&p, "profiles/test-model.toml", &[(&["spec"], None)]).unwrap();
        assert_eq!(Config::profile(&p, "test-model").unwrap().spec, None);
        for kind in EngineKind::ALL {
            let name = format!("new-{}", kind.name());
            std::fs::write(
                p.config.join(format!("profiles/{name}.toml")),
                Config::template(kind).to_string(),
            )
            .unwrap();
            assert_eq!(Config::profile(&p, &name).unwrap().engine, kind);
        }
        assert!(Config::load(&p).unwrap().find_model("").is_err());
        assert!(Config::profile(&p, "../x").is_err());
        assert!(Config::profile(&p, "nope").is_err());
    }

    #[test]
    fn write_private_leaves_neighbour_tmp_and_symlinks_alone() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().unwrap();
        let target = dir.path().join("data.csv");
        let neighbour = dir.path().join("data.csv.tmp");
        std::fs::write(&neighbour, "keep me").unwrap();
        write_private(&target, b"new").unwrap();
        assert_eq!(std::fs::read_to_string(&neighbour).unwrap(), "keep me");
        assert_eq!(std::fs::read_to_string(&target).unwrap(), "new");

        let outside = dir.path().join("outside");
        std::fs::write(&outside, "secret").unwrap();
        let target2 = dir.path().join("other");
        std::os::unix::fs::symlink(&outside, dir.path().join("other.tmp")).unwrap();
        write_private(&target2, b"safe").unwrap();
        assert_eq!(std::fs::read_to_string(&outside).unwrap(), "secret");
        assert_eq!(std::fs::read_to_string(&target2).unwrap(), "safe");
        assert_eq!(
            std::fs::metadata(&target2).unwrap().permissions().mode() & 0o777,
            0o600
        );
    }

    #[test]
    fn transparency_settings_validate() {
        let dir = tempfile::tempdir().unwrap();
        let p = test_paths(dir.path());
        Config::edit(
            &p,
            "config.toml",
            &[
                (
                    &["ui", "transparency"],
                    Some(Value::String("custom".into())),
                ),
                (
                    &["ui", "transparent_surfaces"],
                    Some(Value::Array(vec!["canvas".into(), "sidebar".into()])),
                ),
                (&["ui", "surface_opacity"], Some(Value::Float(0.65))),
            ],
        )
        .unwrap();
        let cfg = Config::load(&p).unwrap();
        assert_eq!(cfg.ui.transparency, "custom");
        assert_eq!(cfg.ui.transparent_surfaces, ["canvas", "sidebar"]);
        assert_eq!(cfg.ui.surface_opacity, 0.65);

        Config::set(
            &p,
            "config.toml",
            &["ui", "transparency"],
            Value::String("glass".into()),
        )
        .unwrap();
        assert!(Config::load(&p).is_err());
        Config::set(
            &p,
            "config.toml",
            &["ui", "transparency"],
            Value::String("custom".into()),
        )
        .unwrap();
        Config::set(
            &p,
            "config.toml",
            &["ui", "transparent_surfaces"],
            Value::Array(vec!["bogus".into()]),
        )
        .unwrap();
        assert!(Config::load(&p).is_err());
        Config::set(
            &p,
            "config.toml",
            &["ui", "transparent_surfaces"],
            Value::Array(vec!["canvas".into()]),
        )
        .unwrap();
        Config::set(
            &p,
            "config.toml",
            &["ui", "surface_opacity"],
            Value::Float(1.5),
        )
        .unwrap();
        assert!(Config::load(&p).is_err());
        Config::set(
            &p,
            "config.toml",
            &["ui", "surface_opacity"],
            Value::Float(-0.1),
        )
        .unwrap();
        assert!(Config::load(&p).is_err());
    }

    #[test]
    fn prompt_presets_save_list_read_and_reject_traversal() {
        let dir = tempfile::tempdir().unwrap();
        let p = test_paths(dir.path());
        assert!(Config::prompt_presets(&p).is_empty());
        let saved = Config::save_preset(&p, "reviewer", "Be terse.").unwrap();
        assert!(saved.ends_with("prompts/reviewer.md"));
        assert_eq!(Config::read_preset(&p, "reviewer").unwrap(), "Be terse.\n");
        std::fs::write(p.config.join("prompts/alpha.txt"), "Alpha").unwrap();
        let names: Vec<String> = Config::prompt_presets(&p)
            .into_iter()
            .map(|(n, _)| n)
            .collect();
        assert_eq!(names, ["alpha", "reviewer"]);
        assert_eq!(Config::read_preset(&p, "alpha").unwrap(), "Alpha");
        for bad in ["", "../x", "a/b", ".hidden", "a\\b"] {
            assert!(Config::read_preset(&p, bad).is_err(), "read {bad:?}");
            assert!(Config::save_preset(&p, bad, "x").is_err(), "save {bad:?}");
        }
    }

    #[test]
    fn personalities_save_and_change_verbosity() {
        let dir = tempfile::tempdir().unwrap();
        let p = test_paths(dir.path());
        assert!(Config::personality(&p, "pirate").is_err());
        let file = Config::personality_file("pirate").unwrap();
        let text = "Salty \"captain\".\nCalls you matey.";
        Config::set(&p, &file, &["prompt"], Value::String(text.into())).unwrap();
        assert_eq!(
            Config::personality(&p, "pirate").unwrap(),
            Personality {
                verbosity: Verbosity::Medium,
                prompt: text.into(),
                ..Default::default()
            }
        );
        Config::set(&p, &file, &["verbosity"], Value::String("high".into())).unwrap();
        assert_eq!(
            Config::personality(&p, "pirate").unwrap(),
            Personality {
                verbosity: Verbosity::High,
                prompt: text.into(),
                ..Default::default()
            }
        );
        assert_eq!(Config::personality_names(&p), ["pirate"]);
        for bad in ["", "../x", "a b", ".hidden", "off", "new"] {
            assert!(Config::personality_file(bad).is_err(), "{bad:?}");
        }
    }

    #[test]
    fn rea_settings_default_and_validate() {
        let dir = tempfile::tempdir().unwrap();
        let p = test_paths(dir.path());
        let cfg = Config::load(&p).unwrap();
        assert!(!cfg.rea.enabled);
        assert_eq!(cfg.rea.permission, Permission::Ask);
        assert_eq!(cfg.rea.catalog, "hot-cold");
        assert_eq!(cfg.rea.pack, "all");
        assert_eq!(cfg.rea.timeout_seconds, 450);
        assert_eq!(cfg.rea.startup_timeout_seconds, 30);

        Config::set(
            &p,
            "config.toml",
            &["rea", "catalog"],
            Value::String("bogus".into()),
        )
        .unwrap();
        assert!(Config::load(&p).is_err());
        Config::set(
            &p,
            "config.toml",
            &["rea", "catalog"],
            Value::String("full".into()),
        )
        .unwrap();
        Config::set(
            &p,
            "config.toml",
            &["rea", "pack"],
            Value::String("bogus".into()),
        )
        .unwrap();
        assert!(Config::load(&p).is_err());
        Config::set(
            &p,
            "config.toml",
            &["rea", "pack"],
            Value::String("native".into()),
        )
        .unwrap();
        Config::set(
            &p,
            "config.toml",
            &["rea", "timeout_seconds"],
            Value::Integer(0),
        )
        .unwrap();
        assert!(Config::load(&p).is_err());
        Config::set(
            &p,
            "config.toml",
            &["rea", "timeout_seconds"],
            Value::Integer(300),
        )
        .unwrap();
        Config::set(
            &p,
            "config.toml",
            &["rea", "startup_timeout_seconds"],
            Value::Integer(601),
        )
        .unwrap();
        assert!(Config::load(&p).is_err());
        Config::set(
            &p,
            "config.toml",
            &["rea", "startup_timeout_seconds"],
            Value::Integer(45),
        )
        .unwrap();
        let cfg = Config::load(&p).unwrap();
        assert_eq!(
            (
                cfg.rea.catalog.as_str(),
                cfg.rea.pack.as_str(),
                cfg.rea.timeout_seconds,
                cfg.rea.startup_timeout_seconds
            ),
            ("full", "native", 300, 45)
        );
    }
}
