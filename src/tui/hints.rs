//! The list above the message box while a command is typed: what fits, and what it does.
use super::keys::{ACTIONS, Action, Scope};
use super::{App, Focus, Overlay, theme, view};
use crate::config::{Config, expand};
use std::path::Path;
use std::rc::Rc;

#[derive(Default)]
pub struct Hint {
    pub label: String,
    pub about: String,
    /// The message box after taking this hint.
    value: String,
    pub action: Option<&'static Action>,
}

#[derive(Default)]
pub struct Hints {
    pub list: Vec<Hint>,
    /// The command that is being given its arguments.
    pub action: Option<&'static Action>,
    paths: bool,
}

/// "/word" is a command, "/etc/fstab" is not.
pub fn is_word(name: &str) -> bool {
    !name.is_empty() && name.chars().all(|c| c.is_ascii_alphabetic() || c == '-')
}

pub fn command(name: &str) -> Option<&'static Action> {
    ACTIONS.iter().find(|a| a.scope == Scope::Global && a.name == name)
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
    let mut found: Vec<(i32, &Action)> = ACTIONS.iter().filter(|a| a.scope == Scope::Global && a.name != "palette").filter_map(|a| Some((rank(a)?, a))).collect();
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
    let (dir, start) = typed.rsplit_once('/').map_or(("", typed), |(d, s)| (&typed[..=d.len()], s));
    let from = if dir.is_empty() { Path::new(".").to_path_buf() } else { expand(dir) };
    let mut found: Vec<(bool, String)> = std::fs::read_dir(from)
        .into_iter()
        .flatten()
        .flatten()
        .filter_map(|e| {
            let name = e.file_name().into_string().ok()?;
            let folder = e.path().is_dir();
            let fits = name.to_lowercase().starts_with(&start.to_lowercase()) && (start.starts_with('.') || !name.starts_with('.'));
            (fits && (folder || !folders_only)).then_some((!folder, name))
        })
        .collect();
    found.sort();
    found.truncate(60);
    found.into_iter().map(|(file, name)| (format!("{dir}{name}{}", if file { "" } else { "/" }), if file { "file" } else { "folder" }.to_string())).collect()
}

impl App {
    /// None when no command is being typed, or after Esc.
    pub fn hints(&mut self) -> Option<Rc<Hints>> {
        if self.focus != Focus::Input || !matches!(self.overlay, Overlay::None) || self.approval().is_some() || !self.input.text.starts_with('/') {
            self.hint_closed = false;
            return None;
        }
        if self.hint_for != self.input.text {
            (self.hint_closed, self.hint_for) = (false, self.input.text.clone());
            let hints = self.find_hints();
            let typed = self.input.text.split_once(' ').map(|t| t.1.trim());
            // What is marked runs with Enter, so nothing is marked until the user has said what they want.
            let marked = hints.action.is_none() || (!hints.paths && typed.is_some_and(|t| !t.is_empty()));
            self.hint_index = (marked && !hints.list.is_empty()).then_some(0);
            self.hint = Rc::new(hints);
        }
        let text = &self.input.text[1..];
        let first = text.split(' ').next().unwrap_or("");
        let done = self.hint.action.is_some_and(|a| a.args.is_empty());
        (!self.hint_closed && !done && !text.contains('\n') && (text.is_empty() || is_word(first))).then(|| self.hint.clone())
    }

    fn find_hints(&self) -> Hints {
        let text = &self.input.text[1..];
        let Some((name, rest)) = text.split_once(' ') else {
            let list = commands(&text.to_lowercase()).into_iter().map(|a| Hint { label: format!("/{}", a.name), about: a.about.into(), value: format!("/{}", a.name), action: Some(a) });
            return Hints { list: list.collect(), ..Default::default() };
        };
        let Some(action) = command(name) else { return Hints::default() };
        let rest = rest.trim_start();
        let fixed = |list: &[(&str, &str)]| -> Vec<(String, String)> { list.iter().map(|(a, b)| (a.to_string(), b.to_string())).collect() };
        let found = match name {
            "mode" => fixed(&[("default", "asks before it changes anything"), ("plan", "looks at everything, changes nothing"), ("yeet", "full access, never asks")]),
            "think" => fixed(&[("high", "as long as the profile allows"), ("low", "briefly"), ("off", "answers straight away, with the direct sampling")]),
            "compact" => fixed(&[("on", "shorten this chat by itself when it gets long"), ("off", "only when you run /compact")]),
            "go" => fixed(&[("yeet", "full access, without asking for each change")]),
            "theme" => theme::names(&self.paths).into_iter().map(|n| (n, String::new())).collect(),
            "model" => Config::profile_names(&self.paths)
                .into_iter()
                .map(|n| {
                    let about = Config::profile(&self.paths, &n).map_or_else(|e| format!("{e:#}"), |p| format!("{}, {} context", p.engine.name(), view::tokens(p.ctx)));
                    (n, about)
                })
                .collect(),
            "attach" | "import" | "export" => paths(rest, false),
            "cd" | "allow" => paths(rest, true),
            _ => vec![],
        };
        let is_path = ["attach", "import", "export", "cd", "allow"].contains(&name);
        let list = found
            .into_iter()
            .filter(|(v, _)| is_path || v.to_lowercase().contains(&rest.to_lowercase()))
            .map(|(v, about)| Hint { value: format!("/{name} {v}"), label: v, about, action: None });
        Hints { list: list.collect(), action: Some(action), paths: is_path }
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
        let Some(hints) = self.hints() else { return false };
        if let Some(hint) = hints.list.get(self.hint_index.unwrap_or(0)) {
            let more = hint.action.is_some_and(|a| !a.args.is_empty());
            self.input.set(format!("{}{}", hint.value, if more { " " } else { "" }));
        }
        true
    }

    /// Enter: put the marked hint in the message box. True if it still needs an argument.
    pub fn take_hint(&mut self) -> bool {
        let Some(hints) = self.hints() else { return false };
        let Some(hint) = self.hint_index.and_then(|i| hints.list.get(i)) else { return false };
        let needs = hint.action.is_some_and(|a| a.args.starts_with('<'));
        self.input.set(format!("{}{}", hint.value, if needs { " " } else { "" }));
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
        assert!(names("zzz").is_empty() && names("folder").contains(&"cd"), "descriptions are searched too");
        assert!(is_word("panic-lock") && !is_word("etc/fstab") && !is_word("1"));

        let dir = tempfile::tempdir().unwrap();
        std::fs::create_dir(dir.path().join("Sub")).unwrap();
        for f in ["sun.txt", ".secret"] {
            std::fs::write(dir.path().join(f), "").unwrap();
        }
        let base = dir.path().display();
        let labels = |t: String, only| paths(&t, only).into_iter().map(|p| p.0).collect::<Vec<_>>();
        assert_eq!(labels(format!("{base}/su"), false), [format!("{base}/Sub/"), format!("{base}/sun.txt")]);
        assert_eq!(labels(format!("{base}/"), true), [format!("{base}/Sub/")]);
        assert_eq!(labels(format!("{base}/.s"), false), [format!("{base}/.secret")]);
    }
}
