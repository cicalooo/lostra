//! Clipboard through wl-clipboard, then xclip, then OSC 52, which also works over SSH.
use base64::{Engine as _, prelude::BASE64_STANDARD as B64};
use std::io::Write;
use std::process::{Command, Stdio};

pub enum Clip {
    Image(Vec<u8>),
    Text(String),
    Empty,
}

fn output(program: &str, args: &[&str]) -> Option<Vec<u8>> {
    let out = Command::new(program).args(args).stdin(Stdio::null()).stderr(Stdio::null()).output().ok()?;
    (out.status.success() && !out.stdout.is_empty()).then_some(out.stdout)
}

pub fn read() -> Clip {
    let wayland = std::env::var_os("WAYLAND_DISPLAY").is_some();
    let types = if wayland { output("wl-paste", &["--list-types"]) } else { output("xclip", &["-selection", "clipboard", "-t", "TARGETS", "-o"]) };
    let types = String::from_utf8_lossy(&types.unwrap_or_default()).into_owned();
    let fetch = |kind: &str| {
        if wayland { output("wl-paste", &["--no-newline", "--type", kind]) } else { output("xclip", &["-selection", "clipboard", "-t", kind, "-o"]) }
    };
    if let Some(kind) = ["image/png", "image/jpeg", "image/webp", "image/bmp"].into_iter().find(|k| types.lines().any(|t| t == *k))
        && let Some(data) = fetch(kind)
    {
        return Clip::Image(data);
    }
    let text = if wayland { output("wl-paste", &["--no-newline"]) } else { output("xclip", &["-selection", "clipboard", "-o"]) };
    text.and_then(|t| String::from_utf8(t).ok()).map_or(Clip::Empty, Clip::Text)
}

fn pipe(program: &str, args: &[&str], text: &str) -> bool {
    let child = Command::new(program).args(args).stdin(Stdio::piped()).stdout(Stdio::null()).stderr(Stdio::null()).spawn();
    let Ok(mut child) = child else { return false };
    let wrote = child.stdin.take().is_some_and(|mut i| i.write_all(text.as_bytes()).is_ok());
    child.wait().is_ok_and(|s| s.success()) && wrote
}

pub fn write(text: &str) {
    let local = std::env::var_os("SSH_CONNECTION").is_none();
    if local && std::env::var_os("WAYLAND_DISPLAY").is_some() && pipe("wl-copy", &[], text) {
        return;
    }
    if local && std::env::var_os("DISPLAY").is_some() && pipe("xclip", &["-selection", "clipboard", "-in"], text) {
        return;
    }
    let mut out = std::io::stdout();
    let _ = write!(out, "\x1b]52;c;{}\x07", B64.encode(text));
    let _ = out.flush();
}

/// Empty the clipboard if it still holds `text`.
pub fn clear(text: &str) {
    if std::env::var_os("SSH_CONNECTION").is_some() {
        write("");
        return;
    }
    if !matches!(read(), Clip::Text(now) if now == text) {
        return;
    }
    let cleared = std::env::var_os("WAYLAND_DISPLAY").is_some()
        && Command::new("wl-copy")
            .arg("--clear")
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .status()
            .is_ok_and(|s| s.success());
    if !cleared {
        write("");
    }
}

/// Let the user select a screen region; the picture never touches the disk.
pub fn screenshot() -> anyhow::Result<Vec<u8>> {
    use anyhow::Context;
    if std::env::var_os("WAYLAND_DISPLAY").is_some() {
        let region = output("slurp", &[]).context("no region selected (needs slurp)")?;
        let region = String::from_utf8(region)?;
        return output("grim", &["-g", region.trim(), "-"]).context("grim could not take the screenshot");
    }
    output("maim", &["-s"]).context("no region selected (needs maim)")
}
