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
    /// Default keys, separated by spaces. Empty: reached as /name or through the palette.
    pub key: &'static str,
    pub scope: Scope,
    /// What may follow /name: <needed> or [optional].
    pub args: &'static str,
    /// The longer explanation shown while typing the command.
    pub more: &'static str,
}

const fn a(name: &'static str, key: &'static str, scope: Scope, about: &'static str) -> Action {
    Action {
        name,
        about,
        key,
        scope,
        args: "",
        more: "",
    }
}
const fn c(
    name: &'static str,
    key: &'static str,
    args: &'static str,
    about: &'static str,
    more: &'static str,
) -> Action {
    Action {
        name,
        about,
        key,
        scope: Global,
        args,
        more,
    }
}

use Scope::{Global, Sidebar, Transcript};
pub const ACTIONS: &[Action] = &[
    c(
        "new",
        "ctrl+n",
        "",
        "Start a new chat",
        "The current chat stays in the list on the left.",
    ),
    c(
        "mode",
        "shift+tab",
        "[default|plan|yeet]",
        "Change how much the model may do",
        "default asks before it changes anything. plan only looks. yeet has full access and never asks. The mode belongs to this window.",
    ),
    c(
        "plan",
        "",
        "[message]",
        "Plan first: look at everything, change nothing",
        "Tools that write are off and the shell is read-only. The reply is a plan; /go carries it out.",
    ),
    c(
        "yeet",
        "",
        "[message]",
        "Full access: no sandbox, no folder limits, no questions",
        "The model can change or delete anything you can, and reach the internet. A chat about a page or file you do not trust can turn that against you.",
    ),
    c(
        "go",
        "",
        "[yeet]",
        "Carry out the plan",
        "Leaves plan mode and tells the model to start. /go yeet does it without asking for each change.",
    ),
    c(
        "allow",
        "",
        "<folder> [always]",
        "Open a folder to the tools",
        "For this chat only, or for every chat with always. The model can read it without asking and still asks before it writes.",
    ),
    c(
        "cd",
        "",
        "<folder>",
        "Work in another folder",
        "Relative paths and shell commands start there, and the folder is open while this window is.",
    ),
    c(
        "model",
        "",
        "[profile]",
        "Switch the model profile",
        "The next message loads it. This unloads the model that is running now.",
    ),
    c(
        "profiles",
        "ctrl+p",
        "",
        "Edit models, context, sampling and prompts",
        "Every setting is explained where you change it, and saved as you go.",
    ),
    c(
        "settings",
        "",
        "[section]",
        "Open Lostra settings",
        "Configure UI, chats, security, tools, permissions, web, media, models and engines.",
    ),
    c(
        "rea",
        "",
        "[on|off|pack|hot-cold|full]",
        "Configure native REA reverse-engineering tools",
        "Opens /settings rea, toggles REA on/off, or switches its tool pack or catalog profile.",
    ),
    c(
        "prompt",
        "",
        "[chat|profile|shared|rules|edit|use|clear]",
        "Edit the system prompt or standing rules",
        "Opens the prompt editor right away. Tab switches between this chat, the profile, shared settings and RULES.md.",
    ),
    c(
        "notes",
        "",
        "[edit|clear]",
        "View or edit this chat's scratchpad",
        "Notes survive when older turns are summarised. Both you and the model can update them.",
    ),
    c(
        "template",
        "",
        "[name|new]",
        "Insert or save a reusable prompt template",
        "Reads ~/.config/lostra/prompts/NAME.md into the message box, or saves one with /template new NAME.",
    ),
    c(
        "personality",
        "",
        "[name|new|edit|import|export|delete|default|off]",
        "Choose or edit who answers",
        "Supports saved personalities and V1/V2/V3 Character Cards (.png / .json). Tool calls and code stay plain.",
    ),
    c(
        "verbosity",
        "",
        "[low|medium|high]",
        "Set how much of the personality shows",
        "Saved with the personality. Without a word after it, /verbosity steps to the next level.",
    ),
    c(
        "skill",
        "",
        "<name> [message]",
        "Use a skill for the next message",
        "Its instructions go along with your message. The model can also load the skills it knows about by itself.",
    ),
    c(
        "skills",
        "",
        "",
        "Turn skills on or off for the model",
        "Skills are folders with a SKILL.md: in ~/.config/lostra/skills, ~/.agents/skills, or .agents/skills of the working folder.",
    ),
    c(
        "extensions",
        "",
        "[id]",
        "Browse the store for skills, personalities, templates and themes",
        "Extensions are text only and start nothing by themselves. Lostra asks the store only when you open it here.",
    ),
    c(
        "context",
        "",
        "",
        "Show what fills the context window",
        "Breaks token usage down across prompts, rules, tools, summaries, images and messages.",
    ),
    c(
        "compare",
        "",
        "[profile]",
        "Answer this turn again with another profile",
        "Writes a sibling branch so you can compare two models side by side with [ and ].",
    ),
    c(
        "undo",
        "",
        "",
        "Revert the last file change made by a tool",
        "Restores the file as it was before write_file or edit_file ran.",
    ),
    c(
        "find",
        "ctrl+g",
        "[words]",
        "Find words in this chat",
        "Highlights matches in the open chat; n and N step through them.",
    ),
    c(
        "think",
        "",
        "[high|low|off]",
        "Set how long the model thinks",
        "high uses the profile's effort. Without a word after it, /think steps to the next level.",
    ),
    c(
        "attach",
        "ctrl+o",
        "[file] [pages|full]",
        "Attach a file",
        "Images, PDF, video and text. 1-5,9 picks PDF pages; full keeps an image at its own size.",
    ),
    c(
        "paste",
        "ctrl+v",
        "",
        "Paste text or attach copied files/images",
        "Attaches copied files or clipboard images; pastes text (long text becomes an attachment).",
    ),
    c(
        "paste-path",
        "ctrl+shift+v",
        "",
        "Paste text or copied file location",
        "Inserts copied file path(s) as text instead of attaching them.",
    ),
    c(
        "preview",
        "alt+p",
        "",
        "Open full media preview",
        "Previews attached or inline images and videos full-screen (frame scrubbing & playback for video).",
    ),
    c(
        "copy-selection",
        "ctrl+shift+c",
        "",
        "Copy the selected text",
        "Drag over text with the mouse to select it, or press v while reading.",
    ),
    c(
        "screenshot",
        "",
        "",
        "Attach a screen region",
        "You draw the region. The picture is not saved to disk.",
    ),
    c(
        "search",
        "ctrl+f",
        "",
        "Search every chat",
        "Finds words in messages and opens the chat there.",
    ),
    c(
        "editor",
        "ctrl+e",
        "",
        "Edit the message in an external editor",
        "",
    ),
    c(
        "stop",
        "",
        "",
        "Stop the reply",
        "Esc does the same. What was written so far is kept.",
    ),
    c(
        "compact",
        "",
        "[on|off]",
        "Summarise older turns to free context",
        "off leaves this chat alone until you run /compact yourself.",
    ),
    c(
        "summary",
        "",
        "",
        "Show what the model remembers of older turns",
        "",
    ),
    c(
        "tools",
        "",
        "",
        "List the tools and their permissions",
        "Shows what this mode allows.",
    ),
    c(
        "theme",
        "",
        "[name]",
        "Switch the theme",
        "Without a name you see each theme as you move through the list.",
    ),
    c("rename", "", "[title]", "Rename this chat", ""),
    c(
        "tag",
        "",
        "<words>",
        "Set this chat's tags",
        "Filter the chat list by a tag with / there.",
    ),
    c("star", "", "", "Pin or unpin this chat in the list", ""),
    c("archive", "", "", "Archive or restore this chat", ""),
    c(
        "delete",
        "",
        "",
        "Delete this chat for good",
        "Asks first. The messages and their files cannot be recovered.",
    ),
    c("tree", "", "", "Show all branches of this chat", ""),
    c(
        "export",
        "",
        "<file>",
        "Export this chat",
        "chat.age is encrypted; chat.md and chat.json can be read by anyone.",
    ),
    c("import", "", "<file>", "Import an exported chat", ""),
    c("sidebar", "ctrl+b", "", "Show or hide the chat list", ""),
    c(
        "unload",
        "",
        "",
        "Stop the engine and free its memory",
        "The next message loads the model again.",
    ),
    c(
        "lock",
        "",
        "",
        "Lock now",
        "Forgets the keys and clears the screen.",
    ),
    c(
        "panic-lock",
        "ctrl+l",
        "",
        "Press twice to lock and clear the screen",
        "",
    ),
    c("palette", "ctrl+k", "", "Find any command", ""),
    c("help", "f1", "", "Show the keys", ""),
    c(
        "detach",
        "ctrl+q",
        "",
        "Close this window but keep the model running",
        "A reply that is being written finishes. `lostra stop` frees the memory later.",
    ),
    c(
        "quit",
        "ctrl+c",
        "",
        "Close Lostra and unload the model",
        "Closing the terminal window does the same.",
    ),
    a("down", "j", Transcript, "Line down"),
    a("up", "k", Transcript, "Line up"),
    a("page-down", "ctrl+d", Transcript, "Half a page down"),
    a("page-up", "ctrl+u", Transcript, "Half a page up"),
    a("top", "g", Transcript, "Top (gg)"),
    a("bottom", "G", Transcript, "Bottom"),
    a("next-message", "J", Transcript, "Next message"),
    a("previous-message", "K", Transcript, "Previous message"),
    a(
        "expand",
        "enter space",
        Transcript,
        "Open or close thinking, a tool call or a document",
    ),
    a("thinking", "t", Transcript, "Open or close all thinking"),
    a("select", "v", Transcript, "Select text; move, then y"),
    a(
        "copy",
        "y",
        Transcript,
        "Copy the message as markdown, or block N after typing N",
    ),
    a(
        "copy-plain",
        "Y",
        Transcript,
        "Copy as plain text; after a number, all code",
    ),
    a("edit", "e", Transcript, "Edit your message as a new branch"),
    a("regenerate", "r", Transcript, "Write the reply again"),
    a("previous-branch", "[", Transcript, "Previous version"),
    a("next-branch", "]", Transcript, "Next version"),
    a("tree", "B", Transcript, "Show all branches"),
    a(
        "branch",
        "b",
        Transcript,
        "Continue from this message on a new branch",
    ),
    a(
        "pin",
        "p",
        Transcript,
        "Keep this message through compaction",
    ),
    a("find", "f", Transcript, "Find words in this chat"),
    a("find-next", "n", Transcript, "Next match"),
    a("find-prev", "N", Transcript, "Previous match"),
    a(
        "compare",
        "R",
        Transcript,
        "Answer again with another profile",
    ),
    a(
        "undo",
        "u",
        Transcript,
        "Revert this tool's file edit (or the latest one)",
    ),
    a(
        "open-link",
        "o",
        Transcript,
        "Open or copy the link on this line",
    ),
    a("help", "?", Transcript, "Show the keys"),
    a("filter", "/", Sidebar, "Filter the list"),
    a("star", "p", Sidebar, "Pin or unpin"),
    a("delete", "d", Sidebar, "Delete"),
    a("show-archived", "a", Sidebar, "Show or hide archived chats"),
    a("help", "?", Sidebar, "Show the keys"),
];

pub type Combo = (KeyCode, KeyModifiers);

pub fn parse(text: &str) -> Result<Combo> {
    if text == "shift+tab" {
        return Ok((KeyCode::BackTab, KeyModifiers::SHIFT));
    }
    let mut mods = KeyModifiers::NONE;
    let mut rest = text;
    while let Some((head, tail)) = rest
        .split_once('+')
        .filter(|(h, t)| !h.is_empty() && !t.is_empty())
    {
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
            "backspace" => KeyCode::Backspace,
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
            _ => KeyCode::F(
                rest.strip_prefix('f')
                    .and_then(|n| n.parse().ok())
                    .with_context(|| format!("unknown key {text:?}"))?,
            ),
        },
    };
    let (code, mods) = match code {
        KeyCode::Char(c) if mods.contains(KeyModifiers::CONTROL) => {
            (KeyCode::Char(c.to_ascii_lowercase()), mods)
        }
        KeyCode::Char(_) => (code, mods - KeyModifiers::SHIFT),
        _ => (code, mods),
    };
    Ok((code, mods))
}

pub fn combo(k: &KeyEvent) -> Combo {
    match k.code {
        // Terminals disagree on whether a capital letter also reports shift, but Ctrl+Shift+C is not Ctrl+C.
        KeyCode::Char(c) if k.modifiers.contains(KeyModifiers::CONTROL) => {
            (KeyCode::Char(c.to_ascii_lowercase()), k.modifiers)
        }
        KeyCode::Char(_) => (k.code, k.modifiers - KeyModifiers::SHIFT),
        KeyCode::BackTab => (k.code, KeyModifiers::SHIFT),
        _ => (k.code, k.modifiers),
    }
}

pub struct Keymap {
    actions: HashMap<(Scope, Combo), &'static str>,
    /// The first key of each action, for the help text.
    shown: HashMap<(Scope, &'static str), Combo>,
}

impl Keymap {
    pub fn load(paths: &Paths) -> Result<Self> {
        let path = paths.config.join("keymap.toml");
        let text = if path.exists() {
            std::fs::read_to_string(&path)?
        } else {
            String::new()
        };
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
        let (mut actions, mut shown) = (HashMap::new(), HashMap::new());
        for action in ACTIONS {
            for key in custom
                .get(&(action.scope, action.name))
                .copied()
                .unwrap_or(action.key)
                .split_whitespace()
            {
                let combo = parse(key)?;
                if let Some(other) = actions.insert((action.scope, combo), action.name) {
                    bail!("{key} is bound to both {other} and {}", action.name);
                }
                shown.entry((action.scope, action.name)).or_insert(combo);
            }
        }
        Ok(Self { actions, shown })
    }

    pub fn find(&self, scope: Scope, key: Combo) -> Option<&'static str> {
        self.actions.get(&(scope, key)).copied()
    }

    pub fn key_for(&self, scope: Scope, name: &'static str) -> String {
        let Some((code, mods)) = self.shown.get(&(scope, name)).copied() else {
            return String::new();
        };
        let base = match code {
            KeyCode::Char(' ') => "Space".into(),
            KeyCode::BackTab => return "Shift+Tab".into(),
            KeyCode::Char(c) => c.to_string(),
            KeyCode::F(n) => format!("F{n}"),
            other => format!("{other:?}"),
        };
        let mut out = String::new();
        for (m, label) in [
            (KeyModifiers::CONTROL, "Ctrl+"),
            (KeyModifiers::ALT, "Alt+"),
            (KeyModifiers::SHIFT, "Shift+"),
        ] {
            if mods.contains(m) {
                out.push_str(label);
            }
        }
        out + &if base.len() == 1 && !mods.is_empty() {
            base.to_uppercase()
        } else {
            base
        }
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
        let press = |c: char, m| map.find(Global, combo(&KeyEvent::new(KeyCode::Char(c), m)));
        let both = KeyModifiers::CONTROL | KeyModifiers::SHIFT;
        assert_eq!(
            (
                press('c', KeyModifiers::CONTROL),
                press('C', both),
                press('c', both)
            ),
            (Some("quit"), Some("copy-selection"), Some("copy-selection"))
        );
        assert_eq!(
            (press('v', KeyModifiers::CONTROL), press('V', both)),
            (Some("paste"), Some("paste-path"))
        );
        let map = Keymap::parse("[global]\npalette = \"f2\"\n").unwrap();
        assert_eq!(
            (
                map.find(Global, parse("f2").unwrap()),
                map.find(Global, parse("ctrl+k").unwrap())
            ),
            (Some("palette"), None)
        );
        assert!(Keymap::parse("[global]\npalette = \"ctrl+n\"\n").is_err());
        assert!(Keymap::parse("[global]\nnope = \"x\"\n").is_err());
        assert!(Keymap::parse("[global]\nnew = \"hyper+x\"\n").is_err());
        assert_eq!(
            parse("shift+j").unwrap(),
            combo(&KeyEvent::new(KeyCode::Char('j'), KeyModifiers::SHIFT))
        );
        assert_eq!(
            parse("ctrl+C").unwrap(),
            combo(&KeyEvent::new(KeyCode::Char('C'), KeyModifiers::CONTROL))
        );
        assert_eq!(
            parse("backspace").unwrap(),
            (KeyCode::Backspace, KeyModifiers::NONE)
        );
    }
}
