//! Decides what the model sees. The store keeps every message; compaction only changes this view.
use crate::config::{Config, Mode, Verbosity};
use crate::store::{Compaction, Message, Part, Role};
use serde_json::{Value, json};
use std::collections::HashMap;

/// Marks text Lostra removed. File and shell tools refuse it, because models copy it from their own history.
pub const CUT: &str = "[lostra:cut";
const STUB_TOKENS: usize = 40;
/// Chat template overhead per message.
const OVERHEAD: usize = 8;
pub const SUMMARY_TOKENS: usize = 6000;

pub const SUMMARY_PROMPT: &str = "You compress the older part of a conversation so it can continue without it. Write only these sections, as short bullet lists:
## Goal and current task
## Decisions and why
## Facts from the user (copy names, paths, numbers and exact wording verbatim)
## Files and URLs touched (keep every handle)
## Open questions and next steps
If an earlier summary is included, merge it in and drop nothing that still matters. Do not answer or continue the conversation.";

pub fn rough_tokens(text: &str) -> usize {
    text.len().div_ceil(3)
}

pub fn image_tokens(w: u32, h: u32) -> usize {
    (w as usize * h as usize).div_ceil(32 * 32) + 4
}

/// The text of a message that costs tokens in every later prompt. Old reasoning is never sent back.
pub fn billable_text(m: &Message) -> String {
    let mut out = m.text();
    for part in &m.parts {
        if let Part::ToolCall { name, args, .. } = part {
            out.push_str(name);
            out.push_str(args);
        }
    }
    out
}

pub fn images_cost(m: &Message) -> usize {
    m.parts
        .iter()
        .map(|p| {
            if let Part::Image { w, h, .. } = p {
                image_tokens(*w, *h)
            } else {
                0
            }
        })
        .sum()
}

fn cost(m: &Message, cut: bool) -> usize {
    let full = m.tokens + OVERHEAD;
    if !cut {
        return full;
    }
    let images = m
        .parts
        .iter()
        .filter(|p| matches!(p, Part::Image { .. }))
        .count();
    match m.role {
        Role::Tool => full.min(STUB_TOKENS * (1 + images) + OVERHEAD),
        _ => (full - images_cost(m).min(full)) + images * STUB_TOKENS,
    }
}

/// The compactions that apply to one branch, as indexes into its path (exclusive ends).
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Active {
    pub cut: usize,
    pub summary: Option<(usize, String)>,
    pub draft: Option<(usize, String)>,
}

pub fn active(path: &[Message], compactions: &[Compaction]) -> Active {
    let mut a = Active::default();
    for c in compactions {
        // A compaction made on another branch does not apply here.
        let Some(end) = path.iter().position(|m| m.id == c.upto).map(|i| i + 1) else {
            continue;
        };
        match c.kind.as_str() {
            "cut" => a.cut = a.cut.max(end),
            "summary" if a.summary.as_ref().is_none_or(|s| end >= s.0) => {
                a.summary = Some((end, c.summary.clone()))
            }
            "draft" if a.draft.as_ref().is_none_or(|d| end >= d.0) => {
                a.draft = Some((end, c.summary.clone()))
            }
            _ => {}
        }
    }
    let done = a.summary.as_ref().map_or(0, |s| s.0);
    a.draft = a.draft.filter(|d| d.0 > done);
    a
}

pub fn used(path: &[Message], a: &Active, fixed: usize) -> usize {
    let start = a.summary.as_ref().map_or(0, |s| s.0);
    let summary = a.summary.as_ref().map_or(0, |s| rough_tokens(&s.1));
    fixed
        + summary
        + path
            .iter()
            .enumerate()
            .skip(start)
            .map(|(i, m)| cost(m, i < a.cut))
            .sum::<usize>()
}

/// Where the part that stays word for word begins: the last `turns` user turns, or fewer if they exceed
/// `budget` tokens. One huge turn is split between rounds, never between a tool call and its result.
pub fn keep_from(path: &[Message], turns: usize, budget: usize) -> usize {
    let starts: Vec<usize> = (0..path.len())
        .filter(|i| path[*i].role == Role::User)
        .collect();
    let tail = |from: usize| path[from..].iter().map(|m| cost(m, false)).sum::<usize>();
    let first = starts.len().saturating_sub(turns.max(1));
    for &start in &starts[first..] {
        if tail(start) <= budget {
            return start;
        }
    }
    let last = starts.last().copied().unwrap_or(0);
    let rounds: Vec<usize> = (last..path.len())
        .filter(|i| *i > last && path[*i].role == Role::Assistant)
        .collect();
    rounds
        .iter()
        .copied()
        .find(|i| tail(*i) <= budget)
        .or(rounds.last().copied())
        .unwrap_or(last)
}

pub struct View<'a> {
    pub system: &'a str,
    pub notes: &'a str,
    pub vision: bool,
    pub captions: &'a HashMap<String, String>,
    /// A data URL for a blob id.
    pub image: &'a dyn Fn(&str) -> Option<String>,
}

fn stub_image(blob: &str, name: &str, captions: &HashMap<String, String>) -> String {
    let caption = captions
        .get(blob)
        .filter(|c| !c.is_empty())
        .map_or("no caption", String::as_str);
    format!("{CUT} image {name}: {caption}]")
}

fn content(m: &Message, view: &View, cut: bool) -> Value {
    let mut parts: Vec<Value> = Vec::new();
    let text = |parts: &mut Vec<Value>, t: String| match parts.last_mut() {
        Some(last) if last["type"] == "text" => {
            let joined = format!("{}\n{t}", last["text"].as_str().unwrap_or(""));
            last["text"] = json!(joined);
        }
        _ => parts.push(json!({"type": "text", "text": t})),
    };
    for part in &m.parts {
        match part {
            Part::Text { text: t } => text(&mut parts, t.clone()),
            Part::Document { name, text: t } => text(
                &mut parts,
                format!("<document name={name:?}>\n{t}\n</document>"),
            ),
            Part::ToolResult { name, .. } if cut => text(
                &mut parts,
                format!(
                    "{CUT} old {name} result; read_result handle={:?} shows it again]",
                    m.id
                ),
            ),
            Part::ToolResult { text: t, .. } => text(&mut parts, t.clone()),
            Part::Image { blob, name, .. } => match (view.image)(blob)
                .filter(|_| view.vision && !cut)
            {
                Some(url) => parts.push(json!({"type": "image_url", "image_url": {"url": url}})),
                None => text(&mut parts, stub_image(blob, name, view.captions)),
            },
            Part::Reasoning { .. } | Part::ToolCall { .. } => {}
        }
    }
    match parts.as_slice() {
        [] => json!(""),
        [one] if one["type"] == "text" => one["text"].clone(),
        _ => json!(parts),
    }
}

/// Messages in OpenAI form. The system prompt comes first and changes only when a summary does,
/// so the engine's prompt cache survives between compactions.
pub fn build(path: &[Message], a: &Active, view: &View) -> Vec<Value> {
    let start = a.summary.as_ref().map_or(0, |s| s.0);
    let last_user = path.iter().rposition(|m| m.role == Role::User).unwrap_or(0);
    let mut system = view.system.to_string();
    if let Some((_, summary)) = &a.summary {
        system.push_str("\n\n# Earlier in this conversation (summarised)\n");
        system.push_str(summary);
        for m in path[..start].iter().filter(|m| m.pinned) {
            system.push_str(&format!(
                "\n\n# Pinned {} message\n{}",
                m.role.name(),
                m.text()
            ));
        }
    }
    if !view.notes.is_empty() {
        system.push_str(&format!("\n\n# Your notes\n{}", view.notes));
    }
    let mut out = vec![json!({"role": "system", "content": system})];
    if start > last_user && !path.is_empty() {
        // The summary ends inside the current turn: repeat the request itself word for word.
        out.push(json!({"role": "user", "content": content(&path[last_user], view, true)}));
    }
    let mut open: Vec<(String, String)> = Vec::new();
    let close = |out: &mut Vec<Value>, open: &mut Vec<(String, String)>| {
        for (id, _) in open.drain(..) {
            out.push(json!({"role": "tool", "tool_call_id": id, "content": "Interrupted before it finished."}));
        }
    };
    for (i, m) in path.iter().enumerate().skip(start) {
        let cut = i < a.cut;
        match m.role {
            Role::User => {
                close(&mut out, &mut open);
                out.push(json!({"role": "user", "content": content(m, view, cut)}));
            }
            Role::Assistant => {
                close(&mut out, &mut open);
                let mut v = json!({"role": "assistant", "content": content(m, view, cut)});
                let mut calls = Vec::new();
                for part in &m.parts {
                    match part {
                        Part::ToolCall { id, name, args } => {
                            calls.push(json!({"id": id, "type": "function", "function": {"name": name, "arguments": args}}));
                            open.push((id.clone(), name.clone()));
                        }
                        Part::Reasoning { text, .. } if i > last_user => {
                            v["reasoning_content"] = json!(text)
                        }
                        _ => {}
                    }
                }
                if !calls.is_empty() {
                    v["tool_calls"] = json!(calls);
                }
                out.push(v);
            }
            Role::Tool => {
                let Some(Part::ToolResult { id, .. }) = m
                    .parts
                    .iter()
                    .find(|p| matches!(p, Part::ToolResult { .. }))
                else {
                    continue;
                };
                if let Some(at) = open.iter().position(|o| o.0 == *id) {
                    open.remove(at);
                    out.push(json!({"role": "tool", "tool_call_id": id, "content": content(m, view, cut)}));
                }
            }
        }
    }
    close(&mut out, &mut open);
    out
}

/// The block to summarise as plain text, split into pieces of at most `limit` rough tokens.
pub fn transcript(
    path: &[Message],
    captions: &HashMap<String, String>,
    limit: usize,
) -> Vec<String> {
    let mut pieces = vec![String::new()];
    for m in path {
        let mut text = String::new();
        for part in &m.parts {
            let line = match part {
                Part::Text { text } => text.clone(),
                Part::Document { name, text } => format!("[document {name}] {}", clip(text, 6000)),
                Part::Image { blob, name, .. } => stub_image(blob, name, captions),
                Part::ToolCall { name, args, .. } => format!("[calls {name} {}]", clip(args, 1500)),
                Part::ToolResult { name, text, .. } => {
                    format!("[{name} result, handle {}] {}", m.id, clip(text, 1500))
                }
                Part::Reasoning { .. } => continue,
            };
            text.push_str(&line);
            text.push('\n');
        }
        let entry = format!(
            "{}: {}\n",
            m.role.name().to_uppercase(),
            clip(&text, limit * 3 / 2)
        );
        if !pieces.last().unwrap().is_empty()
            && rough_tokens(pieces.last().unwrap()) + rough_tokens(&entry) > limit
        {
            pieces.push(String::new());
        }
        pieces.last_mut().unwrap().push_str(&entry);
    }
    pieces
}

pub fn clip(text: &str, max: usize) -> String {
    if text.len() <= max {
        return text.into();
    }
    let end = (0..=max)
        .rev()
        .find(|i| text.is_char_boundary(*i))
        .unwrap_or(0);
    format!("{} … [{} bytes left out]", &text[..end], text.len() - end)
}

/// Sampling and thinking fields for a request.
pub fn request(
    profile: &crate::config::Profile,
    think: &str,
    messages: Vec<Value>,
    max_tokens: usize,
) -> Value {
    let thinking = think != "off";
    let table = if thinking {
        &profile.sampling.thinking
    } else {
        &profile.sampling.direct
    };
    let mut body = json!(table);
    body["messages"] = json!(messages);
    body["max_tokens"] = json!(max_tokens);
    body["chat_template_kwargs"] = json!({"enable_thinking": thinking});
    if thinking {
        body["reasoning_effort"] = json!(if think == "low" {
            "low"
        } else {
            profile.reasoning_effort.as_str()
        });
    }
    body
}

const IN_CHARACTER: &str = "This is how you talk, not what you may do. Tool calls and their arguments, code, files, commands and quoted text stay exact and out of character. Facts, warnings and failed steps are always said clearly. Never let the character skip or invent work.";
const PLAN_PROMPT: &str = "You are in plan mode: look at anything you need, but change nothing. Explore first. Then reply with a plan the user can approve: what you will change, file by file and in order, and how you will check it. Ask about anything whose answer would change the plan.";
const YEET_PROMPT: &str = "You have full access to this computer as the user, without a sandbox and without confirmations. Work on your own until the task is done, and check your work. Look at a target before you delete or overwrite it.";

fn prompt_file(file: &str) -> anyhow::Result<String> {
    use anyhow::Context;
    std::fs::read_to_string(crate::config::expand(file))
        .with_context(|| format!("cannot read the system prompt file {file}"))
}

/// The prompt of profiles that have none of their own.
pub fn shared_prompt(cfg: &Config) -> anyhow::Result<String> {
    match cfg.session.system_prompt_file.as_str() {
        "" => Ok(cfg.session.system_prompt.clone()),
        file => prompt_file(file),
    }
}

/// The prompt the user chose and where it came from: chat override, profile file, profile text, shared file, then shared text.
pub fn active_prompt(
    cfg: &Config,
    profile: &crate::config::Profile,
    session_prompt: &str,
) -> anyhow::Result<(String, String)> {
    if !session_prompt.trim().is_empty() {
        return Ok((session_prompt.to_string(), "chat override".into()));
    }
    match (&profile.system_prompt_file, &profile.system_prompt) {
        (Some(file), _) => Ok((prompt_file(file)?, format!("profile file {file}"))),
        (None, Some(text)) => Ok((text.clone(), "profile prompt".into())),
        (None, None) if !cfg.session.system_prompt_file.is_empty() => {
            let file = &cfg.session.system_prompt_file;
            Ok((prompt_file(file)?, format!("shared file {file}")))
        }
        (None, None) => Ok((cfg.session.system_prompt.clone(), "shared prompt".into())),
    }
}

/// Project instruction files (`AGENTS.md`, `.lostra.md`) inside `cwd`, only when `cwd` is permitted by `scoped_cfg`.
pub fn project_rules(scoped_cfg: &Config, cwd: Option<&std::path::Path>) -> Vec<(String, String)> {
    let mut out = Vec::new();
    let Some(dir) = cwd.and_then(|d| d.canonicalize().ok()) else {
        return out;
    };
    for name in ["AGENTS.md", ".lostra.md"] {
        let candidate = dir.join(name);
        if let Ok(real) = crate::tools::resolve(scoped_cfg, &candidate.display().to_string())
            && std::fs::metadata(&real).is_ok_and(|m| m.is_file() && m.len() <= 32_768)
            && let Ok(text) = std::fs::read_to_string(&real)
            && !text.trim().is_empty()
        {
            out.push((name.to_string(), text));
        }
    }
    out
}

/// `cfg` is already scoped, so its roots are the open folders. The chosen prompt comes first and the mode last:
/// switching the mode keeps most of the engine's cached prompt.
pub fn system_prompt(
    cfg: &Config,
    paths: &crate::config::Paths,
    profile: &crate::config::Profile,
    session: &crate::store::Session,
    cwd: Option<&std::path::Path>,
    mode: Mode,
    rea_guidance: Option<&str>,
) -> anyhow::Result<String> {
    let mut system = active_prompt(cfg, profile, &session.system_prompt)?.0;
    if let Ok(rules) = std::fs::read_to_string(paths.config.join("RULES.md"))
        && !rules.trim().is_empty()
    {
        system.push_str(&format!("\n\n# The user's standing rules\n{rules}"));
    }
    for (name, rules) in project_rules(cfg, cwd) {
        system.push_str(&format!("\n\n# Project instructions ({name})\n{rules}"));
    }
    if let Some(guidance) = rea_guidance.filter(|g| !g.trim().is_empty()) {
        system.push_str(&format!("\n\n# Reverse engineering (REA)\n{guidance}"));
    }
    if !session.personality.is_empty() {
        let who = Config::personality(paths, &session.personality)?;
        let amount = match who.verbosity {
            Verbosity::Low => {
                "Show it lightly: a word or a short phrase here and there. Keep replies as short as the task allows, and say nothing between tool calls."
            }
            Verbosity::Medium => {
                "Stay in character in every reply, at the length the task needs. One short line in character between tool calls is enough."
            }
            Verbosity::High => {
                "Play it fully: a vivid voice, reactions and asides, longer replies, and a comment in character on each step of a task."
            }
        };
        let body = who.render_prompt(&session.personality);
        system.push_str(&format!(
            "\n\n# Your personality\n{body}\n\n{amount}\n{IN_CHARACTER}"
        ));
    }
    if let Some(start) = cfg.tools.roots.first() {
        system.push_str(&format!("\n\n# Files\nRelative paths start in {start}."));
        if mode != Mode::Yeet {
            system.push_str(&format!(
                " Open folders: {}. You can ask for a path outside them; the user then decides.",
                cfg.tools.roots.join(", ")
            ));
        }
    }
    match mode {
        Mode::Default => {}
        Mode::Plan => system.push_str(&format!("\n\n# Plan mode\n{PLAN_PROMPT}")),
        Mode::Yeet => system.push_str(&format!("\n\n# Full access\n{YEET_PROMPT}")),
    }
    Ok(system)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn msg(role: Role, parts: Vec<Part>, tokens: usize) -> Message {
        Message {
            tokens,
            ..Message::new("s", None, role, parts)
        }
    }
    fn text(role: Role, t: &str, tokens: usize) -> Message {
        msg(role, vec![Part::Text { text: t.into() }], tokens)
    }
    fn call(id: &str) -> Message {
        msg(
            Role::Assistant,
            vec![Part::ToolCall {
                id: id.into(),
                name: "grep".into(),
                args: "{}".into(),
            }],
            10,
        )
    }
    fn result(id: &str, t: &str, tokens: usize) -> Message {
        msg(
            Role::Tool,
            vec![Part::ToolResult {
                id: id.into(),
                name: "grep".into(),
                text: t.into(),
                ok: true,
                handle: None,
            }],
            tokens,
        )
    }
    fn compaction(kind: &str, upto: &Message, summary: &str) -> Compaction {
        Compaction {
            id: "c".into(),
            session: "s".into(),
            kind: kind.into(),
            upto: upto.id.clone(),
            summary: summary.into(),
            turns: 1,
            saved: 0,
            created: 0,
        }
    }
    fn render(path: &[Message], a: &Active) -> Vec<Value> {
        let captions = HashMap::new();
        build(
            path,
            a,
            &View {
                system: "SYS",
                notes: "NOTE",
                vision: true,
                captions: &captions,
                image: &|_| Some("data:x".into()),
            },
        )
    }

    #[test]
    fn prompt_sources_have_an_order() {
        let dir = tempfile::tempdir().unwrap();
        let p = crate::config::test_paths(dir.path());
        let mut cfg = Config::load(&p).unwrap();
        let mut prof: crate::config::Profile = Config::template(crate::config::EngineKind::Ninfer)
            .try_into()
            .unwrap();
        let file = |name: &str| {
            let path = dir.path().join(name);
            std::fs::write(&path, name).unwrap();
            path.display().to_string()
        };
        let base =
            |cfg: &Config, prof: &crate::config::Profile| active_prompt(cfg, prof, "").map(|p| p.0);
        assert!(base(&cfg, &prof).unwrap().starts_with("You are Lostra"));
        cfg.session.system_prompt_file = file("shared file");
        assert_eq!(base(&cfg, &prof).unwrap(), "shared file");
        prof.system_prompt = Some("own text".into());
        assert_eq!(base(&cfg, &prof).unwrap(), "own text");
        prof.system_prompt_file = Some(file("own file"));
        assert_eq!(base(&cfg, &prof).unwrap(), "own file");
        let (chat_text, source) = active_prompt(&cfg, &prof, "chat override text").unwrap();
        assert_eq!(
            (chat_text.as_str(), source.as_str()),
            ("chat override text", "chat override")
        );
        let mut plain = crate::store::Session::default();
        let plan = system_prompt(&cfg, &p, &prof, &plain, None, Mode::Plan, None).unwrap();
        assert!(
            plan.contains("~/Projects")
                && plan.contains("plan mode")
                && !system_prompt(&cfg, &p, &prof, &plain, None, Mode::Default, None)
                    .unwrap()
                    .contains("plan mode")
        );
        let open_dir = dir.path().join("open");
        let closed_dir = dir.path().join("closed");
        std::fs::create_dir_all(&open_dir).unwrap();
        std::fs::create_dir_all(&closed_dir).unwrap();
        std::fs::write(open_dir.join("AGENTS.md"), "OPEN_RULE").unwrap();
        std::fs::write(closed_dir.join("AGENTS.md"), "CLOSED_RULE").unwrap();
        std::os::unix::fs::symlink(closed_dir.join("AGENTS.md"), open_dir.join(".lostra.md"))
            .unwrap();
        cfg.tools.roots = vec![open_dir.display().to_string()];
        let loaded = project_rules(&cfg, Some(&open_dir));
        assert_eq!(loaded.len(), 1, "outside symlink must be refused");
        assert_eq!(
            (loaded[0].0.as_str(), loaded[0].1.as_str()),
            ("AGENTS.md", "OPEN_RULE")
        );
        assert!(
            project_rules(&cfg, Some(&closed_dir)).is_empty(),
            "unopened dir must be refused"
        );
        let full = system_prompt(
            &cfg,
            &p,
            &prof,
            &plain,
            Some(&open_dir),
            Mode::Default,
            None,
        )
        .unwrap();
        assert!(
            full.contains("Project instructions (AGENTS.md)")
                && full.contains("OPEN_RULE")
                && !full.contains("# Reverse engineering (REA)")
        );
        let with_rea = system_prompt(
            &cfg,
            &p,
            &prof,
            &plain,
            Some(&open_dir),
            Mode::Default,
            Some("Use rea__discover_tools."),
        )
        .unwrap();
        assert!(with_rea.contains("# Reverse engineering (REA)\nUse rea__discover_tools."));
        plain.personality = "pirate".into();
        assert!(
            system_prompt(&cfg, &p, &prof, &plain, None, Mode::Plan, None).is_err(),
            "a missing personality is reported, not skipped"
        );
        std::fs::create_dir_all(p.config.join("personalities")).unwrap();
        std::fs::write(
            p.config.join("personalities/pirate.toml"),
            "verbosity = \"high\"\nprompt = \"Salty captain.\"\n",
        )
        .unwrap();
        let salty = system_prompt(&cfg, &p, &prof, &plain, None, Mode::Plan, None).unwrap();
        let at = |t: &str| salty.find(t).unwrap_or_else(|| panic!("{t} is missing"));
        assert!(
            at("Salty captain.") < at("Play it fully")
                && at("Play it fully") < at("out of character")
                && at("out of character") < at("plan mode")
        );
        prof.system_prompt_file = Some("/nonexistent/x.md".into());
        assert!(
            base(&cfg, &prof).is_err(),
            "a missing file is reported, not skipped"
        );
    }

    #[test]
    fn keeps_recent_turns_within_budget() {
        let path: Vec<Message> = (0..20)
            .flat_map(|i| {
                [
                    text(Role::User, &format!("q{i}"), 92),
                    text(Role::Assistant, "a", 92),
                ]
            })
            .collect();
        assert_eq!(keep_from(&path, 12, 100_000), 16);
        assert_eq!(
            keep_from(&path, 12, 1000),
            30,
            "fewer turns when 12 do not fit"
        );
        assert_eq!(keep_from(&path, 12, 10), 39, "always keeps the last reply");
    }

    #[test]
    fn one_huge_turn_splits_between_rounds_and_repeats_the_task() {
        let mut path = vec![text(Role::User, "THE TASK", 20)];
        for i in 0..10 {
            path.extend([call(&i.to_string()), result(&i.to_string(), "big", 1000)]);
        }
        let keep = keep_from(&path, 12, 2500);
        assert_eq!((keep, path[keep].role), (17, Role::Assistant));
        let a = active(&path, &[compaction("summary", &path[keep - 1], "SUM")]);
        let out = render(&path, &a);
        assert!(
            out[0]["content"].as_str().unwrap().contains("SUM")
                && out[0]["content"].as_str().unwrap().contains("NOTE")
        );
        assert_eq!(out[1]["content"], "THE TASK");
        assert_eq!(
            (out[2]["role"].as_str(), out[3]["role"].as_str(), out.len()),
            (Some("assistant"), Some("tool"), 6)
        );
    }

    #[test]
    fn cut_stubs_old_results_and_survives_branches() {
        let path = vec![
            text(Role::User, "q", 5),
            call("1"),
            result("1", "SECRET", 5000),
            text(Role::User, "q2", 5),
        ];
        let c = compaction("cut", &path[2], "");
        let a = active(&path, std::slice::from_ref(&c));
        assert!(used(&path, &a, 0) < 200 && used(&path, &Active::default(), 0) > 5000);
        let out = render(&path, &a);
        assert!(
            out[3]["content"].as_str().unwrap().starts_with(CUT)
                && out[3]["content"].as_str().unwrap().contains(&path[2].id)
        );
        assert_eq!(
            active(&path[..2], &[c]),
            Active::default(),
            "does not apply to a branch without that message"
        );
    }

    #[test]
    fn unanswered_calls_get_a_result_and_old_reasoning_is_dropped() {
        let thought = |t: &str| {
            msg(
                Role::Assistant,
                vec![
                    Part::Reasoning {
                        text: t.into(),
                        secs: 1.0,
                    },
                    Part::Text { text: "x".into() },
                ],
                1,
            )
        };
        let path = vec![
            text(Role::User, "q", 1),
            call("1"),
            thought("old"),
            text(Role::User, "q2", 1),
            thought("new"),
        ];
        let out = render(&path, &Active::default());
        assert_eq!(
            (out[3]["role"].as_str(), out[3]["tool_call_id"].as_str()),
            (Some("tool"), Some("1"))
        );
        assert!(out[4].get("reasoning_content").is_none());
        assert_eq!(out[6]["reasoning_content"], "new");
    }
}
