use crate::config::Paths;
use anyhow::{Context, Result};
use ratatui::style::{Color, Modifier, Style};
use std::str::FromStr;
use toml::Table;

const BUILT_IN: [(&str, &str, &str); 15] = [
    (
        "lostra-dusk",
        "warm twilight dark",
        include_str!("../../share/themes/lostra-dusk.toml"),
    ),
    (
        "lostra-dawn",
        "warm parchment light",
        include_str!("../../share/themes/lostra-dawn.toml"),
    ),
    (
        "obsidian",
        "minimal monochrome dark",
        include_str!("../../share/themes/obsidian.toml"),
    ),
    (
        "paper",
        "minimal monochrome light",
        include_str!("../../share/themes/paper.toml"),
    ),
    (
        "catppuccin-mocha",
        "soft pastel dark",
        include_str!("../../share/themes/catppuccin-mocha.toml"),
    ),
    (
        "catppuccin-latte",
        "soft pastel light",
        include_str!("../../share/themes/catppuccin-latte.toml"),
    ),
    (
        "tokyo-night",
        "crisp indigo night",
        include_str!("../../share/themes/tokyo-night.toml"),
    ),
    (
        "nord",
        "calm polar frost",
        include_str!("../../share/themes/nord.toml"),
    ),
    (
        "gruvbox-dark",
        "warm earthy dark",
        include_str!("../../share/themes/gruvbox-dark.toml"),
    ),
    (
        "rose-pine",
        "muted plum and rose",
        include_str!("../../share/themes/rose-pine.toml"),
    ),
    (
        "kanagawa",
        "sumi ink and wave",
        include_str!("../../share/themes/kanagawa.toml"),
    ),
    (
        "ember",
        "charcoal and copper",
        include_str!("../../share/themes/ember.toml"),
    ),
    (
        "glacier",
        "deep slate and ice",
        include_str!("../../share/themes/glacier.toml"),
    ),
    (
        "phosphor",
        "classic green CRT",
        include_str!("../../share/themes/phosphor.toml"),
    ),
    (
        "high-contrast",
        "pure black, max contrast",
        include_str!("../../share/themes/high-contrast.toml"),
    ),
];

pub const SURFACE_NAMES: [(&str, &str); 5] = [
    ("canvas", "Main chat and window background"),
    ("sidebar", "Chat list and settings sidebar"),
    ("status", "Bottom status and key-hint bar"),
    ("cards", "User messages, thinking, tools and code blocks"),
    ("popups", "Command hints, modals and overlays"),
];

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Surfaces {
    pub canvas: bool,
    pub sidebar: bool,
    pub status: bool,
    pub cards: bool,
    pub popups: bool,
}

impl Surfaces {
    pub fn from_config(mode: &str, custom: &[String]) -> Self {
        match mode {
            "canvas" => Self {
                canvas: true,
                ..Self::default()
            },
            "panels" => Self {
                canvas: true,
                sidebar: true,
                status: true,
                ..Self::default()
            },
            "full" => Self {
                canvas: true,
                sidebar: true,
                status: true,
                cards: true,
                popups: true,
            },
            "custom" => {
                let has = |name: &str| custom.iter().any(|s| s == name);
                Self {
                    canvas: has("canvas"),
                    sidebar: has("sidebar"),
                    status: has("status"),
                    cards: has("cards"),
                    popups: has("popups"),
                }
            }
            _ => Self::default(),
        }
    }

    pub fn to_names(self) -> Vec<String> {
        let mut out = Vec::new();
        for (on, name) in [
            (self.canvas, "canvas"),
            (self.sidebar, "sidebar"),
            (self.status, "status"),
            (self.cards, "cards"),
            (self.popups, "popups"),
        ] {
            if on {
                out.push(name.into());
            }
        }
        out
    }
}

#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Appearance {
    pub transparent: Surfaces,
    pub surface_opacity: f32,
}

impl Default for Appearance {
    fn default() -> Self {
        Self {
            transparent: Surfaces::default(),
            surface_opacity: 1.0,
        }
    }
}

impl Appearance {
    pub fn from_ui(ui: &crate::config::Ui) -> Self {
        Self {
            transparent: Surfaces::from_config(&ui.transparency, &ui.transparent_surfaces),
            surface_opacity: ui.surface_opacity.clamp(0.0, 1.0) as f32,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Theme {
    pub background: Color,
    pub surface: Color,
    pub text: Color,
    pub muted: Color,
    pub accent: Color,
    pub user: Color,
    pub assistant: Color,
    pub tool: Color,
    pub thinking: Color,
    pub warning: Color,
    pub error: Color,
    pub success: Option<Color>,
    /// keyword, string, comment, number, function, type
    pub code: [Color; 6],
    pub appearance: Appearance,
}

pub fn describe(name: &str) -> &'static str {
    if name == "terminal" {
        return "uses your terminal palette";
    }
    BUILT_IN
        .iter()
        .find(|t| t.0 == name)
        .map_or("custom theme", |t| t.1)
}

pub fn names(paths: &Paths) -> Vec<String> {
    let mut names: Vec<String> = BUILT_IN
        .iter()
        .map(|t| t.0.to_string())
        .chain(["terminal".into()])
        .collect();
    for entry in std::fs::read_dir(paths.config.join("themes"))
        .into_iter()
        .flatten()
        .flatten()
    {
        let path = entry.path();
        if let Some(stem) = path
            .file_stem()
            .and_then(|s| s.to_str())
            .filter(|_| path.extension().is_some_and(|e| e == "toml"))
            && !names.iter().any(|n| n == stem)
        {
            names.push(stem.into());
        }
    }
    names
}

#[cfg(test)]
pub fn load(paths: &Paths, name: &str) -> Result<Theme> {
    load_with(paths, name, Appearance::default())
}

pub fn load_with(paths: &Paths, name: &str, appearance: Appearance) -> Result<Theme> {
    if std::env::var_os("NO_COLOR").is_some_and(|v| !v.is_empty()) {
        return Ok(Theme {
            appearance,
            ..uniform(Color::Reset)
        });
    }
    if name == "terminal" {
        return Ok(Theme {
            muted: Color::DarkGray,
            surface: Color::Reset,
            accent: Color::Yellow,
            user: Color::Cyan,
            assistant: Color::Magenta,
            tool: Color::Blue,
            thinking: Color::DarkGray,
            warning: Color::Yellow,
            error: Color::Red,
            success: Some(Color::Green),
            code: [
                Color::Magenta,
                Color::Green,
                Color::DarkGray,
                Color::Yellow,
                Color::Blue,
                Color::Cyan,
            ],
            appearance,
            ..uniform(Color::Reset)
        });
    }
    let custom =
        std::fs::read_to_string(paths.config.join("themes").join(format!("{name}.toml"))).ok();
    let text = custom
        .as_deref()
        .or(BUILT_IN.iter().find(|t| t.0 == name).map(|t| t.2))
        .with_context(|| format!("no theme named {name:?}"))?;
    let truecolor = std::env::var("COLORTERM").is_ok_and(|v| v == "truecolor" || v == "24bit");
    let mut theme = parse(text, truecolor).with_context(|| format!("theme {name}"))?;
    theme.appearance = appearance;
    Ok(theme)
}

impl Theme {
    pub fn canvas_bg(&self) -> Color {
        if self.appearance.transparent.canvas {
            Color::Reset
        } else {
            self.background
        }
    }

    pub fn tinted_surface(&self) -> Color {
        let op = self.appearance.surface_opacity;
        if op <= 0.01 {
            return self.canvas_bg();
        }
        mix(self.background, self.surface, op)
    }

    pub fn sidebar_bg(&self) -> Color {
        if self.appearance.transparent.sidebar {
            Color::Reset
        } else {
            self.tinted_surface()
        }
    }

    pub fn status_bg(&self) -> Color {
        if self.appearance.transparent.status {
            Color::Reset
        } else {
            self.tinted_surface()
        }
    }

    pub fn popup_bg(&self) -> Color {
        if self.appearance.transparent.popups {
            Color::Reset
        } else {
            self.background
        }
    }

    pub fn hint_bg(&self) -> Color {
        if self.appearance.transparent.popups {
            Color::Reset
        } else {
            self.tinted_surface()
        }
    }

    pub fn chip_bg(&self) -> Color {
        if self.appearance.transparent.cards {
            Color::Reset
        } else {
            self.tinted_surface()
        }
    }

    /// Card colors are made from the theme's own, so they fit every theme and light ones too.
    pub fn fill(&self, fill: super::markdown::Fill) -> Color {
        use super::markdown::Fill;
        let op = self.appearance.surface_opacity;
        if self.appearance.transparent.cards || (op <= 0.01 && self.appearance.transparent.canvas) {
            return Color::Reset;
        }
        if op <= 0.01 {
            return self.background;
        }
        let made = match fill {
            Fill::User => mix(self.background, self.user, 0.20 * op),
            Fill::Head => mix(self.background, self.text, 0.10 * op),
            Fill::Body => mix(self.background, self.text, 0.045 * op),
        };
        if made == self.background && fill != Fill::Body {
            self.tinted_surface()
        } else {
            made
        }
    }

    pub fn selected_style(&self) -> Style {
        if self.accent == self.background {
            Style::new().add_modifier(Modifier::REVERSED)
        } else if self.background == Color::Reset {
            Style::new().bg(self.accent).fg(Color::Black)
        } else {
            Style::new().bg(self.accent).fg(self.background)
        }
    }

    pub fn warn_badge_style(&self) -> Style {
        if self.warning == self.background {
            Style::new().add_modifier(Modifier::REVERSED | Modifier::BOLD)
        } else if self.background == Color::Reset {
            Style::new()
                .bg(self.warning)
                .fg(Color::Black)
                .add_modifier(Modifier::BOLD)
        } else {
            Style::new()
                .bg(self.warning)
                .fg(self.background)
                .add_modifier(Modifier::BOLD)
        }
    }

    pub fn selection_style(&self, base: Style) -> Style {
        let chosen = mix(self.background, self.accent, 0.38);
        if chosen == self.background {
            base.add_modifier(Modifier::REVERSED)
        } else {
            base.bg(chosen)
        }
    }

    pub fn cursor_bg(&self) -> Color {
        let here = mix(self.background, self.accent, 0.22);
        if here == self.background {
            self.surface
        } else {
            here
        }
    }

    pub fn success(&self) -> Color {
        self.success.unwrap_or(self.code[1])
    }

    pub fn border(&self) -> Color {
        let made = mix(self.background, self.muted, 0.45);
        if made == self.background {
            self.muted
        } else {
            made
        }
    }

    pub fn border_focus(&self) -> Color {
        let made = mix(self.muted, self.accent, 0.80);
        if made == self.background {
            self.accent
        } else {
            made
        }
    }

    pub fn header_bg(&self) -> Color {
        if self.appearance.transparent.status {
            Color::Reset
        } else {
            self.tinted_surface()
        }
    }

    pub fn badge_style(&self, fg: Color) -> Style {
        if self.appearance.transparent.cards || !matches!(self.background, Color::Rgb(..)) {
            Style::new().fg(fg).add_modifier(Modifier::BOLD)
        } else {
            Style::new()
                .fg(fg)
                .bg(mix(self.background, fg, 0.16))
                .add_modifier(Modifier::BOLD)
        }
    }

    pub fn find_inactive_style(&self) -> Style {
        let bg = mix(self.background, self.warning, 0.35);
        if bg == self.background || !matches!(self.background, Color::Rgb(..)) {
            Style::new()
                .fg(self.warning)
                .add_modifier(Modifier::UNDERLINED | Modifier::BOLD)
        } else {
            Style::new().bg(bg)
        }
    }
}

/// A color between two others. Without RGB values there is nothing in between, so it is the nearer one.
pub fn mix(a: Color, b: Color, t: f32) -> Color {
    let t = t.clamp(0.0, 1.0);
    match (a, b) {
        (Color::Rgb(ar, ag, ab), Color::Rgb(br, bg, bb)) => {
            let m = |a: u8, b: u8| (f32::from(a) + (f32::from(b) - f32::from(a)) * t).round() as u8;
            Color::Rgb(m(ar, br), m(ag, bg), m(ab, bb))
        }
        _ => {
            if t > 0.5 {
                b
            } else {
                a
            }
        }
    }
}

fn uniform(c: Color) -> Theme {
    Theme {
        background: c,
        surface: c,
        text: c,
        muted: c,
        accent: c,
        user: c,
        assistant: c,
        tool: c,
        thinking: c,
        warning: c,
        error: c,
        success: None,
        code: [c; 6],
        appearance: Appearance::default(),
    }
}

fn parse(text: &str, truecolor: bool) -> Result<Theme> {
    let t: Table = text.parse()?;
    let get = |table: &Table, key: &str| -> Result<Color> {
        let raw = table
            .get(key)
            .and_then(|v| v.as_str())
            .with_context(|| format!("{key} is missing"))?;
        let hex = if raw.len() == 6 && raw.chars().all(|c| c.is_ascii_hexdigit()) {
            format!("#{raw}")
        } else {
            raw.to_string()
        };
        let color = Color::from_str(&hex)
            .ok()
            .with_context(|| format!("{key}: {raw:?} is not a color"))?;
        Ok(if truecolor { color } else { indexed(color) })
    };
    // A Base16 scheme: base00 to base0F instead of named roles.
    if t.contains_key("base00") {
        let b = |n: &str| {
            get(&t, &format!("base{n}")).or_else(|_| get(&t, &format!("base{}", n.to_lowercase())))
        };
        return Ok(Theme {
            background: b("00")?,
            surface: b("01")?,
            text: b("05")?,
            muted: b("03")?,
            accent: b("09")?,
            user: b("0C")?,
            assistant: b("0E")?,
            tool: b("0D")?,
            thinking: b("04")?,
            warning: b("0A")?,
            error: b("08")?,
            success: Some(b("0B")?),
            code: [b("0E")?, b("0B")?, b("03")?, b("09")?, b("0D")?, b("0A")?],
            appearance: Appearance::default(),
        });
    }
    let code = t
        .get("code")
        .and_then(|c| c.as_table())
        .context("[code] is missing")?;
    let success = if t.contains_key("success") {
        Some(get(&t, "success")?)
    } else {
        None
    };
    Ok(Theme {
        background: get(&t, "background")?,
        surface: get(&t, "surface")?,
        text: get(&t, "text")?,
        muted: get(&t, "muted")?,
        accent: get(&t, "accent")?,
        user: get(&t, "user")?,
        assistant: get(&t, "assistant")?,
        tool: get(&t, "tool")?,
        thinking: get(&t, "thinking")?,
        warning: get(&t, "warning")?,
        error: get(&t, "error")?,
        success,
        code: [
            get(code, "keyword")?,
            get(code, "string")?,
            get(code, "comment")?,
            get(code, "number")?,
            get(code, "function")?,
            get(code, "type")?,
        ],
        appearance: Appearance::default(),
    })
}

/// The nearest color of the 256-color cube or gray ramp.
fn indexed(c: Color) -> Color {
    let Color::Rgb(r, g, b) = c else { return c };
    let level = |v: u8| {
        if v < 48 {
            0u8
        } else if v < 115 {
            1
        } else {
            (v - 35) / 40
        }
    };
    let value = |l: u8| if l == 0 { 0i32 } else { 55 + 40 * i32::from(l) };
    let off = |x: [i32; 3]| {
        (x[0] - i32::from(r)).pow(2) + (x[1] - i32::from(g)).pow(2) + (x[2] - i32::from(b)).pow(2)
    };
    let cube = [level(r), level(g), level(b)];
    let gray = ((i32::from(r) + i32::from(g) + i32::from(b)) / 3 - 8).clamp(0, 230) / 10;
    if off([8 + 10 * gray; 3]) < off(cube.map(value)) {
        Color::Indexed(232 + gray as u8)
    } else {
        Color::Indexed(16 + 36 * cube[0] + 6 * cube[1] + cube[2])
    }
}

#[cfg(test)]
mod tests {
    use super::super::markdown::Fill;
    use super::*;

    fn luminance(c: Color) -> f64 {
        let Color::Rgb(r, g, b) = c else { panic!() };
        let f = |v: u8| {
            let v = f64::from(v) / 255.0;
            if v <= 0.04045 {
                v / 12.92
            } else {
                ((v + 0.055) / 1.055).powf(2.4)
            }
        };
        0.2126 * f(r) + 0.7152 * f(g) + 0.0722 * f(b)
    }

    #[test]
    fn built_in_themes_are_readable() {
        for (name, _desc, text) in BUILT_IN {
            let t = parse(text, true).unwrap();
            for (role, c) in [
                ("text", t.text),
                ("muted", t.muted),
                ("accent", t.accent),
                ("user", t.user),
                ("tool", t.tool),
                ("thinking", t.thinking),
                ("warning", t.warning),
                ("error", t.error),
            ] {
                // On the window, surface, and every kind of card in the chat.
                for behind in [
                    t.background,
                    t.surface,
                    t.fill(Fill::User),
                    t.fill(Fill::Head),
                    t.fill(Fill::Body),
                ] {
                    let (a, b) = (luminance(c), luminance(behind));
                    let ratio = (a.max(b) + 0.05) / (a.min(b) + 0.05);
                    assert!(
                        ratio >= 4.5,
                        "{name} {role} on {behind:?}: contrast {ratio:.2}"
                    );
                }
            }
            // Assistant headers, success indicators, and code tokens render on canvas/surface/tool cards, never on user bubbles.
            for (role, c) in [
                ("assistant", t.assistant),
                ("success", t.success()),
                ("code.keyword", t.code[0]),
                ("code.string", t.code[1]),
                ("code.comment", t.code[2]),
                ("code.number", t.code[3]),
                ("code.function", t.code[4]),
                ("code.type", t.code[5]),
            ] {
                for behind in [
                    t.background,
                    t.surface,
                    t.fill(Fill::Head),
                    t.fill(Fill::Body),
                ] {
                    let (a, b) = (luminance(c), luminance(behind));
                    let ratio = (a.max(b) + 0.05) / (a.min(b) + 0.05);
                    assert!(
                        ratio >= 4.5,
                        "{name} {role} on {behind:?}: contrast {ratio:.2}"
                    );
                }
            }
            parse(text, false).unwrap();
        }
        assert_eq!(indexed(Color::Rgb(255, 0, 0)), Color::Indexed(196));
        assert_eq!(indexed(Color::Rgb(128, 128, 128)), Color::Indexed(244));
    }

    #[test]
    fn transparency_and_surface_opacity_work() {
        let dir = tempfile::tempdir().unwrap();
        let paths = crate::config::test_paths(dir.path());
        let off = load_with(&paths, "lostra-dusk", Appearance::default()).unwrap();
        assert_ne!(off.canvas_bg(), Color::Reset);
        assert_ne!(off.sidebar_bg(), Color::Reset);
        assert_ne!(off.fill(Fill::User), Color::Reset);

        let canvas = Appearance {
            transparent: Surfaces::from_config("canvas", &[]),
            surface_opacity: 1.0,
        };
        let t = load_with(&paths, "lostra-dusk", canvas).unwrap();
        assert_eq!(t.canvas_bg(), Color::Reset);
        assert_ne!(t.sidebar_bg(), Color::Reset);
        assert_ne!(t.fill(Fill::User), Color::Reset);

        let panels = Appearance {
            transparent: Surfaces::from_config("panels", &[]),
            surface_opacity: 1.0,
        };
        let t = load_with(&paths, "lostra-dusk", panels).unwrap();
        assert_eq!(
            (t.canvas_bg(), t.sidebar_bg(), t.status_bg()),
            (Color::Reset, Color::Reset, Color::Reset)
        );
        assert_ne!(t.popup_bg(), Color::Reset);
        assert_ne!(t.fill(Fill::User), Color::Reset);

        let full = Appearance {
            transparent: Surfaces::from_config("full", &[]),
            surface_opacity: 0.5,
        };
        let t = load_with(&paths, "lostra-dusk", full).unwrap();
        assert_eq!(
            (
                t.canvas_bg(),
                t.sidebar_bg(),
                t.status_bg(),
                t.popup_bg(),
                t.hint_bg(),
                t.chip_bg(),
                t.fill(Fill::Body)
            ),
            (
                Color::Reset,
                Color::Reset,
                Color::Reset,
                Color::Reset,
                Color::Reset,
                Color::Reset,
                Color::Reset
            )
        );
        // True background stays intact for contrast/accent fg.
        assert_ne!(t.background, Color::Reset);
        assert_eq!(t.selected_style().fg, Some(t.background));

        let zero_tint = Appearance {
            transparent: Surfaces::default(),
            surface_opacity: 0.0,
        };
        let t = load_with(&paths, "lostra-dusk", zero_tint).unwrap();
        assert_eq!(t.sidebar_bg(), t.background);
        assert_eq!(t.fill(Fill::User), t.background);

        let custom = Surfaces::from_config("custom", &["cards".into(), "status".into()]);
        assert_eq!(custom.to_names(), ["status", "cards"]);
        assert_eq!(describe("obsidian"), "minimal monochrome dark");
        assert_eq!(describe("terminal"), "uses your terminal palette");
        assert_eq!(describe("my-own"), "custom theme");
    }

    #[test]
    fn base16_schemes_load() {
        let scheme: String = (0..16)
            .map(|i| format!("base0{i:X} = \"{i:02x}{i:02x}{i:02x}\"\n"))
            .collect();
        assert_eq!(parse(&scheme, true).unwrap().error, Color::Rgb(8, 8, 8));
    }
}
