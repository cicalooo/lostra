//! Slash commands and transcript/sidebar actions.
use super::select::{files_below, text_between, tree_items};
use super::{App, Chip, Focus, Item, Outside, Overlay, markdown, opens, profiles, theme, view};
use crate::clipboard::{self, Clip};
use crate::config::{Config, Mode, expand};
use crate::store::{Message, Part, Role};
use crate::tui::keys::{ACTIONS, Scope};
use anyhow::{Context, Result};
use base64::{Engine as _, prelude::BASE64_STANDARD as B64};
use serde_json::{Value, json};
use std::collections::HashSet;
use std::path::Path;
use std::rc::Rc;
use std::time::Instant;

impl App {
    pub(super) async fn act(&mut self, name: &str, arg: &str) -> Result<()> {
        let previous = std::mem::replace(&mut self.last_key, (ACTIONS.iter().find(|a| a.name == name).map(|a| a.name), Instant::now()));
        let twice = previous.0 == Some(name) && previous.1.elapsed() < std::time::Duration::from_millis(1500);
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
                None if self.focus == Focus::Input && !self.input.text.is_empty() => {
                    let text = self.input.text.clone();
                    self.copy(text, "message");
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
                    let _ = done.send(super::Done::Files(files_below(Path::new("."), 20_000)));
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
                let on = match arg {
                    "on" => true,
                    "off" => false,
                    _ => anyhow::bail!("use /compact, /compact on or /compact off"),
                };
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
                        let code = n.checked_sub(1).and_then(|i| codes.get(i)).with_context(|| format!("this message has {} code blocks", codes.len()))?.clone();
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
                let _ = self.done.send(super::Done::Reload);
            }
            _ => self.fail(format!("there is no command /{name}")),
        }
        Ok(())
    }
}
