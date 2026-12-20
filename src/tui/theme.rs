use crate::config::Paths;
use anyhow::{Context, Result};
use ratatui::style::Color;
use std::str::FromStr;
use toml::Table;

const BUILT_IN: [(&str, &str); 6] = [
    ("lostra-dusk", include_str!("../../share/themes/lostra-dusk.toml")),
    ("lostra-dawn", include_str!("../../share/themes/lostra-dawn.toml")),
    ("ember", include_str!("../../share/themes/ember.toml")),
    ("glacier", include_str!("../../share/themes/glacier.toml")),
    ("phosphor", include_str!("../../share/themes/phosphor.toml")),
    ("high-contrast", include_str!("../../share/themes/high-contrast.toml")),
];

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
    /// keyword, string, comment, number, function, type
    pub code: [Color; 6],
}

pub fn names(paths: &Paths) -> Vec<String> {
    let mut names: Vec<String> = BUILT_IN.iter().map(|t| t.0.to_string()).chain(["terminal".into()]).collect();
    for entry in std::fs::read_dir(paths.config.join("themes")).into_iter().flatten().flatten() {
        let path = entry.path();
        if let Some(stem) = path.file_stem().and_then(|s| s.to_str()).filter(|_| path.extension().is_some_and(|e| e == "toml"))
            && !names.iter().any(|n| n == stem)
        {
            names.push(stem.into());
        }
    }
    names
}

pub fn load(paths: &Paths, name: &str) -> Result<Theme> {
    if std::env::var_os("NO_COLOR").is_some_and(|v| !v.is_empty()) {
        return Ok(uniform(Color::Reset));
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
            code: [Color::Magenta, Color::Green, Color::DarkGray, Color::Yellow, Color::Blue, Color::Cyan],
            ..uniform(Color::Reset)
        });
    }
    let custom = std::fs::read_to_string(paths.config.join("themes").join(format!("{name}.toml"))).ok();
    let text = custom.as_deref().or(BUILT_IN.iter().find(|t| t.0 == name).map(|t| t.1)).with_context(|| format!("no theme named {name:?}"))?;
    let truecolor = std::env::var("COLORTERM").is_ok_and(|v| v == "truecolor" || v == "24bit");
    parse(text, truecolor).with_context(|| format!("theme {name}"))
}

impl Theme {
    /// Card colors are made from the theme's own, so they fit every theme and light ones too.
    pub fn fill(&self, fill: super::markdown::Fill) -> Color {
        use super::markdown::Fill;
        let made = match fill {
            Fill::User => mix(self.background, self.user, 0.20),
            Fill::Head => mix(self.background, self.text, 0.10),
            Fill::Body => mix(self.background, self.text, 0.045),
        };
        if made == self.background && fill != Fill::Body { self.surface } else { made }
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
        _ => if t > 0.5 { b } else { a },
    }
}

fn uniform(c: Color) -> Theme {
    Theme { background: c, surface: c, text: c, muted: c, accent: c, user: c, assistant: c, tool: c, thinking: c, warning: c, error: c, code: [c; 6] }
}

fn parse(text: &str, truecolor: bool) -> Result<Theme> {
    let t: Table = text.parse()?;
    let get = |table: &Table, key: &str| -> Result<Color> {
        let raw = table.get(key).and_then(|v| v.as_str()).with_context(|| format!("{key} is missing"))?;
        let hex = if raw.len() == 6 && raw.chars().all(|c| c.is_ascii_hexdigit()) { format!("#{raw}") } else { raw.to_string() };
        let color = Color::from_str(&hex).ok().with_context(|| format!("{key}: {raw:?} is not a color"))?;
        Ok(if truecolor { color } else { indexed(color) })
    };
    // A Base16 scheme: base00 to base0F instead of named roles.
    if t.contains_key("base00") {
        let b = |n: &str| get(&t, &format!("base{n}")).or_else(|_| get(&t, &format!("base{}", n.to_lowercase())));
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
            code: [b("0E")?, b("0B")?, b("03")?, b("09")?, b("0D")?, b("0A")?],
        });
    }
    let code = t.get("code").and_then(|c| c.as_table()).context("[code] is missing")?;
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
        code: [get(code, "keyword")?, get(code, "string")?, get(code, "comment")?, get(code, "number")?, get(code, "function")?, get(code, "type")?],
    })
}

/// The nearest color of the 256-color cube or gray ramp.
fn indexed(c: Color) -> Color {
    let Color::Rgb(r, g, b) = c else { return c };
    let level = |v: u8| if v < 48 { 0u8 } else if v < 115 { 1 } else { (v - 35) / 40 };
    let value = |l: u8| if l == 0 { 0i32 } else { 55 + 40 * i32::from(l) };
    let off = |x: [i32; 3]| (x[0] - i32::from(r)).pow(2) + (x[1] - i32::from(g)).pow(2) + (x[2] - i32::from(b)).pow(2);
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
            if v <= 0.04045 { v / 12.92 } else { ((v + 0.055) / 1.055).powf(2.4) }
        };
        0.2126 * f(r) + 0.7152 * f(g) + 0.0722 * f(b)
    }

    #[test]
    fn built_in_themes_are_readable() {
        for (name, text) in BUILT_IN {
            let t = parse(text, true).unwrap();
            for (role, c) in [("text", t.text), ("muted", t.muted), ("accent", t.accent), ("user", t.user), ("tool", t.tool), ("thinking", t.thinking), ("warning", t.warning), ("error", t.error)] {
                // On the window and on every kind of card in the chat.
                for behind in [t.background, t.fill(Fill::User), t.fill(Fill::Head), t.fill(Fill::Body)] {
                    let (a, b) = (luminance(c), luminance(behind));
                    let ratio = (a.max(b) + 0.05) / (a.min(b) + 0.05);
                    assert!(ratio >= 4.5, "{name} {role} on {behind:?}: contrast {ratio:.2}");
                }
            }
            parse(text, false).unwrap();
        }
        assert_eq!(indexed(Color::Rgb(255, 0, 0)), Color::Indexed(196));
        assert_eq!(indexed(Color::Rgb(128, 128, 128)), Color::Indexed(244));
    }

    #[test]
    fn base16_schemes_load() {
        let scheme: String = (0..16).map(|i| format!("base0{i:X} = \"{i:02x}{i:02x}{i:02x}\"\n")).collect();
        assert_eq!(parse(&scheme, true).unwrap().error, Color::Rgb(8, 8, 8));
    }
}
