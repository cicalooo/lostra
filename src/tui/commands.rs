//! Slash commands and transcript/sidebar actions.
use super::select::{files_below, text_between, tree_items};
use super::{
    App, Chip, Focus, Item, Outside, Overlay, PromptScope, WriteTarget, markdown, opens, profiles,
    theme, view,
};
use crate::clipboard::{self, Clip};
use crate::config::{Config, Mode, Verbosity, expand};
use crate::extensions;
use crate::store::{Message, Part, Role};
use crate::tui::keys::{ACTIONS, Scope};
use anyhow::{Context, Result};
use base64::{Engine as _, prelude::BASE64_STANDARD as B64};
use serde_json::{Value, json};
use std::collections::HashSet;
use std::path::Path;
use std::rc::Rc;
use std::time::Instant;

const NO_SKILLS: &str = "No skills yet. Put one in ~/.config/lostra/skills/NAME/SKILL.md";

impl App {
    pub(super) async fn act(&mut self, name: &str, arg: &str) -> Result<()> {
        let previous = std::mem::replace(
            &mut self.last_key,
            (
                ACTIONS.iter().find(|a| a.name == name).map(|a| a.name),
                Instant::now(),
            ),
        );
        let twice = previous.0 == Some(name)
            && previous.1.elapsed() < std::time::Duration::from_millis(1500);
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
                    ("", Mode::Plan) => Mode::Yeet,
                    ("", _) => Mode::Default,
                    (name, _) => serde_json::from_value(json!(name)).map_err(|_| {
                        anyhow::anyhow!("use /mode default, /mode plan or /mode yeet")
                    })?,
                };
                self.set_mode(next);
            }
            "plan" | "yeet" => {
                self.set_mode(if name == "plan" {
                    Mode::Plan
                } else {
                    Mode::Yeet
                });
                if !arg.is_empty() {
                    Box::pin(self.submit_text(arg)).await?;
                }
            }
            "go" => {
                self.set_mode(if arg == "yeet" {
                    Mode::Yeet
                } else {
                    Mode::Default
                });
                Box::pin(self.submit_text("Go ahead and carry out the plan.")).await?;
            }
            "cd" => {
                let dir = expand(if arg.is_empty() {
                    "~"
                } else {
                    arg.trim_matches(['"', '\''])
                })
                .canonicalize()
                .with_context(|| format!("there is no folder {arg}"))?;
                std::env::set_current_dir(&dir)
                    .with_context(|| format!("cannot work in {}", dir.display()))?;
                (self.cwd_open, self.cwd) = (opens(&self.cfg, &dir), dir);
                let shown = view::tilde(&self.cwd.display().to_string());
                self.say(if self.cwd_open || self.mode == Mode::Yeet {
                    format!("Working in {shown}")
                } else {
                    format!("Working in {shown}, which is too wide to open by itself. The model asks for folders inside it")
                });
            }
            "allow" if arg.is_empty() => {
                self.say("Add a folder: /allow ~/Projects/thing, or with always at the end")
            }
            "allow" => {
                let (path, always) = arg
                    .strip_suffix(" always")
                    .map_or((arg, false), |p| (p.trim(), true));
                let dir = expand(path.trim_matches(['"', '\'']))
                    .canonicalize()
                    .with_context(|| format!("there is no folder {path}"))?;
                let shown = view::tilde(&dir.display().to_string());
                if always {
                    let mut roots = self.cfg.tools.roots.clone();
                    if !roots.contains(&shown) {
                        roots.push(shown.clone());
                    }
                    Config::set(
                        &self.paths,
                        "config.toml",
                        &["tools", "roots"],
                        toml::Value::Array(roots.into_iter().map(Into::into).collect()),
                    )?;
                    self.reload_config()?;
                    self.say(format!(
                        "{shown} is open to every chat from the next message"
                    ));
                } else {
                    let id = self.ensure_session().await?;
                    self.send(
                        "folder.open",
                        json!({"session": id, "path": dir}),
                        &format!("{shown} is open to this chat"),
                    );
                }
            }
            "profiles" => profiles::open(self, None),
            "settings" => profiles::open_settings(self, arg),
            "rea" => match arg {
                "" => profiles::open_settings(self, "rea"),
                "on" | "off" => {
                    let on = arg == "on";
                    Config::set(
                        &self.paths,
                        "config.toml",
                        &["rea", "enabled"],
                        toml::Value::Boolean(on),
                    )?;
                    self.reload_config()?;
                    self.say(if on {
                        format!(
                            "REA enabled ({})",
                            crate::rea::detect_summary(&self.cfg.rea)
                        )
                    } else {
                        "REA disabled".into()
                    });
                }
                "hot-cold" | "full" => {
                    Config::set(
                        &self.paths,
                        "config.toml",
                        &["rea", "catalog"],
                        toml::Value::String(arg.into()),
                    )?;
                    self.reload_config()?;
                    self.say(format!("REA catalog set to {arg}"));
                }
                p if p == "all" || crate::rea::pack_families(p).is_some() => {
                    Config::edit(
                        &self.paths,
                        "config.toml",
                        &[
                            (&["rea", "enabled"], Some(toml::Value::Boolean(true))),
                            (&["rea", "pack"], Some(toml::Value::String(p.into()))),
                        ],
                    )?;
                    self.reload_config()?;
                    self.say(format!("REA enabled with pack {p}"));
                }
                _ => anyhow::bail!(
                    "use /rea [on|off|all|native|web|android|dotnet|firmware|files|evidence|hot-cold|full]"
                ),
            },
            "prompt" => {
                let scope_for = |s: &str| match s {
                    "chat" => Some(PromptScope::Chat),
                    "profile" => Some(PromptScope::Profile),
                    "shared" => Some(PromptScope::Shared),
                    "rules" => Some(PromptScope::Rules),
                    _ => None,
                };
                if arg == "clear" {
                    self.save_write_target(WriteTarget::Prompt(PromptScope::Chat), String::new())
                        .await?;
                } else if arg == "edit" || arg.starts_with("edit ") {
                    let rest = arg.strip_prefix("edit").unwrap_or("").trim();
                    let default_scope = if self
                        .view
                        .as_ref()
                        .is_some_and(|v| !v.session.system_prompt.trim().is_empty())
                    {
                        PromptScope::Chat
                    } else {
                        PromptScope::Profile
                    };
                    let scope = if rest.is_empty() {
                        default_scope
                    } else {
                        scope_for(rest).context("use /prompt edit [chat|profile|shared|rules]")?
                    };
                    self.open_editor = Some(Outside::Direct(WriteTarget::Prompt(scope)));
                } else if arg == "use" || arg.starts_with("use ") {
                    let rest = arg.strip_prefix("use").unwrap_or("").trim();
                    if rest.is_empty() {
                        let items = Config::prompt_presets(&self.paths)
                            .into_iter()
                            .map(|(n, _)| Item {
                                label: n.clone(),
                                detail: "apply to this chat".into(),
                                value: n,
                            })
                            .collect::<Vec<_>>();
                        if items.is_empty() {
                            self.say("No templates yet. Create one with /template new NAME");
                        } else {
                            self.pick("Apply prompt template", "prompt-preset", items);
                        }
                    } else {
                        let text = Config::read_preset(&self.paths, rest)?;
                        self.save_write_target(WriteTarget::Prompt(PromptScope::Chat), text)
                            .await?;
                    }
                } else if arg.is_empty() {
                    let scope = if self
                        .view
                        .as_ref()
                        .is_some_and(|v| !v.session.system_prompt.trim().is_empty())
                    {
                        PromptScope::Chat
                    } else {
                        PromptScope::Profile
                    };
                    self.open_write(WriteTarget::Prompt(scope))?;
                } else if let Some(scope) = scope_for(arg) {
                    self.open_write(WriteTarget::Prompt(scope))?;
                } else {
                    anyhow::bail!("use /prompt [chat|profile|shared|rules|edit|use|clear]");
                }
            }
            "notes" => match arg {
                "" => self.open_write(WriteTarget::Notes)?,
                "edit" => self.open_editor = Some(Outside::Direct(WriteTarget::Notes)),
                "clear" => {
                    self.save_write_target(WriteTarget::Notes, String::new())
                        .await?
                }
                _ => anyhow::bail!("use /notes, /notes edit or /notes clear"),
            },
            "template" => {
                if arg.is_empty() {
                    let mut items: Vec<Item> = Config::prompt_presets(&self.paths)
                        .into_iter()
                        .map(|(n, _)| Item {
                            label: n.clone(),
                            detail: "insert".into(),
                            value: n,
                        })
                        .collect();
                    items.push(Item {
                        label: "New template…".into(),
                        detail: "save to prompts/".into(),
                        value: "\u{0}new".into(),
                    });
                    self.pick("Prompt templates", "template", items);
                } else if arg == "new" || arg.starts_with("new ") {
                    let name = arg.strip_prefix("new").map(str::trim).unwrap_or("");
                    if name.is_empty() {
                        self.prompt(
                            "New template name",
                            "Letters, digits, dots and dashes.",
                            "template-new",
                            "",
                            "",
                            false,
                        );
                    } else {
                        self.open_write(WriteTarget::Template(name.to_string()))?;
                    }
                } else {
                    let text = Config::read_preset(&self.paths, arg)?;
                    self.input.insert(text.trim_end());
                    self.draft_dirty = Some(Instant::now());
                    self.focus = Focus::Input;
                    self.say(format!("Inserted template {arg}"));
                }
            }
            "personality" => {
                let now = self.personality_name();
                let (sub, rest) = arg
                    .split_once(' ')
                    .map_or((arg, ""), |(a, b)| (a, b.trim()));
                match (sub, rest) {
                    ("", _) => {
                        let mut items: Vec<Item> = Config::personality_names(&self.paths)
                            .into_iter()
                            .map(|n| Item {
                                label: if n == now {
                                    format!("{n}  (current)")
                                } else {
                                    n.clone()
                                },
                                detail: self.personality_about(&n),
                                value: n,
                            })
                            .collect();
                        items.push(Item {
                            label: "None".into(),
                            detail: "answers plainly".into(),
                            value: "off".into(),
                        });
                        items.push(Item {
                            label: "Open Personality Editor…".into(),
                            detail: "edit fields & character cards".into(),
                            value: "edit".into(),
                        });
                        items.push(Item {
                            label: "Import Character Card…".into(),
                            detail: "V1/V2/V3 .png or .json".into(),
                            value: "import".into(),
                        });
                        items.push(Item {
                            label: "New personality…".into(),
                            detail: "create a blank personality".into(),
                            value: "new".into(),
                        });
                        self.pick("Personality for this chat", "personality", items);
                    }
                    ("new", "") => self.prompt(
                        "New personality name",
                        "Letters, digits, dots and dashes.",
                        "personality-new",
                        "",
                        "",
                        false,
                    ),
                    ("new", name) => {
                        let file = Config::personality_file(name)?;
                        if !self.paths.config.join(&file).exists() {
                            Config::save_personality(
                                &self.paths,
                                name,
                                &crate::config::Personality::default(),
                            )?;
                        }
                        profiles::open_personality(self, Some(name));
                    }
                    ("edit", "") => {
                        profiles::open_personality(self, (!now.is_empty()).then_some(now.as_str()))
                    }
                    ("edit", name) => {
                        Config::personality_file(name)?;
                        profiles::open_personality(self, Some(name));
                    }
                    ("import", "") => profiles::open_personality_import(self),
                    ("import", raw_path) => {
                        let cleaned = crate::model::clean_path(raw_path);
                        profiles::import_card_from_path(self, &expand(&cleaned), None)?;
                    }
                    ("export", "") if now.is_empty() => {
                        anyhow::bail!("use /personality export NAME PATH")
                    }
                    ("export", "") => {
                        let suggested = format!("~/Downloads/{now}.json");
                        self.prompt(
                            &format!("Export {now} as Character Card"),
                            "Writes a chara_card_v2 .json file.",
                            "personality-export",
                            &now,
                            &suggested,
                            false,
                        );
                    }
                    ("export", arg) => {
                        let (target, raw_path) = match arg.split_once(' ') {
                            Some((n, p)) => (n.trim().to_string(), p.trim()),
                            None if !now.is_empty() => (now.clone(), arg),
                            None => anyhow::bail!("use /personality export NAME PATH"),
                        };
                        let cleaned = crate::model::clean_path(raw_path);
                        let out_path = std::path::absolute(expand(&cleaned))?;
                        if out_path
                            .extension()
                            .is_some_and(|e| e.eq_ignore_ascii_case("png"))
                        {
                            anyhow::bail!("use a .json filename for Character Card export");
                        }
                        let p = Config::personality(&self.paths, &target)?;
                        let json = crate::character::export_card_v2_json(&target, &p)?;
                        if let Some(parent) = out_path.parent() {
                            std::fs::create_dir_all(parent)?;
                        }
                        crate::config::write_private(&out_path, json.as_bytes())?;
                        self.say(format!(
                            "Exported {target} to {}",
                            view::tilde(&out_path.display().to_string())
                        ));
                    }
                    ("delete", "") if now.is_empty() => {
                        anyhow::bail!("use /personality delete NAME")
                    }
                    ("delete", target) => {
                        let target = if target.is_empty() {
                            now
                        } else {
                            target.to_string()
                        };
                        Config::personality(&self.paths, &target)?;
                        self.prompt(&format!("Delete personality {target}?"), "Removes the file and clears it from all chats. Type delete to confirm.", "personality-delete", &target, "", false);
                    }
                    ("default", name) => {
                        let name = match name {
                            "" => now,
                            "off" => String::new(),
                            name => name.into(),
                        };
                        if !name.is_empty() {
                            Config::personality(&self.paths, &name)?;
                        }
                        Config::set(
                            &self.paths,
                            "config.toml",
                            &["session", "default_personality"],
                            toml::Value::String(name.clone()),
                        )?;
                        self.reload_config()?;
                        self.say(if name.is_empty() {
                            "New chats answer plainly".into()
                        } else {
                            format!("New chats start with {name}")
                        });
                    }
                    (name, "") => {
                        let name = if name == "off" { "" } else { name };
                        if !name.is_empty() {
                            Config::personality(&self.paths, name)?;
                        }
                        let id = self.ensure_session().await?;
                        let said = if name.is_empty() {
                            "This chat answers plainly".into()
                        } else {
                            format!("{name} answers from the next reply")
                        };
                        self.send(
                            "session.update",
                            json!({"session": id, "personality": name}),
                            &said,
                        );
                    }
                    _ => anyhow::bail!(
                        "use /personality [NAME|new|edit|import|export|delete|default|off]"
                    ),
                }
            }
            "verbosity" => {
                let name = self.personality_name();
                anyhow::ensure!(
                    !name.is_empty(),
                    "choose a personality first with /personality"
                );
                let next = match (arg, Config::personality(&self.paths, &name)?.verbosity) {
                    ("", Verbosity::Low) | ("medium", _) => Verbosity::Medium,
                    ("", Verbosity::Medium) | ("high", _) => Verbosity::High,
                    ("", Verbosity::High) | ("low", _) => Verbosity::Low,
                    _ => anyhow::bail!("use /verbosity low, medium or high"),
                };
                Config::set(
                    &self.paths,
                    &Config::personality_file(&name)?,
                    &["verbosity"],
                    toml::Value::String(next.name().into()),
                )?;
                self.say(format!(
                    "{name} has {} verbosity from the next reply",
                    next.name()
                ));
            }
            "skill" if arg.is_empty() => {
                let items: Vec<Item> = self
                    .skills()
                    .into_iter()
                    .map(|s| Item {
                        label: s.name.clone(),
                        detail: s.about,
                        value: s.name,
                    })
                    .collect();
                if items.is_empty() {
                    self.say(NO_SKILLS);
                } else {
                    self.pick("Use a skill", "skill", items);
                }
            }
            "skill" => {
                let (name, message) = arg
                    .split_once(char::is_whitespace)
                    .map_or((arg, ""), |(n, m)| (n, m.trim()));
                let text = self
                    .skills()
                    .into_iter()
                    .find(|s| s.name == name)
                    .with_context(|| format!("there is no skill called {name}"))?
                    .text()?;
                let label = format!("skill {name}");
                self.chips.push(Chip {
                    label: label.clone(),
                    tokens: crate::context::rough_tokens(&text),
                    parts: vec![Part::Document { name: label, text }],
                    path: None,
                });
                self.focus = Focus::Input;
                if message.is_empty() {
                    self.say(format!("The skill {name} goes with your next message"));
                } else {
                    self.input.set(message.into());
                    Box::pin(self.submit_inner(false)).await?;
                }
            }
            "skills" => {
                let skills: Vec<_> = self.skills().into_iter().filter(|s| !s.manual).collect();
                if skills.is_empty() {
                    self.say(NO_SKILLS);
                } else {
                    let on = skills
                        .iter()
                        .enumerate()
                        .filter(|(_, s)| !self.cfg.skills.off.contains(&s.name))
                        .map(|(i, _)| i)
                        .collect();
                    let items = skills
                        .into_iter()
                        .map(|s| Item {
                            label: s.name.clone(),
                            detail: s.about,
                            value: s.name,
                        })
                        .collect();
                    self.pick_multi("Skills the model knows about", "skills", items, on);
                }
            }
            "extensions" if arg.is_empty() => {
                self.pick(
                    "Extensions (loading the store)",
                    "extension",
                    self.extension_items(),
                );
                let (cfg, done) = (self.cfg.clone(), self.done.clone());
                tokio::spawn(async move {
                    let _ = done.send(super::Done::Store(extensions::store(&cfg).await));
                });
            }
            "extensions" => {
                let here = extensions::installed(&self.paths)
                    .into_iter()
                    .find(|e| e.id == arg);
                let there = self.store.iter().find(|e| e.id == arg);
                let e = there.or(here.as_ref()).with_context(|| {
                    format!("no extension called {arg}; /extensions loads the list")
                })?;
                let mut items = Vec::new();
                let mut row = |label: String, detail: &str, value: String| {
                    items.push(Item {
                        label,
                        detail: detail.into(),
                        value,
                    })
                };
                match (&here, there) {
                    (None, Some(_)) => row("Install".into(), &e.about, format!("add {arg}")),
                    (Some(h), Some(t)) if h.files != t.files => row(
                        format!("Update {} to {}", h.version, t.version),
                        &e.about,
                        format!("add {arg}"),
                    ),
                    _ => {}
                }
                if here.is_some() {
                    row(
                        "Remove".into(),
                        "files you changed stay",
                        format!("remove {arg}"),
                    );
                }
                e.files
                    .keys()
                    .for_each(|f| row(f.clone(), "read it", format!("show {arg} {f}")));
                let title = format!("{} {} by {}, {}", e.name, e.version, e.author, e.license);
                self.pick(&title, "extension-card", items);
            }
            "context" => {
                let info = self.client.call("context", json!({"session": id, "profile": self.profile_name(), "scope": self.reach()})).await?;
                self.overlay = Overlay::Text {
                    title: "Context breakdown".into(),
                    text: format_context(&info),
                    scroll: 0,
                };
            }
            "compare" => {
                let sid = id.context("no chat is open")?;
                let target = self
                    .selected()
                    .map(|m| m.id.clone())
                    .or_else(|| {
                        self.view
                            .as_ref()
                            .and_then(|v| v.messages.last())
                            .map(|m| m.id.clone())
                    })
                    .context("no reply to compare yet")?;
                if arg.is_empty() {
                    let now = self.profile_name();
                    let items = Config::profile_names(&self.paths)
                        .into_iter()
                        .map(|n| {
                            let detail = Config::profile(&self.paths, &n).map_or_else(
                                |e| format!("{e:#}"),
                                |p| format!("{:?}, {}", p.engine, view::tokens(p.ctx)),
                            );
                            Item {
                                label: if n == now {
                                    format!("{n}  (current)")
                                } else {
                                    n.clone()
                                },
                                detail,
                                value: n,
                            }
                        })
                        .collect();
                    self.pick("Compare with profile", "compare", items);
                } else {
                    Config::profile(&self.paths, arg)?;
                    self.send("regenerate", json!({"session": sid, "message": target, "profile": arg, "scope": self.reach()}), &format!("Comparing with {arg}"));
                }
            }
            "undo" => {
                let sid = id.context("no chat is open")?;
                let call_id = if self.focus == Focus::Transcript {
                    self.selected().and_then(|m| {
                        m.parts.iter().find_map(|p| match p {
                            Part::ToolResult { id, name, .. }
                                if matches!(name.as_str(), "write_file" | "edit_file") =>
                            {
                                Some(id.clone())
                            }
                            _ => None,
                        })
                    })
                } else {
                    None
                };
                let res = self
                    .client
                    .call("undo", json!({"session": sid, "call_id": call_id}))
                    .await?;
                let path = view::tilde(res["path"].as_str().unwrap_or(""));
                let action = if res["action"] == "removed" {
                    "Removed"
                } else {
                    "Restored"
                };
                self.say(format!("{action} {path}"));
            }
            "find" => {
                if arg.is_empty() {
                    self.prompt(
                        "Find in this chat",
                        "Enter highlights matches, empty clears",
                        "find",
                        "",
                        &self.find_query.clone(),
                        false,
                    );
                } else {
                    self.find_query = arg.to_string();
                    view::layout(self, self.areas.transcript.width.max(20) as usize);
                    self.update_find(Some((self.cursor, true)));
                    if self.find_hits.is_empty() {
                        // Reveal folded sections containing the match, then rescan.
                        let q = arg.to_lowercase();
                        let mut opened = false;
                        if let Some(v) = &self.view {
                            for m in &v.messages {
                                for (i, p) in m.parts.iter().enumerate() {
                                    let hay = match p {
                                        Part::Reasoning { text, .. }
                                        | Part::Document { text, .. }
                                        | Part::ToolResult { text, .. } => text.as_str(),
                                        _ => continue,
                                    };
                                    if hay.to_lowercase().contains(&q) {
                                        self.folds.insert(format!("{}/{i}", m.id), true);
                                        opened = true;
                                    }
                                }
                            }
                        }
                        if opened {
                            view::layout(self, self.areas.transcript.width.max(20) as usize);
                            self.update_find(Some((self.cursor, true)));
                        }
                    }
                    if let Some(&(row, _, _)) = self.find_hits.get(self.find_index) {
                        self.focus = Focus::Transcript;
                        self.move_cursor(row);
                        self.say(format!(
                            "Match {} of {}",
                            self.find_index + 1,
                            self.find_hits.len()
                        ));
                    } else {
                        self.say(format!("No matches for {arg:?}"));
                    }
                }
            }
            "find-next" | "find-prev" => {
                if self.find_hits.is_empty() {
                    self.say("Use /find or f first");
                } else {
                    let len = self.find_hits.len();
                    self.find_index = if name == "find-next" {
                        (self.find_index + 1) % len
                    } else {
                        (self.find_index + len - 1) % len
                    };
                    let row = self.find_hits[self.find_index].0;
                    self.move_cursor(row);
                    self.say(format!("Match {} of {len}", self.find_index + 1));
                }
            }
            "open-link" => {
                if !self.open_link_at(self.cursor) {
                    self.say("No link on this line");
                }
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
            "help" => {
                self.overlay = Overlay::Text {
                    title: "Keys".into(),
                    text: view::help(self),
                    scroll: 0,
                }
            }
            "palette" => {
                let mut items: Vec<Item> = Vec::new();
                for a in ACTIONS
                    .iter()
                    .filter(|a| a.name != "palette" && a.scope != Scope::Sidebar)
                {
                    if ["up", "down", "top", "bottom", "page-up", "page-down"].contains(&a.name)
                        || items.iter().any(|i| i.value == a.name)
                    {
                        continue;
                    }
                    let key = self.keymap.key_for(a.scope, a.name);
                    items.push(Item {
                        label: format!("{}  {}", a.name, a.about),
                        detail: key,
                        value: a.name.into(),
                    });
                }
                self.pick("Commands", "palette", items);
            }
            "new" => {
                self.save_draft().await;
                self.view = None;
                self.input.take();
                self.history.reset();
                self.chips.clear();
                self.editing = None;
                (self.focus, self.follow) = (Focus::Input, true);
                self.profile = Config::resolve_profile(&self.paths, &self.profile);
                self.forget_live();
                self.find_query.clear();
                self.find_hits.clear();
                self.find_index = 0;
                self.ctx = Config::profile(&self.paths, &self.profile).map_or(0, |p| p.ctx);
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
                    Some((path, extra)) if !whole.exists() => {
                        self.attach(&expand(path.trim_matches(['"', '\''])), extra)
                            .await?
                    }
                    _ => self.attach(&whole, "").await?,
                }
            }
            "paste" => {
                match tokio::task::spawn_blocking(clipboard::read).await? {
                    Clip::Files(paths) => {
                        for path in paths {
                            self.attach(&path, "").await?;
                        }
                    }
                    Clip::Image(data) => {
                        let id = self.ensure_session().await?;
                        self.attach_call("clipboard image".into(), String::new(), json!({"session": id, "name": "clipboard.png", "data": B64.encode(data)}));
                    }
                    Clip::Text(text) => self.paste_attach(text).await?,
                    Clip::Empty => self.say("The clipboard is empty"),
                }
            }
            "paste-path" => {
                match tokio::task::spawn_blocking(clipboard::read).await? {
                    Clip::Files(paths) => {
                        self.paste_location(super::select::format_paths(&paths));
                    }
                    Clip::Text(text) => {
                        let paths = super::select::pasted_paths(&text);
                        if !paths.is_empty() {
                            self.paste_location(super::select::format_paths(&paths));
                        } else {
                            self.paste_location(text);
                        }
                    }
                    Clip::Image(_) => self.say("Clipboard holds an image (use Ctrl+V to attach)"),
                    Clip::Empty => self.say("The clipboard is empty"),
                }
            }
            "preview" => self.open_media_preview(),
            "screenshot" => {
                let data = tokio::task::spawn_blocking(clipboard::screenshot).await??;
                let id = self.ensure_session().await?;
                self.attach_call(
                    "screenshot".into(),
                    String::new(),
                    json!({"session": id, "name": "screenshot.png", "data": B64.encode(data)}),
                );
            }
            "model" if arg.is_empty() => {
                let names = Config::profile_names(&self.paths);
                if names.is_empty() {
                    self.say(
                        "No model profiles yet. Press Ctrl+P and n to add one from a model file",
                    );
                } else {
                    let now = self.profile_name();
                    let items = names
                        .into_iter()
                        .map(|n| {
                            let detail = Config::profile(&self.paths, &n).map_or_else(
                                |e| format!("{e:#}"),
                                |p| format!("{:?}, {}", p.engine, view::tokens(p.ctx)),
                            );
                            Item {
                                label: if n == now {
                                    format!("{n}  (current)")
                                } else {
                                    n.clone()
                                },
                                detail,
                                value: n,
                            }
                        })
                        .collect();
                    self.pick("Model profile", "model", items);
                }
            }
            "model" => self.select_profile(arg, true)?,
            "think" => {
                let next = match (arg, self.view.as_ref().map(|v| v.session.think.as_str())) {
                    ("", Some("high")) => "low",
                    ("", Some("low")) => "off",
                    ("", _) => "high",
                    (arg, _) => arg,
                };
                if !matches!(next, "high" | "low" | "off") {
                    anyhow::bail!("use /think high, low or off");
                }
                let id = self.ensure_session().await?;
                self.send(
                    "session.update",
                    json!({"session": id, "think": next}),
                    &format!("Thinking: {next}"),
                );
            }
            "compact" if arg.is_empty() => self.send(
                "compact",
                json!({"session": id.context("no chat is open")?}),
                "",
            ),
            "compact" => {
                let on = match arg {
                    "on" => true,
                    "off" => false,
                    _ => anyhow::bail!("use /compact, /compact on or /compact off"),
                };
                let text = if on {
                    "This chat compacts by itself"
                } else {
                    "Only /compact shortens this chat now"
                };
                self.send(
                    "session.update",
                    json!({"session": id.context("no chat is open")?, "auto_compact": on}),
                    text,
                );
            }
            "summary" => {
                let found = self
                    .view
                    .as_ref()
                    .and_then(|v| v.compactions.iter().rev().find(|c| c.kind == "summary"));
                let text = found.map_or(
                    "Nothing has been summarised in this chat.".to_string(),
                    |c| c.summary.clone(),
                );
                self.overlay = Overlay::Text {
                    title: "Summary of older turns".into(),
                    text,
                    scroll: 0,
                };
            }
            "tools" => {
                let list = self
                    .client
                    .call("tools", json!({"scope": self.reach()}))
                    .await?;
                let row = |t: &Value| {
                    let about = t["about"]
                        .as_str()
                        .unwrap_or("")
                        .lines()
                        .next()
                        .unwrap_or("");
                    format!(
                        "{:<16} {:<6} {about}\n",
                        t["name"].as_str().unwrap_or(""),
                        t["permission"].as_str().unwrap_or("")
                    )
                };
                let text = list.as_array().into_iter().flatten().map(row).collect();
                self.overlay = Overlay::Text {
                    title: format!(
                        "Tools in {} mode",
                        format!("{:?}", self.mode).to_lowercase()
                    ),
                    text,
                    scroll: 0,
                };
            }
            "export" | "import" if arg.is_empty() => {
                self.say(format!("Add a file name: /{name} ~/chat.age"))
            }
            "export" => {
                id.context("no chat is open")?;
                let path = std::path::absolute(expand(arg))?.display().to_string();
                if path.ends_with(".md") || path.ends_with(".json") {
                    self.prompt(
                        "Write a readable file?",
                        "Anyone who gets it can read it. Type yes to continue.",
                        "export-plain",
                        &path,
                        "",
                        false,
                    );
                } else {
                    self.prompt(
                        "Passphrase for the export",
                        "You need it to import the file again.",
                        "export",
                        &path,
                        "",
                        true,
                    );
                }
            }
            "import" => {
                let path = std::path::absolute(expand(arg))?.display().to_string();
                self.prompt(
                    "Passphrase of the file",
                    "Leave it empty for a readable export.",
                    "import",
                    &path,
                    "",
                    true,
                );
            }
            "theme" if arg.is_empty() => {
                let items = theme::names(&self.paths)
                    .into_iter()
                    .map(|n| {
                        let desc = theme::describe(&n);
                        let detail = if n == self.theme_name {
                            format!("{desc} · current")
                        } else {
                            desc.to_string()
                        };
                        Item {
                            label: n.clone(),
                            detail,
                            value: n,
                        }
                    })
                    .collect();
                self.pick("Theme", "theme", items);
            }
            "theme" => self.picked("theme", arg.into()).await?,
            "rename" => {
                let title = self
                    .view
                    .as_ref()
                    .context("no chat is open")?
                    .session
                    .title
                    .clone();
                if arg.is_empty() {
                    self.prompt(
                        "Rename this chat",
                        "Enter saves, Esc cancels",
                        "rename",
                        "",
                        &title,
                        false,
                    );
                } else {
                    self.answered("rename", "", arg.into()).await?;
                }
            }
            "tag" => {
                let tags: Vec<&str> = arg
                    .split_whitespace()
                    .map(|t| t.trim_start_matches('#'))
                    .collect();
                self.send(
                    "session.update",
                    json!({"session": id.context("no chat is open")?, "tags": tags}),
                    "Tags saved; filter the list by tag with /",
                );
            }
            "star" | "archive" => {
                let s = &self.view.as_ref().context("no chat is open")?.session;
                let params = if name == "star" {
                    json!({"session": s.id, "pinned": !s.pinned})
                } else {
                    json!({"session": s.id, "archived": !s.archived})
                };
                self.send("session.update", params, "");
            }
            "delete" => {
                id.context("no chat is open")?;
                self.prompt(
                    "Delete this chat and its files?",
                    "This cannot be undone. Type delete to confirm.",
                    "delete",
                    "",
                    "",
                    false,
                );
            }
            "tree" => {
                let all: Vec<Message> = self
                    .client
                    .get(
                        "session.tree",
                        json!({"session": id.context("no chat is open")?}),
                    )
                    .await?;
                let current: HashSet<String> = self
                    .view
                    .iter()
                    .flat_map(|v| v.messages.iter().map(|m| m.id.clone()))
                    .collect();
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
                let to = if name == "next-message" {
                    at + 1
                } else {
                    at.saturating_sub(1)
                };
                if let Some(row) = self.rows.start_of(to) {
                    self.move_cursor(row);
                }
            }
            "select" => {
                self.select = if self.select.is_some() {
                    None
                } else {
                    self.column = 0;
                    Some((self.cursor, 0))
                }
            }
            "copy" | "copy-plain" => {
                if let Some(text) = self.selected_text() {
                    self.clear_selection();
                    self.copy(text, "selection");
                    return Ok(());
                }
                let at = self.rows.message_at(self.cursor);
                let codes = self
                    .rows
                    .blocks
                    .iter()
                    .find(|b| b.message == at && at.is_some())
                    .map(|b| b.doc.codes.clone())
                    .unwrap_or_default();
                if let Some(n) = number {
                    if name == "copy-plain" {
                        self.copy(codes.join("\n\n"), "all code");
                    } else {
                        let code = n
                            .checked_sub(1)
                            .and_then(|i| codes.get(i))
                            .with_context(|| {
                                format!("this message has {} code blocks", codes.len())
                            })?
                            .clone();
                        self.copy(code, &format!("block {n}"));
                    }
                } else if let Some(text) = self.selected().map(Message::text) {
                    let plain = || {
                        let mut rows = view::Rows::default();
                        rows.add(Rc::new(view::Block_ {
                            doc: markdown::render(&text, 10_000, &self.theme, false),
                            message: None,
                        }));
                        text_between(
                            &rows,
                            (0, 0),
                            (rows.total.saturating_sub(1), usize::MAX - 1),
                        )
                    };
                    let text = if name == "copy-plain" { plain() } else { text };
                    self.copy(text, "message");
                }
            }
            "thinking" => {
                self.show_thinking = !self.show_thinking;
                self.folds.remove("live");
                for m in self.view.iter().flat_map(|v| &v.messages) {
                    for (i, _) in m
                        .parts
                        .iter()
                        .enumerate()
                        .filter(|(_, p)| matches!(p, Part::Reasoning { .. }))
                    {
                        self.folds.remove(&format!("{}/{i}", m.id));
                    }
                }
                self.say(if self.show_thinking {
                    "Thinking stays open"
                } else {
                    "Thinking is folded; the newest lines show while it thinks"
                });
            }
            "expand" => {
                if !self.toggle(self.cursor) && !self.open_media_at_row(self.cursor) {
                    self.say("There is nothing to open in this message");
                }
            }
            "edit" => {
                let m = self
                    .selected()
                    .filter(|m| m.role == Role::User)
                    .context("only your own messages can be edited")?
                    .clone();
                // Attachments carry over as one chip that can be removed.
                let typed = matches!(m.parts.last(), Some(Part::Text { .. }));
                let kept: Vec<Part> = m.parts[..m.parts.len() - usize::from(typed)].to_vec();
                self.input
                    .set(if let Some(Part::Text { text }) = m.parts.last() {
                        text.clone()
                    } else {
                        String::new()
                    });
                self.history.reset();
                self.chips.clear();
                if !kept.is_empty() {
                    self.chips.push(Chip {
                        label: "its attachments".into(),
                        tokens: crate::media::parts_tokens(&kept),
                        parts: kept,
                        path: None,
                    });
                }
                (self.editing, self.focus) = (Some(m.id), Focus::Input);
            }
            "regenerate" => {
                let m = self.selected().context("select a reply first")?.id.clone();
                self.send(
                    "regenerate",
                    json!({"session": id, "message": m, "scope": self.reach()}),
                    "",
                );
            }
            "previous-branch" | "next-branch" => {
                let at = self
                    .rows
                    .message_at(self.cursor)
                    .context("select a message first")?;
                let v = self.view.as_ref().context("no chat is open")?;
                if v.messages.is_empty() {
                    anyhow::bail!("no messages in this chat");
                }
                let end = at.min(v.messages.len() - 1);
                let m = v.messages[..=end]
                    .iter()
                    .rev()
                    .find(|m| v.siblings.contains_key(&m.id))
                    .context("there is only one version here")?
                    .id
                    .clone();
                let step = if name == "next-branch" { 1 } else { -1 };
                self.send(
                    "session.sibling",
                    json!({"session": id, "message": m, "step": step}),
                    "",
                );
            }
            "branch" => {
                let m = self
                    .selected()
                    .context("select a message first")?
                    .id
                    .clone();
                self.send(
                    "session.branch",
                    json!({"session": id, "message": m}),
                    "The next message starts a new branch here",
                );
                self.focus = Focus::Input;
            }
            "pin" => {
                let (m, pinned) = self
                    .selected()
                    .map(|m| (m.id.clone(), m.pinned))
                    .context("select a message first")?;
                self.client
                    .call("message.pin", json!({"message": m, "pinned": !pinned}))
                    .await?;
                let _ = self.done.send(super::Done::Reload);
            }
            _ => self.fail(format!("there is no command /{name}")),
        }
        Ok(())
    }

    pub(super) fn open_link_at(&mut self, row: usize) -> bool {
        let Some((block, i)) = self.rows.locate(row) else {
            return false;
        };
        let r = &block.doc.rows[i];
        let text: String = r
            .line
            .spans
            .iter()
            .flat_map(|s| s.content.chars())
            .collect();
        let url = r
            .link
            .and_then(|idx| block.doc.links.get(idx).cloned())
            .or_else(|| super::select::url_in_text(&text));
        let Some(url) = url.filter(|u| {
            (u.starts_with("http://") || u.starts_with("https://"))
                && !u.chars().any(char::is_whitespace)
        }) else {
            return false;
        };
        let headless = std::env::var_os("SSH_CONNECTION").is_some()
            || (std::env::var_os("WAYLAND_DISPLAY").is_none()
                && std::env::var_os("DISPLAY").is_none());
        if !headless
            && std::process::Command::new("xdg-open")
                .arg(&url)
                .stdin(std::process::Stdio::null())
                .stdout(std::process::Stdio::null())
                .stderr(std::process::Stdio::null())
                .spawn()
                .is_ok()
        {
            self.say(format!("Opened {url}"));
        } else {
            self.copy(url, "link");
        }
        true
    }
}

fn format_context(v: &Value) -> String {
    let n = |k: &str| v[k].as_u64().unwrap_or(0) as usize;
    let ctx = n("ctx").max(1);
    let used = n("used");
    let width = 44usize;
    let parts = [
        ("Base prompt", n("base_tokens"), '▓'),
        ("Global RULES.md", n("rules_global_tokens"), '▒'),
        ("Project rules", n("rules_project_tokens"), '░'),
        ("Prompt overhead", n("system_overhead_tokens"), '·'),
        ("Tool schemas", n("tools_tokens"), '▪'),
        ("Summary", n("summary_tokens"), '▤'),
        (
            "Pinned & notes",
            n("pinned_tokens") + n("notes_tokens"),
            '◆',
        ),
        ("Images", n("image_tokens"), '▧'),
        ("Recent turns", n("turn_tokens"), '█'),
    ];
    let mut bar = String::new();
    for (_, count, ch) in parts {
        if count > 0 {
            let cells = ((count as f64 / ctx as f64) * width as f64).round() as usize;
            bar.extend(std::iter::repeat_n(ch, cells.max(1)));
        }
    }
    let bar: String = bar.chars().take(width).collect();
    let pad = " ".repeat(width.saturating_sub(bar.chars().count()));
    let pct = used as f64 / ctx as f64 * 100.0;
    let mut out = format!(
        "Profile: {}    {} / {} ({pct:.1}%)\n[{bar}{pad}]\n\n",
        v["profile"].as_str().unwrap_or(""),
        view::tokens(used),
        view::tokens(ctx)
    );
    for (label, count, ch) in parts {
        let p = count as f64 / ctx as f64 * 100.0;
        out.push_str(&format!(
            "  {ch} {label:<18} {:>7} tok  ({p:4.1}%)\n",
            count
        ));
    }
    out.push_str(&format!(
        "\nPrompt source: {}\nTools active:  {}\nGlobal rules:  {}\n",
        v["prompt_source"].as_str().unwrap_or(""),
        n("tools_count"),
        if v["has_global_rules"] == true {
            "RULES.md loaded"
        } else {
            "none"
        },
    ));
    let proj: Vec<&str> = v["project_files"]
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(Value::as_str)
        .collect();
    out.push_str(&format!(
        "Project rules: {}\n",
        if proj.is_empty() {
            "none".into()
        } else {
            proj.join(", ")
        }
    ));
    out.push_str(&format!(
        "Messages:      {} active ({} trimmed), {} summarised",
        n("messages_active"),
        n("messages_cut"),
        n("summary_turns")
    ));
    out
}
