//! Every action, its default key and its slash command. keymap.toml remaps keys by action name.
use crate::config::Paths;
use anyhow::{Context, Result, bail};
use crossterm::event::{KeyCode, KeyEvent, KeyModifiers};
use std::collections::HashMap;

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum Scope {
    Global,
    Transcript,
    Sidebar,
}

pub struct Action {
    pub name: &'static str,
    pub about: &'static str,
    pub key: &'static str,
    pub scope: Scope,
}

const fn a(name: &'static str, key: &'static str, scope: Scope, about: &'static str) -> Action {
    Action { name, about, key, scope }
}

use Scope::{Global, Sidebar, Transcript};
/// An empty key means the action is reached as /name or through the palette.
pub const ACTIONS: &[Action] = &[
    a("palette", "ctrl+k", Global, "Find any command"),
    a("new", "ctrl+n", Global, "Start a new chat"),
    a("sidebar", "ctrl+b", Global, "Show or hide the chat list"),
    a("attach", "ctrl+o", Global, "Attach a file: /attach path [pages|full]"),
    a("paste", "ctrl+v", Global, "Paste text or an image"),
    a("screenshot", "", Global, "Attach a screen region"),
    a("search", "ctrl+f", Global, "Search every chat"),
    a("editor", "ctrl+e", Global, "Edit the message in $EDITOR"),
    a("stop", "ctrl+c", Global, "Stop the reply, then clear the input, then quit"),
    a("quit", "ctrl+q", Global, "Quit; running replies continue"),
    a("panic-lock", "ctrl+l", Global, "Press twice to lock and clear the screen"),
    a("lock", "", Global, "Lock now"),
    a("help", "f1", Global, "Show the keys"),
    a("model", "", Global, "Switch the model profile"),
    a("think", "", Global, "Thinking: /think high, low or off"),
    a("compact", "", Global, "Summarise older turns now; /compact off or on for automatic"),
    a("summary", "", Global, "Show the current summary"),
    a("tools", "", Global, "List the tools and their permissions"),
    a("export", "", Global, "Export: /export file.age, file.md or file.json"),
    a("import", "", Global, "Import a chat: /import file"),
    a("theme", "", Global, "Switch the theme"),
    a("rename", "", Global, "Rename this chat"),
    a("tag", "", Global, "Set tags: /tag work rust"),
    a("star", "", Global, "Pin or unpin this chat in the list"),
    a("archive", "", Global, "Archive or restore this chat"),
    a("delete", "", Global, "Delete this chat for good"),
    a("tree", "", Global, "Show all branches"),
    a("unload", "", Global, "Stop the engine and free its memory"),
    a("down", "j", Transcript, "Line down"),
    a("up", "k", Transcript, "Line up"),
    a("page-down", "ctrl+d", Transcript, "Half a page down"),
    a("page-up", "ctrl+u", Transcript, "Half a page up"),
    a("top", "g", Transcript, "Top (gg)"),
    a("bottom", "G", Transcript, "Bottom"),
    a("next-message", "J", Transcript, "Next message"),
    a("previous-message", "K", Transcript, "Previous message"),
    a("select", "v", Transcript, "Select text; move, then y"),
    a("copy", "y", Transcript, "Copy message as markdown, or block N after typing N"),
    a("copy-plain", "Y", Transcript, "Copy as plain text; after a number, all code"),
    a("thinking", "t", Transcript, "Show or hide thinking"),
    a("expand", "enter", Transcript, "Expand or fold a tool result"),
    a("edit", "e", Transcript, "Edit your message as a new branch"),
    a("regenerate", "r", Transcript, "Write the reply again"),
    a("previous-branch", "[", Transcript, "Previous version"),
    a("next-branch", "]", Transcript, "Next version"),
    a("tree", "B", Transcript, "Show all branches"),
    a("branch", "b", Transcript, "Continue from this message on a new branch"),
    a("pin", "p", Transcript, "Keep this message through compaction"),
    a("help", "?", Transcript, "Show the keys"),
    a("filter", "/", Sidebar, "Filter the list"),
    a("star", "p", Sidebar, "Pin or unpin"),
    a("delete", "d", Sidebar, "Delete"),
    a("show-archived", "a", Sidebar, "Show or hide archived chats"),
    a("help", "?", Sidebar, "Show the keys"),
];

pub type Combo = (KeyCode, KeyModifiers);

pub fn parse(text: &str) -> Result<Combo> {
    let mut mods = KeyModifiers::NONE;
    let mut rest = text;
    while let Some((head, tail)) = rest.split_once('+').filter(|(h, t)| !h.is_empty() && !t.is_empty()) {
        mods |= match head {
            "ctrl" => KeyModifiers::CONTROL,
            "alt" => KeyModifiers::ALT,
            "shift" => KeyModifiers::SHIFT,
            _ => bail!("unknown modifier {head:?} in {text:?}"),
        };
        rest = tail;
    }
    let mut chars = rest.chars();
    let code = match (chars.next(), chars.next()) {
        (Some(c), None) => KeyCode::Char(c),
        _ => match rest {
            "enter" => KeyCode::Enter,
            "tab" => KeyCode::Tab,
            "esc" => KeyCode::Esc,
            "space" => KeyCode::Char(' '),
            "up" => KeyCode::Up,
            "down" => KeyCode::Down,
            "left" => KeyCode::Left,
            "right" => KeyCode::Right,
            "pageup" => KeyCode::PageUp,
            "pagedown" => KeyCode::PageDown,
            "home" => KeyCode::Home,
            "end" => KeyCode::End,
            "delete" => KeyCode::Delete,
            _ => KeyCode::F(rest.strip_prefix('f').and_then(|n| n.parse().ok()).with_context(|| format!("unknown key {text:?}"))?),
        },
    };
    Ok((code, mods))
}

pub fn combo(k: &KeyEvent) -> Combo {
    // Terminals disagree on whether a capital letter also reports shift.
    let mods = if matches!(k.code, KeyCode::Char(_)) { k.modifiers - KeyModifiers::SHIFT } else { k.modifiers };
    (k.code, mods)
}

pub struct Keymap(HashMap<(Scope, Combo), &'static str>);

impl Keymap {
    pub fn load(paths: &Paths) -> Result<Self> {
        let path = paths.config.join("keymap.toml");
        let text = if path.exists() { std::fs::read_to_string(&path)? } else { String::new() };
        Self::parse(&text).with_context(|| format!("in {}", path.display()))
    }

    fn parse(text: &str) -> Result<Self> {
        let table: toml::Table = text.parse()?;
        let mut custom: HashMap<(Scope, &str), &str> = HashMap::new();
        for (section, keys) in &table {
            let scope = match section.as_str() {
                "global" => Global,
                "transcript" => Transcript,
                "sidebar" => Sidebar,
                _ => bail!("unknown section [{section}]; use global, transcript or sidebar"),
            };
            for (name, key) in keys.as_table().context("expected action = \"key\"")? {
                if !ACTIONS.iter().any(|a| a.scope == scope && a.name == name) {
                    bail!("[{section}] has no action {name:?}");
                }
                custom.insert((scope, name), key.as_str().context("a key must be text")?);
            }
        }
        let mut map = HashMap::new();
        for action in ACTIONS {
            let key = custom.get(&(action.scope, action.name)).copied().unwrap_or(action.key);
            if !key.is_empty()
                && let Some(other) = map.insert((action.scope, parse(key)?), action.name)
            {
                bail!("{key} is bound to both {other} and {}", action.name);
            }
        }
        Ok(Self(map))
    }

    pub fn find(&self, scope: Scope, key: Combo) -> Option<&'static str> {
        self.0.get(&(scope, key)).copied()
    }

    pub fn key_for(&self, scope: Scope, name: &str) -> String {
        let Some((_, (code, mods))) = self.0.iter().find(|(k, v)| k.0 == scope && **v == name).map(|(k, _)| *k) else {
            return String::new();
        };
        let base = match code {
            KeyCode::Char(' ') => "Space".into(),
            KeyCode::Char(c) => c.to_string(),
            KeyCode::F(n) => format!("F{n}"),
            other => format!("{other:?}"),
        };
        let mut out = String::new();
        for (m, label) in [(KeyModifiers::CONTROL, "Ctrl+"), (KeyModifiers::ALT, "Alt+"), (KeyModifiers::SHIFT, "Shift+")] {
            if mods.contains(m) {
                out.push_str(label);
            }
        }
        out + &if mods.is_empty() { base } else { base.to_uppercase() }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn defaults_have_no_clashes_and_remapping_works() {
        let map = Keymap::parse("").unwrap();
        assert_eq!(map.find(Global, parse("ctrl+k").unwrap()), Some("palette"));
        assert_eq!(map.key_for(Global, "palette"), "Ctrl+K");
        let map = Keymap::parse("[global]\npalette = \"f2\"\n").unwrap();
        assert_eq!((map.find(Global, parse("f2").unwrap()), map.find(Global, parse("ctrl+k").unwrap())), (Some("palette"), None));
        assert!(Keymap::parse("[global]\npalette = \"ctrl+n\"\n").is_err());
        assert!(Keymap::parse("[global]\nnope = \"x\"\n").is_err());
        assert!(Keymap::parse("[global]\nnew = \"hyper+x\"\n").is_err());
    }
}
