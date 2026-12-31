//! Built-in tools. The model has no refusals, so every safeguard is here: permissions, roots and a sandbox.
use crate::config::{Config, Mode, Permission, Scope, expand, write_private};
use crate::context::{CUT, clip};
use crate::engine::Group;
use crate::mcp::Mcp;
use crate::media;
use crate::skills::Skill;
use crate::store::{Part, Store};
use crate::web;
use anyhow::{Context, Result, anyhow, bail};
use serde_json::{Value, json};
use std::path::{Component, Path, PathBuf};
use std::process::Stdio;
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tokio::io::AsyncReadExt;

const PAGE: usize = 12_000;
const MAX_OUTPUT: u64 = 4 << 20;

#[derive(Clone)]
pub struct Ctx {
    pub cfg: Arc<Config>,
    pub runtime: PathBuf,
    pub store: Arc<Mutex<Store>>,
    pub session: String,
    pub mcp: Arc<Mcp>,
    pub skills: Arc<Vec<Skill>>,
    pub budget_px: u32,
    pub vision: bool,
    pub max_frames: usize,
    pub scope: Scope,
}

#[derive(Debug)]
pub struct Output {
    pub text: String,
    pub ok: bool,
    pub handle: Option<String>,
    pub images: Vec<Part>,
}

fn spec(name: &str, description: &str, required: &[&str], properties: Value) -> Value {
    json!({"type": "function", "function": {"name": name, "description": description,
        "parameters": {"type": "object", "properties": properties, "required": required}}})
}

/// Tool definitions for the engine, without the ones the user denied.
pub fn specs(cfg: &Config, vision: bool, mcp: &Mcp, skills: &[Skill], mode: Mode) -> Vec<Value> {
    let s = |d: &str| json!({"type": "string", "description": d});
    let n = |d: &str| json!({"type": "integer", "description": d});
    let mut all = vec![
        spec("web_search", "Search the web. Returns titles, URLs and snippets.", &["query"], json!({"query": s("Search terms"), "page": n("Result page, from 1")})),
        spec("web_fetch", "Read one web page as markdown.", &["url"], json!({"url": s("Full http(s) URL")})),
        spec("web_map", "List the URLs of a website.", &["url"], json!({"url": s("Site URL"), "limit": n("At most 500")})),
        spec("web_crawl", "Read several linked pages of a website.", &["url"], json!({"url": s("Start URL"), "limit": n("Pages, at most 25"), "depth": n("Link depth, at most 3")})),
        spec("read_file", "Read a text file with line numbers.", &["path"], json!({"path": s("File path"), "offset": n("First line, from 1"), "limit": n("Lines, default 400")})),
        spec("list_dir", "List a directory.", &["path"], json!({"path": s("Directory path")})),
        spec("grep", "Search file contents with a regular expression.", &["pattern", "path"], json!({"pattern": s("Regular expression"), "path": s("File or directory")})),
        spec("write_file", "Create or replace a file.", &["path", "content"], json!({"path": s("File path"), "content": s("The complete new content"), "append": {"type": "boolean", "description": "Add to the end instead"}})),
        spec("edit_file", "Replace text that occurs exactly once in a file.", &["path", "old_string", "new_string"], json!({"path": s("File path"), "old_string": s("Exact text to replace"), "new_string": s("New text")})),
        match mode {
            Mode::Yeet => spec("shell", "Run a bash command directly on the user's computer, as the user.", &["command"], json!({"command": s("Bash command"), "cwd": s("Working directory"), "timeout": n("Seconds")})),
            _ => spec("shell", if mode == Mode::Plan { "Run a bash command that only looks: every folder is read-only." } else { "Run a bash command in a sandbox that sees only the open folders. No network unless you ask for it." }, &["command"], json!({"command": s("Bash command"), "cwd": s("Working directory"),
                "folders": {"type": "array", "items": {"type": "string"}, "description": "Other folders the command needs; the user is asked to open them"},
                "network": {"type": "boolean", "description": "Needs internet access"}, "timeout": n("Seconds")})),
        },
        spec("pdf_pages", "Read pages of a PDF.", &["path"], json!({"path": s("PDF path"), "pages": s("For example 1-5,9")})),
        spec("session_search", "Search the user's past chats.", &["query"], json!({"query": s("Words to find")})),
        spec("notes", "Your scratchpad for this chat. It survives when older messages are summarised. Leave content out to read it.", &[], json!({"content": s("Replaces the whole scratchpad")})),
        spec("read_result", "Read more of a long or removed tool result.", &["handle"], json!({"handle": s("Handle from the result"), "offset": n("Character offset")})),
    ];
    if vision {
        all.push(spec("video_frames", "Look at frames of a video file.", &["path"], json!({"path": s("Video path"), "start": n("From second"), "end": n("To second")})));
    }
    if !skills.is_empty() {
        let names: Vec<&str> = skills.iter().map(|s| s.name.as_str()).collect();
        let list: String = skills.iter().map(|s| format!("\n- {}: {}", s.name, s.about)).collect();
        all.push(spec("skill", &format!("Load instructions for a special kind of task. If the task fits one of these, load it before you start:{list}"), &["name"],
            json!({"name": {"type": "string", "enum": names}, "file": s("A file the skill's instructions mention, relative to its folder. Leave it out for the instructions")})));
    }
    all.extend(mcp.tools());
    all.retain(|t| permission(cfg, mode, t["function"]["name"].as_str().unwrap_or(""), &Value::Null) != Permission::Deny);
    all
}

pub fn permission(cfg: &Config, mode: Mode, tool: &str, args: &Value) -> Permission {
    let set = match tool.split_once("__") {
        Some((server, _)) if cfg.mcp.contains_key(server) => {
            cfg.tools.permissions.get(tool).copied().unwrap_or(cfg.mcp[server].permission)
        }
        Some(("rea", _)) if cfg.rea.enabled => cfg.tools.permissions.get(tool).copied().unwrap_or_else(|| {
            if tool == "rea__discover_tools" && cfg.rea.permission != Permission::Deny {
                Permission::Allow
            } else {
                cfg.rea.permission
            }
        }),
        _ => cfg.permission(tool),
    };
    match (mode, tool) {
        _ if set == Permission::Deny => Permission::Deny,
        (Mode::Yeet, _) => Permission::Allow,
        (Mode::Plan, "write_file" | "edit_file") => Permission::Deny,
        // Read-only and offline, a command can do no more than read_file and grep.
        (Mode::Plan, "shell") if args["network"] != json!(true) => Permission::Allow,
        // Loading schemas is read-only catalog discovery.
        (Mode::Plan, "rea__discover_tools") => Permission::Allow,
        // What an MCP tool changes is unknown.
        (Mode::Plan, _) if tool.contains("__") => Permission::Ask,
        _ => set,
    }
}

/// The settings with the folders that are open for one request: the window's own folder, the configured ones and
/// those the user opened for this chat. Relative paths start at the first.
pub fn scoped(cfg: &Config, scope: &Scope, opened: &[PathBuf]) -> Config {
    let mut cfg = cfg.clone();
    let home = expand("~").canonicalize().unwrap_or_default();
    let cwd = scope.cwd.as_ref().and_then(|d| d.canonicalize().ok()).filter(|d| d.is_dir());
    let text = |p: &Path| p.display().to_string();
    if scope.mode == Mode::Yeet {
        cfg.tools.roots = vec![text(&cwd.unwrap_or(home)), "/".into()];
        cfg.tools.deny.clear();
        return cfg;
    }
    // Starting Lostra in the home folder, or above it, must not open all of it.
    if let Some(dir) = cwd.filter(|d| !home.starts_with(d) && !denied(&cfg, d)) {
        cfg.tools.roots.insert(0, text(&dir));
    }
    cfg.tools.roots.extend(opened.iter().map(|p| text(p)));
    cfg
}

/// What a call needs that is not open yet, as folders the user can be asked for. Empty if the call can run as it is,
/// or if asking would not help.
pub fn outside(cfg: &Config, tool: &str, args: &Value) -> Vec<PathBuf> {
    let path = |name: &str| args[name].as_str().into_iter();
    let asked: Vec<&str> = match tool {
        "read_file" | "write_file" | "edit_file" | "pdf_pages" | "video_frames" | "list_dir" | "grep" => path("path").collect(),
        "shell" => path("cwd").chain(args["folders"].as_array().into_iter().flatten().filter_map(Value::as_str)).collect(),
        _ => vec![],
    };
    let home = expand("~").canonicalize().unwrap_or_default();
    let open = roots(cfg);
    let mut found = Vec::new();
    for real in asked.into_iter().filter_map(|p| locate(cfg, p).ok()) {
        if denied(cfg, &real) || open.iter().any(|r| real.starts_with(r)) {
            continue;
        }
        // Open the folder around a file, so its neighbours do not need another question, but never all of home.
        let folder = if real.is_dir() { real } else { real.parent().filter(|p| p.is_dir() && !home.starts_with(p)).unwrap_or(&real).to_path_buf() };
        if !found.contains(&folder) {
            found.push(folder);
        }
    }
    found
}

fn glob(pattern: &str, name: &str) -> bool {
    match pattern.split_once('*') {
        None => pattern == name,
        Some((head, rest)) => name.strip_prefix(head).is_some_and(|tail| {
            (0..=tail.len()).filter(|i| tail.is_char_boundary(*i)).any(|i| glob(rest, &tail[i..]))
        }),
    }
}

fn roots(cfg: &Config) -> Vec<PathBuf> {
    cfg.tools.roots.iter().map(|r| expand(r)).map(|r| r.canonicalize().unwrap_or(r)).collect()
}

fn denied(cfg: &Config, path: &Path) -> bool {
    path.components().any(|c| matches!(c, Component::Normal(n) if cfg.tools.deny.iter().any(|d| glob(d, &n.to_string_lossy()))))
}

/// The folder relative paths start from.
fn start(cfg: &Config) -> Result<PathBuf> {
    roots(cfg).into_iter().find(|r| r.is_dir()).context("no folder is open; set tools.roots or use /allow")
}

/// The real path behind what the model asked for, with symlinks resolved. It may not exist yet.
fn locate(cfg: &Config, path: &str) -> Result<PathBuf> {
    let asked = expand(path);
    let asked = if asked.is_absolute() { asked } else { start(cfg)?.join(asked) };
    let mut existing = asked.as_path();
    let mut missing = Vec::new();
    let real = loop {
        match existing.canonicalize() {
            Ok(real) => break real,
            Err(_) => {
                // A dangling symlink or a ".." after a missing folder must not slip past the check.
                if existing.is_symlink() {
                    bail!("{path} is a broken link");
                }
                missing.push(existing.file_name().with_context(|| format!("bad path {path}"))?.to_os_string());
                existing = existing.parent().with_context(|| format!("bad path {path}"))?;
            }
        }
    };
    Ok(missing.iter().rev().fold(real, |p, name| p.join(name)))
}

/// Like `locate`, but only for paths inside an open folder.
pub fn resolve(cfg: &Config, path: &str) -> Result<PathBuf> {
    let real = locate(cfg, path)?;
    if !roots(cfg).iter().any(|r| real.starts_with(r)) {
        bail!("{path} is outside the open folders ({})", cfg.tools.roots.join(", "));
    }
    if denied(cfg, &real) {
        bail!("{path} is blocked by tools.deny");
    }
    Ok(real)
}

fn arg<'a>(args: &'a Value, name: &str) -> Result<&'a str> {
    args[name].as_str().with_context(|| format!("missing argument {name:?}"))
}

pub fn target_path(cfg: &Config, _name: &str, args: &Value) -> Result<PathBuf> {
    resolve(cfg, arg(args, "path")?)
}

fn refuse_stub(text: &str) -> Result<()> {
    if text.contains(CUT) {
        bail!("that text contains a \"{CUT}\" placeholder, which stands for content Lostra removed from your view. Read the original again and use the real text.");
    }
    Ok(())
}

fn read_text(path: &Path) -> Result<String> {
    let meta = std::fs::metadata(path)?;
    if !meta.is_file() {
        bail!("not a regular file");
    }
    if meta.len() > MAX_OUTPUT {
        bail!("the file is larger than 4 MiB; use grep or shell");
    }
    String::from_utf8(std::fs::read(path)?).map_err(|_| anyhow!("not a text file"))
}

/// The new content of a write or edit, worked out before asking the user, so they approve exactly what is written.
fn new_content(cfg: &Config, name: &str, args: &Value) -> Result<(PathBuf, String, String)> {
    let path = resolve(cfg, arg(args, "path")?)?;
    let old = if path.exists() { read_text(&path)? } else { String::new() };
    let new = if name == "write_file" {
        let content = arg(args, "content")?;
        refuse_stub(content)?;
        if args["append"] == json!(true) { format!("{old}{content}") } else { content.to_string() }
    } else {
        let (from, to) = (arg(args, "old_string")?, arg(args, "new_string")?);
        refuse_stub(to)?;
        match old.matches(from).count() {
            _ if from.is_empty() => bail!("old_string is empty"),
            0 => bail!("old_string was not found; read the file again"),
            1 => old.replacen(from, to, 1),
            n => bail!("old_string occurs {n} times; include more surrounding text"),
        }
    };
    Ok((path, old, new))
}

/// The changed lines with three lines of context. One hunk, from the first to the last difference.
pub fn diff(old: &str, new: &str) -> String {
    let (a, b): (Vec<&str>, Vec<&str>) = (old.lines().collect(), new.lines().collect());
    let head = a.iter().zip(&b).take_while(|(x, y)| x == y).count();
    let tail = a[head..].iter().rev().zip(b[head..].iter().rev()).take_while(|(x, y)| x == y).count();
    let mut out = format!("@@ line {} @@\n", head + 1);
    let mut push = |sign: &str, lines: &[&str]| lines.iter().for_each(|l| out.push_str(&format!("{sign}{l}\n")));
    push(" ", &a[head.saturating_sub(3)..head]);
    push("-", &a[head..a.len() - tail]);
    push("+", &b[head..b.len() - tail]);
    push(" ", &a[a.len() - tail..(a.len() - tail + 3).min(a.len())]);
    out
}

/// What the approval card shows. An error here goes straight back to the model without asking.
pub fn preview(cfg: &Config, name: &str, args: &Value) -> Result<String> {
    Ok(match name {
        "write_file" | "edit_file" => {
            let (path, old, new) = new_content(cfg, name, args)?;
            format!("{}\n{}", path.display(), diff(&old, &new))
        }
        "shell" => {
            let net = if args["network"] == json!(true) { "\n(with internet access)" } else { "" };
            let cwd = args["cwd"].as_str().map_or(String::new(), |d| format!("\n(in {d})"));
            format!("{}{cwd}{net}", arg(args, "command")?)
        }
        _ => serde_json::to_string_pretty(args)?,
    })
}

fn grep(cfg: &Config, pattern: &str, root: &Path) -> Result<String> {
    let re = regex::Regex::new(pattern).context("bad regular expression")?;
    let mut out = String::new();
    let (mut stack, mut files, mut hits) = (vec![root.to_path_buf()], 0, 0);
    while let Some(path) = stack.pop() {
        let Ok(meta) = path.symlink_metadata() else { continue };
        if denied(cfg, &path) {
            continue;
        }
        if meta.is_dir() {
            let name = media::file_name(&path);
            if path != root && [".git", "node_modules", "target", ".venv", "__pycache__"].contains(&name.as_str()) {
                continue;
            }
            let mut entries: Vec<_> = std::fs::read_dir(&path).into_iter().flatten().flatten().map(|e| e.path()).collect();
            entries.sort_unstable_by(|a, b| b.cmp(a));
            stack.extend(entries);
        } else if meta.is_file() && meta.len() < 2 << 20 {
            files += 1;
            if files > 50_000 {
                out.push_str("[stopped after 50000 files]\n");
                break;
            }
            let Ok(text) = std::fs::read_to_string(&path) else { continue };
            for (i, line) in text.lines().enumerate().filter(|(_, l)| re.is_match(l)) {
                out.push_str(&format!("{}:{}: {}\n", path.display(), i + 1, clip(line, 300)));
                hits += 1;
                if hits == 200 {
                    return Ok(out + "[stopped after 200 matches]\n");
                }
            }
        }
    }
    Ok(if out.is_empty() { "No matches.".into() } else { out })
}

/// The sandbox: the system read-only, the open folders, and nothing else.
fn bwrap(cfg: &Config, args: &Value, plan: bool) -> tokio::process::Command {
    let roots = roots(cfg);
    let mut bwrap = tokio::process::Command::new("bwrap");
    bwrap.args(["--unshare-all", "--die-with-parent", "--new-session", "--clearenv"]);
    bwrap.args(["--setenv", "PATH", "/usr/local/bin:/usr/bin", "--setenv", "HOME", "/tmp", "--setenv", "LANG", "C.UTF-8", "--setenv", "TERM", "dumb"]);
    bwrap.args(["--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin", "--symlink", "usr/bin", "/sbin"]);
    bwrap.args(["--symlink", "usr/lib", "/lib", "--symlink", "usr/lib", "/lib64", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp"]);
    for file in ["/etc/ld.so.cache", "/etc/passwd", "/etc/group", "/etc/ssl", "/etc/ca-certificates", "/etc/localtime"] {
        bwrap.args(["--ro-bind-try", file, file]);
    }
    if args["network"] == json!(true) {
        bwrap.args(["--share-net", "--ro-bind-try", "/etc/resolv.conf", "/etc/resolv.conf", "--ro-bind-try", "/etc/hosts", "/etc/hosts"]);
    }
    for root in &roots {
        bwrap.arg(if plan { "--ro-bind-try" } else { "--bind-try" }).arg(root).arg(root);
    }
    // Hide blocked files the sandbox would otherwise expose through a root.
    for path in blocked_files(cfg, &roots) {
        if path.is_dir() {
            bwrap.arg("--tmpfs").arg(path);
        } else {
            bwrap.arg("--ro-bind").arg("/dev/null").arg(path);
        }
    }
    bwrap
}

async fn shell(ctx: &Ctx, args: &Value) -> Result<(String, bool)> {
    let cfg = &*ctx.cfg;
    let command = arg(args, "command")?;
    refuse_stub(command)?;
    let cwd = args["cwd"].as_str().map_or_else(|| start(cfg), |dir| resolve(cfg, dir))?;
    let mut shell = if ctx.scope.mode == Mode::Yeet {
        let mut bash = tokio::process::Command::new("bash");
        bash.current_dir(&cwd);
        if let Some(path) = &ctx.scope.path {
            bash.env("PATH", path);
        }
        bash
    } else {
        let mut bwrap = bwrap(cfg, args, ctx.scope.mode == Mode::Plan);
        bwrap.arg("--chdir").arg(&cwd).arg("bash");
        bwrap
    };
    // lostrad's own umask is 077; files made here should look like the user made them.
    shell.arg("-c").arg(format!("umask 022; exec 2>&1\n{command}"));
    let mut child = shell
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true)
        .process_group(0)
        .spawn()
        .context(if ctx.scope.mode == Mode::Yeet { "bash did not start" } else { "bubblewrap is not installed" })?;
    let group = Group::of(&child);
    let mut stdout = child.stdout.take().context("no stdout")?.take(MAX_OUTPUT);
    let mut stderr = child.stderr.take().context("no stderr")?.take(MAX_OUTPUT);
    let limit = args["timeout"].as_u64().unwrap_or(cfg.tools.timeout_seconds).clamp(1, 3600);
    let (mut out, mut err) = (Vec::new(), Vec::new());
    let finished = tokio::time::timeout(Duration::from_secs(limit), async {
        let (a, b) = tokio::join!(stdout.read_to_end(&mut out), stderr.read_to_end(&mut err));
        a.and(b)?;
        if out.len() as u64 >= MAX_OUTPUT {
            let _ = child.start_kill();
        }
        child.wait().await
    })
    .await;
    let mut text = format!("{}{}", String::from_utf8_lossy(&out), String::from_utf8_lossy(&err));
    match finished {
        Ok(status) => {
            let status = status?;
            group.forget();
            if !status.success() {
                text.push_str(&format!("\n[{status}]"));
            }
            Ok((if text.is_empty() { "[no output]".into() } else { text }, status.success()))
        }
        Err(_) => Ok((format!("{text}\n[stopped after {limit} s]"), false)),
    }
}

/// Files and folders inside the roots that match tools.deny.
// shortcut: looks 6 levels deep and at 20000 folders, deepen it if secrets live further down.
fn blocked_files(cfg: &Config, roots: &[PathBuf]) -> Vec<PathBuf> {
    let mut found = Vec::new();
    let mut stack: Vec<(PathBuf, u8)> = roots.iter().map(|r| (r.clone(), 0)).collect();
    let mut seen = 0;
    while let Some((dir, depth)) = stack.pop() {
        seen += 1;
        if seen > 20_000 {
            break;
        }
        for entry in std::fs::read_dir(&dir).into_iter().flatten().flatten() {
            let name = entry.file_name().to_string_lossy().into_owned();
            let Ok(kind) = entry.file_type() else { continue };
            if cfg.tools.deny.iter().any(|d| glob(d, &name)) && !kind.is_symlink() {
                found.push(entry.path());
            } else if kind.is_dir() && depth < 6 && !["node_modules", "target", ".git"].contains(&name.as_str()) {
                stack.push((entry.path(), depth + 1));
            }
        }
    }
    found
}

async fn media_parts(ctx: &Ctx, name: &str, args: &Value) -> Result<Vec<Part>> {
    let path = resolve(&ctx.cfg, arg(args, "path")?)?;
    let target = media::Target {
        cfg: &ctx.cfg,
        runtime: &ctx.runtime,
        store: &ctx.store,
        session: &ctx.session,
        budget_px: ctx.budget_px,
        vision: ctx.vision,
        max_frames: ctx.max_frames,
    };
    if name == "pdf_pages" {
        return media::pdf_parts(&target, &path, args["pages"].as_str().unwrap_or("1-10")).await;
    }
    let range = (args["start"].is_number() || args["end"].is_number())
        .then(|| (args["start"].as_f64().unwrap_or(0.0), args["end"].as_f64().unwrap_or(f64::MAX)));
    media::video_parts(&target, &path, range).await
}

fn file_tool(ctx: &Ctx, name: &str, args: &Value) -> Result<String> {
    let cfg = &ctx.cfg;
    match name {
        "read_file" => {
            let text = read_text(&resolve(cfg, arg(args, "path")?)?)?;
            let from = args["offset"].as_u64().unwrap_or(1).max(1) as usize;
            let limit = args["limit"].as_u64().unwrap_or(400) as usize;
            let total = text.lines().count();
            let mut out: String = text.lines().enumerate().skip(from - 1).take(limit).map(|(i, l)| format!("{:>5} {l}\n", i + 1)).collect();
            if from.saturating_sub(1).saturating_add(limit) < total {
                out.push_str(&format!("[{total} lines in total; continue with offset={}]", from.saturating_add(limit)));
            }
            Ok(if out.is_empty() { format!("[nothing at line {from}; the file has {total} lines]") } else { out })
        }
        "list_dir" => {
            let dir = resolve(cfg, arg(args, "path")?)?;
            let mut rows: Vec<String> = std::fs::read_dir(&dir)?
                .flatten()
                .filter_map(|e| {
                    let path = e.path();
                    if denied(cfg, &path) {
                        return None;
                    }
                    let meta = std::fs::symlink_metadata(&path).ok()?;
                    let name = e.file_name().to_string_lossy().into_owned();
                    Some(if meta.is_symlink() {
                        format!("{name}@")
                    } else if meta.is_dir() {
                        format!("{name}/")
                    } else {
                        format!("{name}  {} bytes", meta.len())
                    })
                })
                .collect();
            rows.sort();
            let extra = rows.len().saturating_sub(500);
            rows.truncate(500);
            Ok(format!("{}\n{}{}", dir.display(), rows.join("\n"), if extra > 0 { format!("\n[{extra} more]") } else { String::new() }))
        }
        "grep" => grep(cfg, arg(args, "pattern")?, &resolve(cfg, arg(args, "path")?)?),
        "write_file" | "edit_file" => {
            let (path, old, new) = new_content(cfg, name, args)?;
            std::fs::create_dir_all(path.parent().context("no parent folder")?)?;
            // Written beside the old file and swapped in, so a full disk cannot leave it half written.
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&path).map_or(std::fs::Permissions::from_mode(0o644), |m| m.permissions());
            write_private(&path, new.as_bytes())?;
            std::fs::set_permissions(&path, mode)?;
            Ok(format!("Wrote {} ({} lines).\n{}", path.display(), new.lines().count(), clip(&diff(&old, &new), 1500)))
        }
        "skill" => {
            let name = arg(args, "name")?;
            let skill = ctx.skills.iter().find(|s| s.name == name).with_context(|| format!("there is no skill named {name:?}"))?;
            let Some(file) = args["file"].as_str().filter(|f| !f.is_empty()) else { return skill.text() };
            let real = skill.dir.join(file).canonicalize().with_context(|| format!("the skill {name} has no file {file}"))?;
            if !real.starts_with(&skill.dir) || !real.is_file() || denied(cfg, &real) {
                bail!("{file} is not a readable file of the skill {name}");
            }
            read_text(&real)
        }
        "session_search" => {
            let hits = ctx.store.lock().unwrap().search(arg(args, "query")?, None, 12)?;
            let rows: Vec<String> = hits.iter().map(|h| format!("[{}] {}", h.title, h.snippet)).collect();
            Ok(if rows.is_empty() { "No matches.".into() } else { rows.join("\n") })
        }
        "notes" => {
            let store = ctx.store.lock().unwrap();
            match args["content"].as_str() {
                Some(text) => {
                    refuse_stub(text)?;
                    let text = clip(text, 12_000);
                    store.update_session(&ctx.session, |s| s.notes = text)?;
                    Ok("Saved.".into())
                }
                None => Ok(Some(store.session(&ctx.session)?.notes).filter(|n| !n.is_empty()).unwrap_or("The scratchpad is empty.".into())),
            }
        }
        "read_result" => {
            let handle = arg(args, "handle")?;
            let store = ctx.store.lock().unwrap();
            let text = if store.blob_in_session(handle, &ctx.session)? {
                String::from_utf8_lossy(&store.blob(handle)?).into_owned()
            } else {
                store.message(handle).ok().filter(|m| m.session == ctx.session).context("unknown handle")?.text()
            };
            let offset = args["offset"].as_u64().unwrap_or(0) as usize;
            let page: String = text.chars().skip(offset).take(PAGE).collect();
            let total = text.chars().count();
            let next = offset.saturating_add(PAGE);
            let more = if next < total { format!("\n[continue with offset={next}]") } else { String::new() };
            Ok(format!("{page}{more}\n[{total} characters in total]"))
        }
        _ => bail!("there is no tool named {name:?}"),
    }
}

async fn dispatch(ctx: &Ctx, name: &str, args: &Value) -> Result<(String, bool, Vec<Part>)> {
    let text = match name {
        "web_search" => web::search(&ctx.cfg, arg(args, "query")?, args["page"].as_u64().unwrap_or(1)).await?,
        "web_fetch" => web::fetch(&ctx.cfg, arg(args, "url")?).await?,
        "web_map" => web::map(&ctx.cfg, arg(args, "url")?, args["limit"].as_u64().unwrap_or(100)).await?,
        "web_crawl" => web::crawl(&ctx.cfg, arg(args, "url")?, args["limit"].as_u64().unwrap_or(10), args["depth"].as_u64().unwrap_or(2)).await?,
        "shell" => {
            let (text, ok) = shell(ctx, args).await?;
            return Ok((text, ok, vec![]));
        }
        "video_frames" | "pdf_pages" => {
            let mut text = String::new();
            let mut images = Vec::new();
            for part in media_parts(ctx, name, args).await? {
                match part {
                    Part::Image { .. } => images.push(part),
                    Part::Text { text: t } => text.push_str(&format!("{t}\n")),
                    Part::Document { name, text: t } => text.push_str(&format!("## {name}\n{t}\n")),
                    _ => {}
                }
            }
            return Ok((text, true, images));
        }
        _ if name.contains("__") => ctx.mcp.call(name, args).await?,
        _ => {
            let (ctx, name, args) = (ctx.clone(), name.to_string(), args.clone());
            return tokio::task::spawn_blocking(move || Ok((file_tool(&ctx, &name, &args)?, true, vec![]))).await?;
        }
    };
    Ok((text, true, vec![]))
}

/// Run one approved call. Errors become text for the model; a long result goes to a blob with a handle.
pub async fn run(ctx: &Ctx, name: &str, args: &Value) -> Output {
    let limit = Duration::from_secs(if name == "shell" {
        3700
    } else if let Some(secs) = ctx.mcp.timeout_seconds(name) {
        secs.max(1)
    } else {
        ctx.cfg.tools.timeout_seconds.max(1)
    });
    let (text, ok, images) = match tokio::time::timeout(limit, dispatch(ctx, name, args)).await {
        Ok(Ok(out)) => out,
        Ok(Err(e)) => (format!("Error: {e:#}"), false, vec![]),
        Err(_) => (format!("Error: {name} took longer than {} s", limit.as_secs()), false, vec![]),
    };
    let total = text.chars().count();
    if total <= PAGE * 4 / 3 || name == "read_result" {
        return Output { text, ok, handle: None, images };
    }
    let head: String = text.chars().take(PAGE).collect();
    match ctx.store.lock().unwrap().put_blob(&ctx.session, "result", name, text.as_bytes()) {
        Ok(handle) => {
            let more = format!("\n[{total} characters in total; read_result handle={handle:?} offset={PAGE} shows more]");
            Output { text: head + &more, ok, handle: Some(handle), images }
        }
        Err(e) => Output { text: format!("{head}\n[the rest was lost: {e:#}]"), ok, handle: None, images },
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::test_paths;
    use crate::vault::Key;

    fn ctx(dir: &Path) -> Ctx {
        let p = test_paths(dir);
        let root = dir.join("root");
        std::fs::create_dir_all(&root).unwrap();
        std::fs::create_dir_all(&p.config).unwrap();
        std::fs::write(p.config.join("config.toml"), format!("[tools]\nroots = [{root:?}]\n")).unwrap();
        let store = Store::open(&p.data, &Key::random()).unwrap();
        let session = store.create_session("p", "high", true).unwrap().id;
        Ctx {
            cfg: Arc::new(Config::load(&p).unwrap()),
            runtime: p.runtime,
            store: Arc::new(Mutex::new(store)),
            session,
            mcp: Arc::default(),
            skills: Arc::default(),
            budget_px: 1_000_000,
            vision: true,
            max_frames: 8,
            scope: Scope::default(),
        }
    }

    #[test]
    fn paths_stay_inside_roots() {
        let dir = tempfile::tempdir().unwrap();
        let c = ctx(dir.path());
        let root = dir.path().join("root");
        std::fs::write(dir.path().join("outside"), "x").unwrap();
        std::os::unix::fs::symlink(dir.path(), root.join("link")).unwrap();
        std::os::unix::fs::symlink("/nonexistent/x", root.join("dangling")).unwrap();
        std::fs::write(root.join(".env"), "KEY=1").unwrap();
        for bad in ["/etc/passwd", "../outside", "link/outside", "new/../../outside", "dangling", ".env", "sub/id_rsa.pub", "a/.ssh/x"] {
            assert!(resolve(&c.cfg, bad).is_err(), "{bad} must be refused");
        }
        assert_eq!(resolve(&c.cfg, "new/file.txt").unwrap(), root.canonicalize().unwrap().join("new/file.txt"));
    }

    #[test]
    fn folders_open_by_window_and_by_asking() {
        let dir = tempfile::tempdir().unwrap();
        let c = ctx(dir.path());
        let base = dir.path().canonicalize().unwrap();
        std::fs::create_dir_all(base.join("work/sub")).unwrap();
        std::fs::write(base.join("work/f.txt"), "x").unwrap();
        let scope = |mode, cwd: &Path| Scope { mode, cwd: Some(cwd.into()), path: None };

        let here = scoped(&c.cfg, &scope(Mode::Default, &base.join("work")), &[]);
        assert_eq!(resolve(&here, "f.txt").unwrap(), base.join("work/f.txt"), "relative paths start in the window's folder");
        assert!(resolve(&here, "/etc/hostname").is_err());
        let home = expand("~").canonicalize().unwrap();
        for wide in [home.as_path(), Path::new("/")] {
            assert_eq!(scoped(&c.cfg, &scope(Mode::Default, wide), &[]).tools.roots, c.cfg.tools.roots, "{wide:?} must not be opened whole");
        }

        let read = |p: &str| json!({"path": p});
        let file = base.join("work/f.txt").display().to_string();
        assert_eq!(outside(&c.cfg, "read_file", &read(&file)), [base.join("work")]);
        assert_eq!(outside(&here, "read_file", &read(&file)), Vec::<PathBuf>::new());
        let opened = scoped(&c.cfg, &Scope::default(), &[base.join("work")]);
        assert!(resolve(&opened, &file).is_ok());
        assert!(outside(&c.cfg, "read_file", &read("/etc/ssh/.env")).is_empty(), "blocked names are refused, not asked about");
        let shell = json!({"command": "true", "folders": [base.join("work/sub"), "/etc"]});
        assert_eq!(outside(&c.cfg, "shell", &shell), [base.join("work/sub"), PathBuf::from("/etc")]);

        let yeet = scoped(&c.cfg, &scope(Mode::Yeet, &base.join("work")), &[]);
        assert!(resolve(&yeet, "/etc/hostname").is_ok() && resolve(&yeet, ".env").is_ok());
        assert_eq!(resolve(&yeet, "sub").unwrap(), base.join("work/sub"));
    }

    #[test]
    fn modes_change_permissions() {
        let dir = tempfile::tempdir().unwrap();
        let mut cfg = (*ctx(dir.path()).cfg).clone();
        let ask = |cfg: &Config, mode, tool: &str, args: Value| permission(cfg, mode, tool, &args);
        assert_eq!(ask(&cfg, Mode::Default, "shell", json!({})), Permission::Ask);
        assert_eq!(ask(&cfg, Mode::Plan, "shell", json!({})), Permission::Allow);
        assert_eq!(ask(&cfg, Mode::Plan, "shell", json!({"network": true})), Permission::Ask);
        assert_eq!(ask(&cfg, Mode::Plan, "edit_file", json!({})), Permission::Deny);
        assert_eq!(ask(&cfg, Mode::Yeet, "edit_file", json!({})), Permission::Allow);
        cfg.tools.permissions.insert("shell".into(), Permission::Deny);
        assert_eq!(ask(&cfg, Mode::Yeet, "shell", json!({})), Permission::Deny, "a tool that is turned off stays off");

        cfg.rea.enabled = true;
        cfg.rea.permission = Permission::Ask;
        assert_eq!(ask(&cfg, Mode::Default, "rea__discover_tools", json!({})), Permission::Allow);
        assert_eq!(ask(&cfg, Mode::Plan, "rea__discover_tools", json!({})), Permission::Allow);
        assert_eq!(ask(&cfg, Mode::Default, "rea__inspect_artifact", json!({})), Permission::Ask);
        assert_eq!(ask(&cfg, Mode::Plan, "rea__inspect_artifact", json!({})), Permission::Ask);
        cfg.rea.permission = Permission::Deny;
        assert_eq!(ask(&cfg, Mode::Default, "rea__discover_tools", json!({})), Permission::Deny);
        cfg.rea.permission = Permission::Ask;
        cfg.tools.permissions.insert("rea__discover_tools".into(), Permission::Deny);
        assert_eq!(ask(&cfg, Mode::Plan, "rea__discover_tools", json!({})), Permission::Deny);
    }

    #[tokio::test]
    async fn plan_shell_is_read_only_and_yeet_shell_is_not_sandboxed() {
        let dir = tempfile::tempdir().unwrap();
        let mut c = ctx(dir.path());
        let root = dir.path().join("root");
        std::fs::write(root.join("f"), "seen").unwrap();
        c.scope.mode = Mode::Plan;
        if std::process::Command::new("bwrap").args(["--unshare-all", "--ro-bind", "/", "/", "true"]).status().is_ok_and(|s| s.success()) {
            let out = run(&c, "shell", &json!({"command": "cat f; echo no > f"})).await;
            assert!(!out.ok && out.text.contains("seen") && out.text.contains("Read-only"), "{}", out.text);
        }
        c.scope = Scope { mode: Mode::Yeet, cwd: Some(root.clone()), path: Some("/usr/bin:/lostra-test".into()) };
        c.cfg = Arc::new(scoped(&c.cfg, &c.scope, &[]));
        let out = run(&c, "shell", &json!({"command": "pwd; echo $PATH; ls -d /etc; echo yes > made; stat -c %a made"})).await;
        for want in [root.canonicalize().unwrap().to_str().unwrap(), "/lostra-test", "/etc", "644"] {
            assert!(out.ok && out.text.contains(want), "{want} missing in {}", out.text);
        }
        let begun = std::time::Instant::now();
        assert!(!run(&c, "shell", &json!({"command": "sleep 30 & sleep 30", "timeout": 1})).await.ok);
        assert!(begun.elapsed() < Duration::from_secs(5), "children are stopped too");
    }

    #[tokio::test]
    async fn write_edit_read_and_handles() {
        let dir = tempfile::tempdir().unwrap();
        let c = ctx(dir.path());
        assert!(run(&c, "write_file", &json!({"path": "a/b.txt", "content": "one\ntwo\n"})).await.ok);
        use std::os::unix::fs::PermissionsExt;
        let file = dir.path().join("root/a/b.txt");
        std::fs::set_permissions(&file, std::fs::Permissions::from_mode(0o755)).unwrap();
        let edit = json!({"path": "a/b.txt", "old_string": "two", "new_string": "2"});
        assert!(preview(&c.cfg, "edit_file", &edit).unwrap().contains("-two\n+2\n"));
        assert!(run(&c, "edit_file", &edit).await.ok);
        assert!(!run(&c, "edit_file", &edit).await.ok, "old text is gone");
        assert_eq!(std::fs::metadata(&file).unwrap().permissions().mode() & 0o777, 0o755, "edits keep the mode");
        assert!(run(&c, "read_file", &json!({"path": "a/b.txt"})).await.text.contains("2 2"));
        let stub = run(&c, "write_file", &json!({"path": "a/b.txt", "content": format!("{CUT} old result]")})).await;
        assert!(!stub.ok && stub.text.contains("placeholder"));
        let big = "x".repeat(30_000) + "END";
        assert!(run(&c, "write_file", &json!({"path": "big", "content": big})).await.ok);
        let out = run(&c, "read_file", &json!({"path": "big"})).await;
        let more = run(&c, "read_result", &json!({"handle": out.handle.unwrap(), "offset": 24_000})).await;
        assert!(more.text.contains("END"));
        assert!(!run(&c, "nonsense", &json!({})).await.ok);
    }

    #[tokio::test]
    async fn skills_load_and_keep_to_their_folder() {
        let dir = tempfile::tempdir().unwrap();
        let mut c = ctx(dir.path());
        let named = |c: &Ctx| specs(&c.cfg, false, &c.mcp, &c.skills, Mode::Plan).iter().any(|t| t["function"]["name"] == "skill");
        assert!(!named(&c), "without skills there is no tool");
        let home = dir.path().canonicalize().unwrap().join("deploy");
        std::fs::create_dir_all(home.join("docs")).unwrap();
        std::fs::write(home.join("SKILL.md"), "---\ndescription: Ship it\n---\nRead docs/a.md").unwrap();
        std::fs::write(home.join("docs/a.md"), "step one").unwrap();
        std::fs::write(home.join(".env"), "KEY").unwrap();
        std::fs::write(dir.path().join("outside"), "x").unwrap();
        c.skills = Arc::new(vec![Skill { name: "deploy".into(), about: "Ship it".into(), dir: home, manual: false }]);
        assert!(named(&c));
        assert!(run(&c, "skill", &json!({"name": "deploy"})).await.text.ends_with("Read docs/a.md"));
        assert_eq!(run(&c, "skill", &json!({"name": "deploy", "file": "docs/a.md"})).await.text, "step one");
        for bad in [json!({"name": "nope"}), json!({"name": "deploy", "file": "../outside"}), json!({"name": "deploy", "file": "/etc/passwd"}), json!({"name": "deploy", "file": ".env"})] {
            assert!(!run(&c, "skill", &bad).await.ok, "{bad}");
        }
    }

    #[tokio::test]
    async fn shell_is_sandboxed() {
        if std::process::Command::new("bwrap").args(["--unshare-all", "--ro-bind", "/", "/", "true"]).status().map_or(true, |s| !s.success()) {
            eprintln!("skipped: bubblewrap does not work here");
            return;
        }
        let dir = tempfile::tempdir().unwrap();
        let c = ctx(dir.path());
        std::fs::write(dir.path().join("root/.env"), "TOPSECRET").unwrap();
        let sh = |cmd: &str| json!({"command": cmd, "timeout": 5});
        let out = run(&c, "shell", &sh("echo hi > f && cat f && ls -d /home /root 2>&1; cat .env")).await;
        assert!(out.text.contains("hi") && out.text.contains("cannot access '/home'"), "{}", out.text);
        assert!(!out.text.contains("TOPSECRET"));
        assert!(dir.path().join("root/f").exists());
        assert!(!run(&c, "shell", &sh("exec 3<>/dev/tcp/1.1.1.1/80")).await.ok, "no network by default");
        assert!(run(&c, "shell", &json!({"command": "sleep 30", "timeout": 1})).await.text.contains("stopped after 1 s"));
    }
}
