//! The list above the message box while a command is typed: what fits, and what it does.
use super::keys::{ACTIONS, Action, Scope};
use super::{App, Focus, Overlay, theme, view};
use crate::config::{Config, expand};
use std::path::Path;
use std::rc::Rc;

#[derive(Clone)]
pub struct Mention {
    pub from: usize,
    pub to: usize,
    pub path: String,
    pub is_dir: bool,
}

#[derive(Default)]
pub struct Hint {
    pub label: String,
    pub about: String,
    /// The message box after taking this hint.
    value: String,
    pub action: Option<&'static Action>,
    pub mention: Option<Mention>,
}

#[derive(Default)]
pub struct Hints {
    pub list: Vec<Hint>,
    /// The command that is being given its arguments.
    pub action: Option<&'static Action>,
    paths: bool,
    pub at_mention: bool,
}

/// Byte span `(at_byte, cursor, query)` when the cursor is inside an `@file` token.
pub fn at_mention(text: &str, cursor: usize) -> Option<(usize, usize, &str)> {
    if text.starts_with('/') || cursor > text.len() || !text.is_char_boundary(cursor) {
        return None;
    }
    let before = &text[..cursor];
    let at = before.rfind('@')?;
    if !text[..at]
        .chars()
        .next_back()
        .is_none_or(char::is_whitespace)
    {
        return None;
    }
    let query = &text[at + 1..cursor];
    if query.chars().any(char::is_whitespace) {
        return None;
    }
    Some((at, cursor, query))
}

/// "/word" is a command, "/etc/fstab" is not.
pub fn is_word(name: &str) -> bool {
    !name.is_empty() && name.chars().all(|c| c.is_ascii_alphabetic() || c == '-')
}

pub fn command(name: &str) -> Option<&'static Action> {
    ACTIONS
        .iter()
        .find(|a| a.scope == Scope::Global && a.name == name)
}

/// Commands that start with the text, then those that contain it. Without either, those whose description does.
fn commands(typed: &str) -> Vec<&'static Action> {
    let rank = |a: &Action| match () {
        _ if a.name == typed => Some(0),
        _ if a.name.starts_with(typed) => Some(1),
        _ if a.name.contains(typed) => Some(2),
        _ if typed.len() > 2 && a.about.to_lowercase().contains(typed) => Some(3),
        _ => None,
    };
    let mut found: Vec<(i32, &Action)> = ACTIONS
        .iter()
        .filter(|a| a.scope == Scope::Global && a.name != "palette")
        .filter_map(|a| Some((rank(a)?, a)))
        .collect();
    found.sort_by_key(|f| f.0);
    if found.first().is_some_and(|f| f.0 < 3) {
        found.retain(|f| f.0 < 3);
    }
    found.into_iter().map(|f| f.1).collect()
}

/// Files and folders that continue a path. Relative ones start in the working folder.
fn paths(typed: &str, folders_only: bool) -> Vec<(String, String)> {
    let typed = typed.trim_start_matches(['"', '\'']);
    if typed == "~" {
        return vec![("~/".into(), "folder".into())];
    }
    let (dir, start) = typed
        .rsplit_once('/')
        .map_or(("", typed), |(d, s)| (&typed[..=d.len()], s));
    let from = if dir.is_empty() {
        Path::new(".").to_path_buf()
    } else {
        expand(dir)
    };
    let mut found: Vec<(bool, String)> = std::fs::read_dir(from)
        .into_iter()
        .flatten()
        .flatten()
        .filter_map(|e| {
            let name = e.file_name().into_string().ok()?;
            let folder = e.path().is_dir();
            let fits = name.to_lowercase().starts_with(&start.to_lowercase())
                && (start.starts_with('.') || !name.starts_with('.'));
            (fits && (folder || !folders_only)).then_some((!folder, name))
        })
        .collect();
    found.sort();
    found.truncate(60);
    found
        .into_iter()
        .map(|(file, name)| {
            (
                format!("{dir}{name}{}", if file { "" } else { "/" }),
                if file { "file" } else { "folder" }.to_string(),
            )
        })
        .collect()
}

impl App {
    /// None when no command or `@file` mention is being typed, or after Esc.
    pub fn hints(&mut self) -> Option<Rc<Hints>> {
        if self.focus != Focus::Input
            || !matches!(self.overlay, Overlay::None)
            || self.approval().is_some()
        {
            self.hint_closed = false;
            return None;
        }
        let is_cmd = self.input.text.starts_with('/');
        let mention = (!is_cmd)
            .then(|| {
                at_mention(&self.input.text, self.input.cursor)
                    .map(|(a, b, q)| (a, b, q.to_string()))
            })
            .flatten();
        if !is_cmd && mention.is_none() {
            self.hint_closed = false;
            return None;
        }
        if let Some((from, to, ref q)) = mention {
            if self.hint_for.0 != self.input.text || self.hint_for.1 != self.input.cursor {
                (self.hint_closed, self.hint_for) =
                    (false, (self.input.text.clone(), self.input.cursor));
                if self.workspace_files.as_ref().is_none_or(|(dir, at, _)| {
                    dir != &self.cwd || at.elapsed() > std::time::Duration::from_secs(15)
                }) {
                    let files = super::select::files_below(&self.cwd, 5_000);
                    self.workspace_files =
                        Some((self.cwd.clone(), std::time::Instant::now(), files));
                }
                let list: Vec<Hint> = if q.contains('/') || q.starts_with('~') {
                    paths(q, false)
                        .into_iter()
                        .map(|(p, kind)| {
                            let is_dir = kind == "folder";
                            Hint {
                                label: format!("@{p}"),
                                about: kind,
                                value: p.clone(),
                                action: None,
                                mention: Some(Mention {
                                    from,
                                    to,
                                    path: p,
                                    is_dir,
                                }),
                            }
                        })
                        .collect()
                } else {
                    let items: Vec<super::Item> = self
                        .workspace_files
                        .as_ref()
                        .into_iter()
                        .flat_map(|(_, _, fs)| fs.iter())
                        .map(|f| super::Item {
                            label: f.clone(),
                            detail: "file".into(),
                            value: f.clone(),
                        })
                        .collect();
                    let matched = super::select::fuzzy(q, &items);
                    matched
                        .into_iter()
                        .take(30)
                        .map(|i| {
                            let p = items[i].value.clone();
                            Hint {
                                label: format!("@{p}"),
                                about: "file".into(),
                                value: p.clone(),
                                action: None,
                                mention: Some(Mention {
                                    from,
                                    to,
                                    path: p,
                                    is_dir: false,
                                }),
                            }
                        })
                        .collect()
                };
                self.hint_index = (!list.is_empty()).then_some(0);
                self.hint = Rc::new(Hints {
                    list,
                    at_mention: true,
                    ..Default::default()
                });
            }
            return (!self.hint_closed).then(|| self.hint.clone());
        }
        if self.hint_for.0 != self.input.text || self.hint_for.1 != self.input.cursor {
            (self.hint_closed, self.hint_for) =
                (false, (self.input.text.clone(), self.input.cursor));
            let hints = self.find_hints();
            let typed = self.input.text.split_once(' ').map(|t| t.1.trim());
            // What is marked runs with Enter, so nothing is marked until the user has said what they want.
            let marked =
                hints.action.is_none() || (!hints.paths && typed.is_some_and(|t| !t.is_empty()));
            self.hint_index = (marked && !hints.list.is_empty()).then_some(0);
            self.hint = Rc::new(hints);
        }
        let text = &self.input.text[1..];
        let first = text.split(' ').next().unwrap_or("");
        let done = self.hint.action.is_some_and(|a| a.args.is_empty());
        (!self.hint_closed && !done && !text.contains('\n') && (text.is_empty() || is_word(first)))
            .then(|| self.hint.clone())
    }

    fn find_hints(&self) -> Hints {
        let text = &self.input.text[1..];
        let Some((name, rest)) = text.split_once(' ') else {
            let list = commands(&text.to_lowercase()).into_iter().map(|a| Hint {
                label: format!("/{}", a.name),
                about: a.about.into(),
                value: format!("/{}", a.name),
                action: Some(a),
                mention: None,
            });
            return Hints {
                list: list.collect(),
                ..Default::default()
            };
        };
        let Some(action) = command(name) else {
            return Hints::default();
        };
        let rest = rest.trim_start();
        let fixed = |list: &[(&str, &str)]| -> Vec<(String, String)> {
            list.iter()
                .map(|(a, b)| (a.to_string(), b.to_string()))
                .collect()
        };
        let profiles = || {
            Config::profile_names(&self.paths)
                .into_iter()
                .map(|n| {
                    let about = Config::profile(&self.paths, &n).map_or_else(
                        |e| format!("{e:#}"),
                        |p| format!("{}, {} context", p.engine.name(), view::tokens(p.ctx)),
                    );
                    (n, about)
                })
                .collect::<Vec<_>>()
        };
        let presets = || {
            Config::prompt_presets(&self.paths)
                .into_iter()
                .map(|(n, _)| (n, "template".to_string()))
                .collect::<Vec<_>>()
        };
        let people = || Config::personality_names(&self.paths);
        let mut found = match name {
            "personality" => match rest.split_once(' ') {
                Some((word @ ("edit" | "delete" | "export"), _)) => people()
                    .into_iter()
                    .map(|n| (format!("{word} {n}"), self.personality_about(&n)))
                    .collect(),
                Some(("default", _)) => {
                    let mut v: Vec<_> = people()
                        .into_iter()
                        .map(|n| (format!("default {n}"), self.personality_about(&n)))
                        .collect();
                    v.push(("default off".into(), "new chats answer plainly".into()));
                    v
                }
                _ => {
                    let mut v: Vec<_> = people()
                        .into_iter()
                        .map(|n| (n.clone(), self.personality_about(&n)))
                        .collect();
                    v.extend(fixed(&[
                        ("off", "answer plainly in this chat"),
                        ("new", "create a new personality"),
                        ("edit", "open the Personality & Card editor"),
                        ("import", "import a V1/V2/V3 .png or .json card"),
                        ("export", "export as a chara_card_v2 .json file"),
                        ("delete", "delete a personality across all chats"),
                        ("default", "set the default for new chats"),
                    ]));
                    v
                }
            },
            "verbosity" => fixed(&[
                ("low", "a light touch, short replies"),
                ("medium", "in character, as long as the task needs"),
                ("high", "vivid, with comments on every step"),
            ]),
            "extensions" => self
                .extension_items()
                .into_iter()
                .map(|i| (i.value, i.detail))
                .collect(),
            "skill" => self
                .skills()
                .into_iter()
                .map(|s| (s.name, s.about))
                .collect(),
            "mode" => fixed(&[
                ("default", "asks before it changes anything"),
                ("plan", "looks at everything, changes nothing"),
                ("yeet", "full access, never asks"),
            ]),
            "think" => fixed(&[
                ("high", "as long as the profile allows"),
                ("low", "briefly"),
                ("off", "answers straight away, with the direct sampling"),
            ]),
            "compact" => fixed(&[
                ("on", "shorten this chat by itself when it gets long"),
                ("off", "only when you run /compact"),
            ]),
            "go" => fixed(&[("yeet", "full access, without asking for each change")]),
            "theme" => theme::names(&self.paths)
                .into_iter()
                .map(|n| (n, String::new()))
                .collect(),
            "settings" => fixed(&[
                (
                    "appearance",
                    "theme, transparency, images, motion, send key, copy, bell, editor",
                ),
                (
                    "chats",
                    "default profile/personality, compaction, system prompts",
                ),
                (
                    "cleanup",
                    "bulk delete selected, archived, unpinned, or all chats",
                ),
                ("security", "unlock method, idle lock, clipboard clearing"),
                (
                    "tools",
                    "roots, deny list, limits, skills, store, tool permissions",
                ),
                ("web", "SearXNG, Firecrawl, video frames and Whisper"),
                (
                    "rea",
                    "native REA reverse-engineering tools, pack, catalog and Ghidra",
                ),
                ("engines", "model folders and engine binaries"),
                ("mcp", "configured stdio MCP servers"),
            ]),
            "rea" => {
                let mut v = fixed(&[
                    ("on", "enable native REA tools"),
                    ("off", "disable native REA tools"),
                    ("hot-cold", "load REA tools on demand"),
                    ("full", "advertise all selected REA tools upfront"),
                ]);
                v.extend(
                    crate::rea::PACKS
                        .iter()
                        .filter(|(p, _)| *p != "custom")
                        .map(|(p, about)| (p.to_string(), format!("enable REA with {about}"))),
                );
                v
            }
            "model" | "compare" => profiles(),
            "prompt" if rest.starts_with("use ") => presets()
                .into_iter()
                .map(|(n, a)| (format!("use {n}"), a))
                .collect(),
            "prompt" if rest.starts_with("edit ") => fixed(&[
                ("edit chat", "this chat override in external editor"),
                ("edit profile", "profile prompt in external editor"),
                ("edit shared", "shared prompt in external editor"),
                ("edit rules", "RULES.md in external editor"),
            ]),
            "prompt" => fixed(&[
                ("chat", "override the prompt for this chat only"),
                ("profile", "edit this profile's prompt"),
                ("shared", "edit the shared prompt"),
                ("rules", "edit RULES.md"),
                ("edit", "open directly in external editor"),
                ("use", "apply a saved template to this chat"),
                ("clear", "clear this chat's prompt override"),
            ]),
            "notes" => fixed(&[
                ("edit", "open chat notes in external editor"),
                ("clear", "empty chat notes"),
            ]),
            "template" => {
                let mut v = vec![("new".into(), "save a new template".into())];
                v.extend(presets());
                v
            }
            "attach" | "import" | "export" => paths(rest, false),
            "cd" | "allow" => paths(rest, true),
            _ => vec![],
        };
        // Enter takes the first one, so what was typed in full comes before names that only contain it.
        found.sort_by_key(|(v, _)| v != rest);
        let is_path = ["attach", "import", "export", "cd", "allow"].contains(&name);
        let list = found
            .into_iter()
            .filter(|(v, _)| is_path || v.to_lowercase().contains(&rest.to_lowercase()))
            .map(|(v, about)| Hint {
                value: format!("/{name} {v}"),
                label: v,
                about,
                action: None,
                mention: None,
            });
        Hints {
            list: list.collect(),
            action: Some(action),
            paths: is_path,
            at_mention: false,
        }
    }

    pub fn move_hint(&mut self, down: bool) -> bool {
        let count = self.hints().map_or(0, |h| h.list.len());
        if count == 0 {
            return false;
        }
        self.hint_index = Some(match (self.hint_index, down) {
            (None, true) => 0,
            (Some(i), true) if i + 1 < count => i + 1,
            (Some(_), true) => 0,
            (None | Some(0), false) => count - 1,
            (Some(i), false) => i - 1,
        });
        true
    }

    /// Tab: write out the marked hint.
    pub fn complete(&mut self) -> bool {
        let Some(hints) = self.hints() else {
            return false;
        };
        if let Some(hint) = hints.list.get(self.hint_index.unwrap_or(0)) {
            let more = hint.action.is_some_and(|a| !a.args.is_empty());
            self.input
                .set(format!("{}{}", hint.value, if more { " " } else { "" }));
        }
        true
    }

    /// Enter: put the marked hint in the message box. True if it still needs an argument.
    pub fn take_hint(&mut self) -> bool {
        let Some(hints) = self.hints() else {
            return false;
        };
        let Some(hint) = self.hint_index.and_then(|i| hints.list.get(i)) else {
            return false;
        };
        let needs = hint.action.is_some_and(|a| a.args.starts_with('<'));
        self.input
            .set(format!("{}{}", hint.value, if needs { " " } else { "" }));
        needs
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn commands_rank_and_paths_complete() {
        let names = |t: &str| commands(t).iter().map(|a| a.name).collect::<Vec<_>>();
        assert_eq!(names("mode"), ["mode", "model"]);
        assert_eq!(names("ye"), ["yeet"]);
        assert!(
            names("zzz").is_empty() && names("folder").contains(&"cd"),
            "descriptions are searched too"
        );
        assert!(is_word("panic-lock") && !is_word("etc/fstab") && !is_word("1"));

        let dir = tempfile::tempdir().unwrap();
        std::fs::create_dir(dir.path().join("Sub")).unwrap();
        for f in ["sun.txt", ".secret"] {
            std::fs::write(dir.path().join(f), "").unwrap();
        }
        let base = dir.path().display();
        let labels = |t: String, only| paths(&t, only).into_iter().map(|p| p.0).collect::<Vec<_>>();
        assert_eq!(
            labels(format!("{base}/su"), false),
            [format!("{base}/Sub/"), format!("{base}/sun.txt")]
        );
        assert_eq!(labels(format!("{base}/"), true), [format!("{base}/Sub/")]);
        assert_eq!(
            labels(format!("{base}/.s"), false),
            [format!("{base}/.secret")]
        );
        assert_eq!(at_mention("@src/ma", 7), Some((0, 7, "src/ma")));
        assert_eq!(at_mention("check @foo.rs now", 13), Some((6, 13, "foo.rs")));
        assert_eq!(at_mention("a@b", 3), None);
        assert_eq!(at_mention("/attach @x", 10), None);
        assert_eq!(at_mention("@a b", 4), None);
    }
}
