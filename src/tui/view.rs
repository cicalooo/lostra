//! Drawing. Reads the app state and records where things ended up, for the mouse and the cursor.
use super::keys::{ACTIONS, Scope};
use super::markdown::{self, Card, DRAWN, Doc, Fill, Row};
use super::theme::{Theme, mix};
use super::{App, Focus, Overlay};
use crate::config::Mode;
use crate::context::clip;
use crate::engine::State;
use crate::store::{Message, Part, Role};
use ratatui::Frame;
use ratatui::layout::{Constraint, Layout, Margin, Position, Rect};
use ratatui::style::{Color, Modifier, Style};
use ratatui::text::{Line, Span};
use ratatui::widgets::{Block, BorderType, Borders, Clear, Paragraph, Wrap};
use std::collections::{HashMap, HashSet};
use std::f32::consts::TAU;
use std::rc::Rc;
use std::time::Duration;
use unicode_width::UnicodeWidthStr;

pub const SPINNER: [&str; 8] = ["⠋", "⠙", "⠸", "⠴", "⠦", "⠇", "⠏", "⠹"];
const THUMB_ROWS_COMPACT: u16 = 10;
const THUMB_ROWS_FULL: u16 = 24;
const FILMSTRIP_ROWS: u16 = 12;
/// How much of the model's thinking shows while it thinks.
const LIVE_THINKING: usize = 16;
pub const FOLD_TIME: Duration = Duration::from_millis(160);
pub const UNFOLD_TIME: Duration = Duration::from_millis(110);

pub struct Block_ {
    pub doc: Doc,
    /// Index into the session's messages; None for the reply being written.
    pub message: Option<usize>,
}

/// One visible transcript: cached blocks and the first row of each.
#[derive(Default)]
pub struct Rows {
    pub blocks: Vec<Rc<Block_>>,
    pub starts: Vec<usize>,
    pub total: usize,
}

impl Rows {
    pub fn add(&mut self, block: Rc<Block_>) {
        self.starts.push(self.total);
        self.total += block.doc.rows.len();
        self.blocks.push(block);
    }
    pub fn locate(&self, row: usize) -> Option<(&Block_, usize)> {
        let i = self.starts.partition_point(|s| *s <= row).checked_sub(1)?;
        let block = &self.blocks[i];
        (row - self.starts[i] < block.doc.rows.len())
            .then(|| (block.as_ref(), row - self.starts[i]))
    }
    pub fn row(&self, row: usize) -> Option<&Row> {
        self.locate(row).map(|(b, i)| &b.doc.rows[i])
    }
    pub fn message_at(&self, row: usize) -> Option<usize> {
        self.locate(row.min(self.total.saturating_sub(1)))
            .and_then(|(b, _)| b.message)
    }
    pub fn start_of(&self, message: usize) -> Option<usize> {
        self.blocks
            .iter()
            .position(|b| b.message == Some(message))
            .map(|i| self.starts[i])
    }
}

/// Starts fast and settles.
fn ease(elapsed: Duration, length: Duration) -> f32 {
    let t = (elapsed.as_secs_f32() / length.as_secs_f32()).min(1.0);
    1.0 - (1.0 - t).powi(3)
}

pub fn tokens(n: usize) -> String {
    if n >= 1000 {
        format!("{}K", (n + 500) / 1000)
    } else {
        n.to_string()
    }
}

fn seconds(s: f32) -> String {
    if s >= 60.0 {
        format!("{}m {}s", s as u32 / 60, s as u32 % 60)
    } else {
        format!("{}s", s.round())
    }
}

/// A path the way people write it.
pub fn tilde(path: &str) -> String {
    let home = std::env::var("HOME").unwrap_or_default();
    match path.strip_prefix(&home) {
        Some(rest) if !home.is_empty() && (rest.is_empty() || rest.starts_with('/')) => {
            format!("~{rest}")
        }
        _ => path.into(),
    }
}

/// What a tool call is about, in one line.
fn gist(name: &str, args: &serde_json::Value) -> String {
    let text = |k: &str| {
        args[k]
            .as_str()
            .map(|s| s.lines().next().unwrap_or("").to_string())
    };
    match name {
        "grep" => format!(
            "{:?} in {}",
            text("pattern").unwrap_or_default(),
            tilde(&text("path").unwrap_or_default())
        ),
        _ => ["command", "query", "url", "path", "handle"]
            .iter()
            .find_map(|k| text(k))
            .map(|s| tilde(&s))
            .unwrap_or_else(|| {
                let pairs = args.as_object().into_iter().flatten();
                pairs
                    .map(|(k, v)| {
                        format!(
                            "{k} {}",
                            v.as_str().map_or_else(|| v.to_string(), str::to_string)
                        )
                    })
                    .collect::<Vec<_>>()
                    .join("  ")
                    .replace('\n', " ")
            }),
    }
}

/// What a message needs to know about its surroundings.
pub struct Look<'a> {
    pub t: &'a Theme,
    pub width: usize,
    pub sibling: Option<(u64, u64)>,
    /// Whether a section is open, by its number in the message and its usual state.
    pub open: &'a dyn Fn(usize, bool) -> bool,
    /// Arguments of the calls this message answers, by call id.
    pub args: &'a HashMap<&'a str, &'a str>,
    pub answered: &'a HashSet<&'a str>,
    pub show_thinking: bool,
    /// This message ends in thinking or tools and the next one goes on with them: they share one card.
    pub tight: bool,
    pub busy: bool,
    pub show_images: bool,
    pub full_media: bool,
    pub session_profile: &'a str,
    pub speaker: &'a str,
}

struct Section<'a> {
    doc: &'a mut Doc,
    key: Rc<str>,
    open: bool,
    edge: Color,
}

fn card(fill: Fill, edge: Color) -> Option<Card> {
    Some(Card {
        fill,
        edge: Some(edge),
    })
}

/// Thoughts and tool calls form cards, answers do not. Leave a line between the two.
fn part_ways(doc: &mut Doc, to_card: bool) {
    if doc
        .rows
        .last()
        .is_some_and(|r| r.line.width() > 0 && r.card.is_some_and(|c| c.edge.is_some()) != to_card)
    {
        doc.rows.push(Row::default());
    }
}

/// A text with a list of spans at the right end of the row.
fn justify_spans(spans: &mut Vec<Span<'static>>, mut right: Vec<Span<'static>>, width: usize) {
    let used: usize = spans.iter().map(|s| s.content.width()).sum();
    let rused: usize = right.iter().map(|s| s.content.width()).sum();
    spans.push(Span::raw(" ".repeat(width.saturating_sub(used + rused))));
    spans.append(&mut right);
}

/// A text with another one at the right end of the row.
fn justify(spans: &mut Vec<Span<'static>>, right: Span<'static>, width: usize) {
    justify_spans(spans, vec![right], width);
}

impl Section<'_> {
    fn head(&mut self, mut spans: Vec<Span<'static>>, t: &Theme) {
        part_ways(self.doc, true);
        spans.insert(
            0,
            Span::styled(
                if self.open { "▾ " } else { "▸ " },
                Style::new().fg(t.muted),
            ),
        );
        self.doc.rows.push(Row {
            line: Line::from(spans),
            fold: Some((self.key.clone(), true)),
            skip: 2,
            card: card(Fill::Head, self.edge),
            ..Default::default()
        });
    }
    fn body(&mut self, rows: impl IntoIterator<Item = Row>) {
        if self.open {
            let (key, edge) = (self.key.clone(), self.edge);
            self.doc.rows.extend(rows.into_iter().map(|r| Row {
                fold: Some((key.clone(), false)),
                card: card(Fill::Body, edge),
                ..r
            }));
        }
    }
}

fn changed_spans(line: &str, other: &str, base: Color, bg: Color) -> Vec<Span<'static>> {
    let mut pre = 0usize;
    for (a, b) in line.chars().zip(other.chars()) {
        if a != b {
            break;
        }
        pre += a.len_utf8();
    }
    let mut suf = 0usize;
    for (a, b) in line[pre..].chars().rev().zip(other[pre..].chars().rev()) {
        if a != b {
            break;
        }
        suf += a.len_utf8();
    }
    let end = line.len().saturating_sub(suf);
    let plain = Style::new().fg(base);
    if (pre == 0 && suf == 0) || pre >= end {
        return vec![Span::styled(line.to_string(), plain)];
    }
    let mark = Style::new()
        .fg(base)
        .bg(mix(bg, base, 0.30))
        .add_modifier(Modifier::BOLD);
    let mut out = Vec::with_capacity(3);
    if pre > 0 {
        out.push(Span::styled(line[..pre].to_string(), plain));
    }
    out.push(Span::styled(line[pre..end].to_string(), mark));
    if end < line.len() {
        out.push(Span::styled(line[end..].to_string(), plain));
    }
    out
}

pub fn diff_lines(text: &str, t: &Theme) -> Vec<(String, usize, Vec<Span<'static>>)> {
    let raw: Vec<String> = text.lines().map(|l| l.replace('\t', "    ")).collect();
    let mut out = Vec::new();
    let (mut old_ln, mut new_ln) = (0usize, 0usize);
    let mut i = 0;
    while i < raw.len() {
        let l = &raw[i];
        if let Some(rest) = l.strip_prefix("@@ line ") {
            let num = rest
                .split_whitespace()
                .next()
                .and_then(|s| s.parse::<usize>().ok())
                .unwrap_or(0);
            (old_ln, new_ln) = (num, num);
            out.push((
                "  ".into(),
                2,
                vec![Span::styled(l.clone(), Style::new().fg(t.muted))],
            ));
            i += 1;
            continue;
        }
        if l.starts_with('-') {
            let rem_start = i;
            while i < raw.len() && raw[i].starts_with('-') {
                i += 1;
            }
            let add_start = i;
            while i < raw.len() && raw[i].starts_with('+') {
                i += 1;
            }
            let rem = &raw[rem_start..add_start];
            let add = &raw[add_start..i];
            for (idx, line) in rem.iter().enumerate() {
                let body = &line[1..];
                let (gutter, skip, shown) = if old_ln > 0 {
                    let g = format!("  {old_ln:>4} - ");
                    let n = g.len();
                    old_ln += 1;
                    (g, n, body)
                } else {
                    ("  ".into(), 2, line.as_str())
                };
                let spans = match add.get(idx).filter(|_| old_ln > 0) {
                    Some(other) => changed_spans(shown, &other[1..], t.error, t.background),
                    None => vec![Span::styled(shown.to_string(), Style::new().fg(t.error))],
                };
                out.push((gutter, skip, spans));
            }
            for (idx, line) in add.iter().enumerate() {
                let body = &line[1..];
                let (gutter, skip, shown) = if new_ln > 0 {
                    let g = format!("  {new_ln:>4} + ");
                    let n = g.len();
                    new_ln += 1;
                    (g, n, body)
                } else {
                    ("  ".into(), 2, line.as_str())
                };
                let spans = match rem.get(idx).filter(|_| new_ln > 0) {
                    Some(other) => changed_spans(shown, &other[1..], t.success(), t.background),
                    None => vec![Span::styled(
                        shown.to_string(),
                        Style::new().fg(t.success()),
                    )],
                };
                out.push((gutter, skip, spans));
            }
            continue;
        }
        if let Some(body) = l.strip_prefix('+').filter(|_| new_ln > 0) {
            let g = format!("  {new_ln:>4} + ");
            let n = g.len();
            new_ln += 1;
            out.push((
                g,
                n,
                vec![Span::styled(body.to_string(), Style::new().fg(t.success()))],
            ));
        } else if let Some(body) = l.strip_prefix(' ').filter(|_| new_ln > 0) {
            let g = format!("  {new_ln:>4}   ");
            let n = g.len();
            old_ln += 1;
            new_ln += 1;
            out.push((
                g,
                n,
                vec![Span::styled(body.to_string(), Style::new().fg(t.text))],
            ));
        } else {
            let color = match l.chars().next() {
                Some('+') => t.success(),
                Some('-') => t.error,
                Some('@') => t.muted,
                _ => t.text,
            };
            out.push((
                "  ".into(),
                2,
                vec![Span::styled(l.clone(), Style::new().fg(color))],
            ));
        }
        i += 1;
    }
    out
}

fn diff_rows(text: &str, width: usize, t: &Theme) -> Vec<Row> {
    let muted = Style::new().fg(t.muted);
    diff_lines(text, t)
        .into_iter()
        .flat_map(|(gutter, skip, spans)| {
            markdown::wrap(&spans, width, &gutter, &" ".repeat(skip), muted, skip)
        })
        .collect()
}

pub fn message_block(m: &Message, look: &Look) -> Doc {
    let (t, width) = (look.t, look.width);
    let mut doc = Doc::default();
    let muted = Style::new().fg(t.muted);
    let mut about = Vec::new();
    if let Some((at, of)) = look.sibling {
        about.push(Span::styled(
            format!("version {at} of {of}  "),
            Style::new().fg(t.accent),
        ));
    }
    if m.pinned {
        about.push(Span::styled("★ pinned  ", Style::new().fg(t.warning)));
    }
    if m.role == Role::User {
        let mut head = vec![Span::styled(
            "▸ You",
            Style::new().fg(t.user).add_modifier(Modifier::BOLD),
        )];
        if !about.is_empty() {
            justify_spans(&mut head, std::mem::take(&mut about), width);
        }
        doc.rows.push(Row {
            line: Line::from(head),
            skip: DRAWN,
            ..Default::default()
        });
    }
    let calls = m.parts.iter().any(|p| matches!(p, Part::ToolCall { .. }));
    let mut i = 0;
    while i < m.parts.len() {
        let part = &m.parts[i];
        let key: Rc<str> = format!("{}/{i}", m.id).into();
        if let Part::Text { text } = part
            && let Some((vname, dur)) = parse_video_header(text)
        {
            let mut j = i + 1;
            let mut frames: Vec<(&str, &str, u32, u32)> = Vec::new();
            while j + 1 < m.parts.len() {
                if let (Part::Text { text: ts_text }, Part::Image { blob, w, h, .. }) =
                    (&m.parts[j], &m.parts[j + 1])
                    && let Some(ts) = parse_timestamp(ts_text)
                {
                    frames.push((ts, blob.as_str(), *w, *h));
                    j += 2;
                } else {
                    break;
                }
            }
            if !frames.is_empty() {
                let mut head = vec![Span::styled(
                    clip_width(
                        &format!("▶ {vname} · {dur} · {} frames", frames.len()),
                        width.saturating_sub(22),
                    ),
                    Style::new().fg(t.tool).add_modifier(Modifier::BOLD),
                )];
                justify(
                    &mut head,
                    Span::styled("Enter/click: preview", muted),
                    width,
                );
                doc.rows.push(Line::from(head).into());
                if !look.show_images {
                    doc.rows.push(
                        Line::styled("  (media hidden)", muted).into(),
                    );
                } else if !look.full_media {
                    let img_w = (width as u16).min(44);
                    let first = frames[0].1;
                    doc.rows.extend((0..THUMB_ROWS_COMPACT).map(|r| Row {
                        image: Some(markdown::InlineImage {
                            slots: vec![(first.to_string(), 0, img_w)],
                            row: r,
                            height: THUMB_ROWS_COMPACT,
                        }),
                        skip: DRAWN,
                        ..Default::default()
                    }));
                } else {
                    let chosen: Vec<usize> = pick_indices(frames.len(), 4);
                    let cols = if width >= 72 && chosen.len() > 2 {
                        chosen.len().min(4)
                    } else {
                        chosen.len().min(2)
                    };
                    let gap = 2u16;
                    let slot_w = (width as u16)
                        .saturating_sub(gap * (cols.saturating_sub(1) as u16))
                        / (cols.max(1) as u16);
                    for chunk in chosen.chunks(cols.max(1)) {
                        let mut cap_spans = Vec::new();
                        let mut slots = Vec::new();
                        for (pos, &fi) in chunk.iter().enumerate() {
                            let (ts, blob, _, _) = frames[fi];
                            if pos > 0 {
                                cap_spans.push(Span::raw(" ".repeat(gap as usize)));
                            }
                            let label = format!("{:<w$}", clip_width(ts, slot_w as usize), w = slot_w as usize);
                            cap_spans.push(Span::styled(label, muted));
                            let x_off = (pos as u16) * (slot_w + gap);
                            slots.push((blob.to_string(), x_off, slot_w));
                        }
                        doc.rows.push(Line::from(cap_spans).into());
                        doc.rows.extend((0..FILMSTRIP_ROWS).map(|r| Row {
                            image: Some(markdown::InlineImage {
                                slots: slots.clone(),
                                row: r,
                                height: FILMSTRIP_ROWS,
                            }),
                            skip: DRAWN,
                            ..Default::default()
                        }));
                    }
                }
                i = j;
                continue;
            }
        }
        i += 1;
        match part {
            Part::Reasoning { text, secs } => {
                let mut s = Section {
                    open: (look.open)(i, look.show_thinking),
                    key,
                    edge: t.thinking,
                    doc: &mut doc,
                };
                let label = if *secs >= 1.0 {
                    format!("◈ Thought for {}", seconds(*secs))
                } else {
                    "◈ Thought briefly".into()
                };
                s.head(vec![Span::styled(label, Style::new().fg(t.thinking))], t);
                s.body(markdown::plain(
                    text.trim(),
                    width,
                    Style::new().fg(t.thinking),
                    "  ",
                    muted,
                ));
            }
            Part::Text { text } if m.role == Role::User => doc.rows.extend(markdown::plain(
                text,
                width,
                Style::new().fg(t.text),
                "",
                muted,
            )),
            Part::Text { text } => {
                if text.trim().is_empty() {
                    continue;
                }
                part_ways(&mut doc, false);
                let mut body = markdown::render(text, width, t, true);
                let known = doc.codes.len();
                let known_links = doc.links.len();
                body.rows.iter_mut().for_each(|r| {
                    r.code = r.code.map(|c| c + known);
                    r.link = r.link.map(|l| l + known_links);
                });
                doc.rows.append(&mut body.rows);
                doc.codes.append(&mut body.codes);
                doc.links.append(&mut body.links);
            }
            Part::Document { name, text } => {
                let mut s = Section {
                    open: (look.open)(i, false),
                    key,
                    edge: t.tool,
                    doc: &mut doc,
                };
                let mut head = vec![Span::styled(
                    clip_width(&tilde(name), width.saturating_sub(16)),
                    Style::new().fg(t.tool),
                )];
                justify(
                    &mut head,
                    Span::styled(format!("{} lines", text.lines().count()), muted),
                    width.saturating_sub(2),
                );
                s.head(head, t);
                s.body(markdown::plain(text, width, muted, "  ", muted));
            }
            Part::Image { blob, name, w, h } => {
                if look.show_images {
                    let mut head = vec![Span::styled(
                        clip_width(&format!("▧ {name}  {w}×{h}"), width.saturating_sub(22)),
                        Style::new().fg(t.tool),
                    )];
                    justify(
                        &mut head,
                        Span::styled("Enter/click: preview", muted),
                        width,
                    );
                    doc.rows.push(Line::from(head).into());
                    let rows_h = if look.full_media {
                        THUMB_ROWS_FULL
                    } else {
                        THUMB_ROWS_COMPACT
                    };
                    let img_w = if look.full_media {
                        (width as u16).min(100)
                    } else {
                        (width as u16).min(44)
                    };
                    doc.rows.extend((0..rows_h).map(|r| Row {
                        image: Some(markdown::InlineImage {
                            slots: vec![(blob.clone(), 0, img_w)],
                            row: r,
                            height: rows_h,
                        }),
                        skip: DRAWN,
                        ..Default::default()
                    }));
                } else {
                    doc.rows.push(
                        Line::styled(
                            clip_width(&format!("▧ {name} (images hidden)"), width),
                            muted,
                        )
                        .into(),
                    );
                }
            }
            // An answered call is drawn with its result, a running one at the end of the chat.
            Part::ToolCall { id, name, args } => {
                if !look.busy && !look.answered.contains(id.as_str()) {
                    let args = serde_json::from_str(args).unwrap_or_default();
                    let mut line = vec![
                        Span::styled(format!("  ✗ {name}  "), Style::new().fg(t.warning)),
                        Span::styled(
                            clip_width(&gist(name, &args), width.saturating_sub(name.width() + 19)),
                            muted,
                        ),
                    ];
                    justify(
                        &mut line,
                        Span::styled("did not run", Style::new().fg(t.warning)),
                        width,
                    );
                    part_ways(&mut doc, true);
                    doc.rows.push(Row {
                        line: Line::from(line),
                        card: card(Fill::Head, t.warning),
                        ..Default::default()
                    });
                }
            }
            Part::ToolResult {
                id, name, text, ok, ..
            } => {
                let args: serde_json::Value = look
                    .args
                    .get(id.as_str())
                    .and_then(|a| serde_json::from_str(a).ok())
                    .unwrap_or_default();
                let edit = ["write_file", "edit_file"].contains(&name.as_str());
                let mut s = Section {
                    open: (look.open)(i, false),
                    key,
                    edge: if *ok { t.tool } else { t.error },
                    doc: &mut doc,
                };
                let count = |c: char| text.lines().skip(1).filter(|l| l.starts_with(c)).count();
                let sum = match (ok, edit) {
                    (false, _) => "failed".into(),
                    (_, true) => format!("+{} −{}", count('+'), count('-')),
                    _ => match text.lines().count() {
                        0 | 1 => String::new(),
                        n => format!("{n} lines"),
                    },
                };
                let room = width.saturating_sub(name.width() + sum.width() + 8);
                let (mark, color) = if *ok {
                    ("✓", t.success())
                } else {
                    ("✗", t.error)
                };
                let mut head = vec![
                    Span::styled(format!("{mark} {name}  "), Style::new().fg(color)),
                    Span::styled(
                        clip_width(&gist(name, &args), room),
                        Style::new().fg(t.text),
                    ),
                ];
                justify(
                    &mut head,
                    Span::styled(sum, if *ok { muted } else { Style::new().fg(t.error) }),
                    width.saturating_sub(2),
                );
                s.head(head, t);
                if !ok && !s.open {
                    // The reason is worth a line even when the rest stays closed.
                    let why = text.lines().find(|l| !l.trim().is_empty()).unwrap_or("");
                    let line = Line::styled(
                        format!("  {}", clip_width(why, width.saturating_sub(2))),
                        Style::new().fg(t.error),
                    );
                    s.doc.rows.push(Row {
                        line,
                        skip: 2,
                        card: card(Fill::Head, t.error),
                        ..Default::default()
                    });
                }
                if s.open && !edit {
                    let shown: String = match args["command"].as_str() {
                        Some(command) => command
                            .lines()
                            .enumerate()
                            .map(|(i, l)| format!("{} {l}\n", if i == 0 { "$" } else { " " }))
                            .collect(),
                        None if args.as_object().is_some_and(|o| o.len() > 1) => args
                            .as_object()
                            .into_iter()
                            .flatten()
                            .map(|(k, v)| {
                                format!(
                                    "{k}: {}\n",
                                    clip(
                                        &v.as_str().map_or_else(|| v.to_string(), str::to_string),
                                        500
                                    )
                                )
                            })
                            .collect(),
                        None => String::new(),
                    };
                    s.body(markdown::plain(
                        &shown,
                        width,
                        Style::new().fg(t.tool),
                        "  ",
                        muted,
                    ));
                }
                let shown: String = text
                    .lines()
                    .take(1000)
                    .map(|l| format!("{}\n", clip(l, 2000)))
                    .collect();
                s.body(if edit && *ok {
                    diff_rows(&shown, width, t)
                } else {
                    markdown::plain(&shown, width, muted, "  ", muted)
                });
            }
        }
    }
    if m.role == Role::Assistant && !calls {
        let mut right = Vec::new();
        let speaker = if !look.speaker.is_empty() {
            look.speaker
        } else {
            m.model.as_str()
        };
        if !speaker.is_empty() {
            let distinct = (!look.session_profile.is_empty() && m.model != look.session_profile)
                || look.sibling.is_some();
            let col = if distinct { t.accent } else { t.assistant };
            right.push(Span::styled(format!("◆ {speaker}"), Style::new().fg(col)));
        }
        if let Some(s) = m.stats.as_ref().filter(|s| s.output_tokens > 0) {
            let sep = if right.is_empty() { "" } else { "  ·  " };
            let drafts = s
                .draft_pct()
                .map_or(String::new(), |pct| format!("  ·  {pct:.0}% drafts"));
            right.push(Span::styled(
                format!(
                    "{sep}{} tok  ·  {:.1} tok/s{drafts}  ·  {}",
                    tokens(s.output_tokens as usize),
                    s.tps,
                    seconds(s.secs)
                ),
                muted,
            ));
        }
        if !right.is_empty() {
            justify_spans(&mut about, right, width);
        }
    }
    if !about.is_empty() {
        doc.rows.push(Row {
            line: Line::from(about),
            skip: DRAWN,
            ..Default::default()
        });
    }
    if m.role == Role::User {
        for row in &mut doc.rows {
            let fill = if row.card.is_some_and(|c| c.fill == Fill::Body) {
                Fill::Body
            } else {
                Fill::User
            };
            row.card = card(fill, t.user);
        }
    }
    if !look.tight && !doc.rows.is_empty() {
        doc.rows.push(Row::default());
    }
    doc
}

/// Whether a message starts and ends with thoughts or tools. None if it shows nothing.
fn ends(m: &Message, answered: &HashSet<&str>, busy: bool) -> Option<(bool, bool)> {
    let shown = |p: &Part| match p {
        Part::Reasoning { .. } | Part::ToolResult { .. } => Some(true),
        Part::ToolCall { id, .. } => (!busy && !answered.contains(id.as_str())).then_some(true),
        Part::Text { text } => (!text.trim().is_empty()).then_some(false),
        _ => Some(false),
    };
    let mut kinds = m.parts.iter().filter_map(shown);
    let first = kinds.next()?;
    Some((first, kinds.next_back().unwrap_or(first)))
}

pub fn clip_width(s: &str, width: usize) -> String {
    if s.width() <= width {
        return s.into();
    }
    let mut out = String::new();
    let mut used = 0;
    for c in s.chars() {
        let w = unicode_width::UnicodeWidthChar::width(c).unwrap_or(0);
        if used + w + 1 > width {
            break;
        }
        used += w;
        out.push(c);
    }
    out + "…"
}

/// Show only the first part of one section, for the moment it opens or closes.
fn trim_section(doc: &mut Doc, key: &str, share: f32, window: usize) {
    let inside = |r: &Row| r.fold.as_ref().is_some_and(|f| !f.1 && &*f.0 == key);
    let total = doc.rows.iter().filter(|r| inside(r)).count();
    let keep = (total.min(window) as f32 * share).ceil() as usize;
    let mut seen = 0;
    doc.rows.retain(|r| {
        !inside(r) || {
            seen += 1;
            seen <= keep
        }
    });
}

/// The newest words are still settling: they come up from the color behind them.
fn fade_tail(row: &mut Row, t: &Theme, behind: Color, columns: usize) {
    let mut cells: Vec<(char, Style)> = row
        .line
        .spans
        .iter()
        .flat_map(|s| s.content.chars().map(|c| (c, s.style)))
        .collect();
    let from = cells.len().saturating_sub(columns).max(row.skip as usize);
    for (i, cell) in cells.iter_mut().enumerate().skip(from) {
        let share = (i - from + 1) as f32 / columns as f32;
        cell.1 = cell
            .1
            .fg(mix(cell.1.fg.unwrap_or(t.text), behind, share * 0.65));
    }
    row.line = Line::from(
        cells
            .into_iter()
            .map(|(c, s)| Span::styled(c.to_string(), s))
            .collect::<Vec<_>>(),
    );
}

/// The reply as it is being written.
fn live_block(app: &mut App, width: usize) -> Doc {
    let t = app.theme;
    let muted = Style::new().fg(t.muted);
    let body_fill = t.fill(Fill::Body);
    let mut doc = Doc::default();
    let (reasoning, text) = &app.partial;
    let thinking = text.is_empty();
    // Once the answer starts, the thinking window closes by itself.
    let share = match app.answer_since {
        Some(since) if !app.show_thinking && !app.reduced => {
            1.0 - ease(since.elapsed(), FOLD_TIME * 2)
        }
        Some(_) if !app.show_thinking => 0.0,
        _ => 1.0,
    };
    if !reasoning.trim().is_empty() {
        let open = app
            .folds
            .get("live")
            .copied()
            .unwrap_or(thinking || app.show_thinking || share > 0.0);
        let mut s = Section {
            key: "live".into(),
            open,
            edge: t.thinking,
            doc: &mut doc,
        };
        let secs = app.think_secs();
        s.head(
            vec![Span::styled(
                if thinking {
                    format!("◈ Thinking  {}", seconds(secs))
                } else {
                    format!("◈ Thought for {}", seconds(secs))
                },
                Style::new().fg(t.thinking),
            )],
            &t,
        );
        // In a small window the thoughts leave room for what they are about.
        let most = LIVE_THINKING.min((app.areas.transcript.height as usize / 2).max(4));
        let cap = if app.show_thinking {
            usize::MAX
        } else {
            (most as f32 * share).ceil() as usize
        };
        // Wrap whole lines from the end, so only what is visible is laid out and nothing jumps around.
        let mut rows: Vec<Row> = Vec::new();
        for line in reasoning.trim().lines().rev() {
            if rows.len() > cap {
                break;
            }
            let mut wrapped = markdown::plain(
                if line.is_empty() { " " } else { line },
                width,
                Style::new().fg(t.thinking),
                "  ",
                muted,
            );
            wrapped.append(&mut rows);
            rows = wrapped;
        }
        let hidden = rows.len().saturating_sub(cap);
        rows.drain(..hidden);
        if hidden > 0 && rows.len() >= 4 {
            for (row, share) in rows.iter_mut().zip([0.65, 0.35]) {
                row.line
                    .spans
                    .iter_mut()
                    .for_each(|s| s.style.fg = s.style.fg.map(|c| mix(c, body_fill, share)));
            }
        }
        if thinking
            && !app.reduced
            && let Some(last) = rows.last_mut()
        {
            fade_tail(last, &t, body_fill, 12);
        }
        s.body(rows);
    }
    if !text.is_empty() {
        if app
            .live_doc
            .as_ref()
            .is_none_or(|l| (l.0, l.1) != (text.len(), width))
        {
            // Plain code while it streams; colors come when the message is done.
            app.live_doc = Some((text.len(), width, markdown::render(text, width, &t, false)));
        }
        let mut body = app
            .live_doc
            .as_ref()
            .map(|l| l.2.clone())
            .unwrap_or_default();
        if !app.reduced
            && let Some(last) = body.rows.iter_mut().rev().find(|r| r.skip != DRAWN)
        {
            fade_tail(
                last,
                &t,
                if last.card.is_some() {
                    body_fill
                } else {
                    t.background
                },
                14,
            );
        }
        part_ways(&mut doc, false);
        doc.rows.append(&mut body.rows);
        doc.codes = body.codes;
    }
    if let Some(v) = &app.view {
        let last = v
            .messages
            .iter()
            .rposition(|m| m.role != Role::Tool)
            .filter(|i| v.messages[*i].role == Role::Assistant);
        let answered = last.map(|i| around(&v.messages, i).1).unwrap_or_default();
        let last = last.map(|i| &v.messages[i]);
        let spin = if app.reduced {
            "•"
        } else {
            SPINNER[app.frame % 8]
        };
        for part in last.into_iter().flat_map(|m| &m.parts) {
            if let Part::ToolCall { id, name, args } = part
                && !answered.contains(id.as_str())
            {
                let args = serde_json::from_str(args).unwrap_or_default();
                let line = vec![
                    Span::styled(format!("  {spin} ⚙ {name}  "), Style::new().fg(t.tool)),
                    Span::styled(
                        clip_width(&gist(name, &args), width.saturating_sub(name.width() + 10)),
                        Style::new().fg(t.text),
                    ),
                ];
                part_ways(&mut doc, true);
                doc.rows.push(Row {
                    line: Line::from(line),
                    card: card(Fill::Head, t.tool),
                    ..Default::default()
                });
            }
        }
    }
    if !doc.rows.is_empty() {
        doc.rows.push(Row::default());
    }
    doc
}

/// The arguments behind the results in a message, and which of its calls were answered. Engines may use the same
/// call ids again in later replies, so only the neighbours count.
fn around(messages: &[Message], at: usize) -> (HashMap<&str, &str>, HashSet<&str>) {
    let calls = messages[..=at]
        .iter()
        .rev()
        .find(|m| m.role != Role::Tool)
        .into_iter()
        .flat_map(|m| &m.parts);
    let results = messages[at + 1..]
        .iter()
        .take_while(|m| m.role == Role::Tool)
        .flat_map(|m| &m.parts);
    (
        calls
            .filter_map(|p| {
                if let Part::ToolCall { id, args, .. } = p {
                    Some((id.as_str(), args.as_str()))
                } else {
                    None
                }
            })
            .collect(),
        results
            .filter_map(|p| {
                if let Part::ToolResult { id, .. } = p {
                    Some(id.as_str())
                } else {
                    None
                }
            })
            .collect(),
    )
}

/// Lay out the transcript, reusing finished messages that have not changed.
pub fn layout(app: &mut App, width: usize) {
    let look = (
        width,
        app.theme_name.clone(),
        app.show_thinking,
        app.cfg.ui.images,
        app.cfg.ui.image_preview.clone(),
    );
    if app.cache_key != look {
        app.cache.clear();
        app.cache_key = look;
    }
    if app
        .fold_anim
        .as_ref()
        .is_some_and(|a| a.1.elapsed() >= FOLD_TIME)
    {
        app.fold_anim = None;
    }
    let mut rows = Rows::default();
    let window = app.areas.transcript.height.max(1) as usize;
    let busy = app.busy();
    if let Some(v) = &app.view {
        let near: Vec<_> = (0..v.messages.len())
            .map(|i| around(&v.messages, i))
            .collect();
        let shapes: Vec<_> = v
            .messages
            .iter()
            .zip(&near)
            .map(|(m, n)| ends(m, &n.1, busy))
            .collect();
        // How the reply that is being written starts.
        let live = busy.then(|| !app.partial.0.trim().is_empty() || app.partial.1.is_empty());
        for (i, m) in v.messages.iter().enumerate() {
            let sibling = v.siblings.get(&m.id).copied();
            let anim = app
                .fold_anim
                .as_ref()
                .filter(|a| a.0.split_once('/').is_some_and(|k| k.0 == m.id));
            let open = |part: usize, usual: bool| {
                let key = format!("{}/{part}", m.id);
                // While it closes, the section is still drawn.
                anim.is_some_and(|a| a.0 == key) || app.folds.get(&key).copied().unwrap_or(usual)
            };
            let next = shapes[i + 1..]
                .iter()
                .flatten()
                .next()
                .map(|s| s.0)
                .or(live);
            let tight = shapes[i].is_some_and(|s| s.1) && next == Some(true);
            let (args, answered) = &near[i];
            let speaker = app.personality_display();
            let look = Look {
                t: &app.theme,
                width,
                sibling,
                open: &open,
                args,
                answered,
                show_thinking: app.show_thinking,
                tight,
                busy,
                show_images: app.cfg.ui.images,
                full_media: app.cfg.ui.image_preview == "full",
                session_profile: &v.session.profile,
                speaker: &speaker,
            };
            let block = if let Some((key, since, opening)) = anim {
                let mut doc = message_block(m, &look);
                let share = ease(since.elapsed(), FOLD_TIME);
                trim_section(
                    &mut doc,
                    key,
                    if *opening { share } else { 1.0 - share },
                    window,
                );
                Rc::new(Block_ {
                    doc,
                    message: Some(i),
                })
            } else {
                // Two bits per section: what it does when it is usually closed, and when it is usually open.
                let mask = (0..m.parts.len().min(64)).fold(0u128, |bits, p| {
                    bits | (u128::from(open(p, false)) << p)
                        | (u128::from(open(p, true)) << (64 + p))
                });
                let key = (i, m.id.clone(), sibling, mask, (m.pinned, tight, busy));
                app.cache
                    .entry(key)
                    .or_insert_with(|| {
                        Rc::new(Block_ {
                            doc: message_block(m, &look),
                            message: Some(i),
                        })
                    })
                    .clone()
            };
            rows.add(block);
            for c in v
                .compactions
                .iter()
                .filter(|c| c.upto == m.id && c.kind != "draft")
            {
                let what = if c.kind == "summary" {
                    "turns above are summarised for the model"
                } else {
                    "turns above reach the model without their old tool output"
                };
                let text = format!(
                    "{} {what}, which saves {} tokens. You still have all of it.",
                    c.turns,
                    tokens(c.saved)
                );
                let mut doc = Doc::default();
                doc.rows.extend(markdown::plain(
                    &text,
                    width,
                    Style::new().fg(app.theme.warning),
                    "┄ ",
                    Style::new().fg(app.theme.muted),
                ));
                doc.rows.push(Row::default());
                rows.add(Rc::new(Block_ {
                    doc,
                    message: Some(i),
                }));
            }
        }
    }
    if busy {
        let doc = live_block(app, width);
        rows.add(Rc::new(Block_ { doc, message: None }));
    }
    app.rows = rows;
}

pub fn draw(f: &mut Frame, app: &mut App) {
    let t = app.theme;
    let area = f.area();
    f.render_widget(
        Block::new().style(Style::new().bg(t.canvas_bg()).fg(t.text)),
        area,
    );
    if area.width < 24 || area.height < 8 {
        let msg = format!(
            "Window is {}×{}\nResize to at least 24×8",
            area.width, area.height
        );
        let rect = centered(area, area.width, 2.min(area.height));
        f.render_widget(
            Paragraph::new(msg)
                .centered()
                .style(Style::new().fg(t.muted)),
            rect,
        );
        return;
    }
    if let Some(gate) = &app.gate {
        draw_gate(f, area, gate, app.has_keyring, &t);
        return;
    }
    if app.profiles.is_some() {
        super::profiles::draw(f, area, app);
        draw_overlay(f, area, app);
        return;
    }
    let side = if app.sidebar && area.width >= 70 {
        30
    } else {
        0
    };
    let [list, main] =
        Layout::horizontal([Constraint::Length(side), Constraint::Min(20)]).areas(area);
    app.areas.sidebar = list;
    if side > 0 {
        draw_sidebar(f, list, app);
    }
    let [body, status] = Layout::vertical([Constraint::Min(3), Constraint::Length(1)]).areas(main);
    let content = if body.width > 124 {
        let pad = (body.width - 120) / 2;
        Rect {
            x: body.x + pad,
            width: 120,
            ..body
        }
    } else {
        body
    };
    let inner = content.width.saturating_sub(4) as usize;
    let input_rows = if app.approval().is_some() {
        0
    } else {
        app.input.lines(inner).len().clamp(1, 10) as u16
    };
    let chips = u16::from(!app.chips.is_empty() || app.editing.is_some());
    let approval = app.approval().map(|a| {
        (a.preview.lines().count() as u16 + 5 + a.folders.len() as u16)
            .clamp(7, (area.height / 2).max(7))
    });
    let bottom = approval.unwrap_or(input_rows + 2 + chips);
    let said =
        notice_lines(app, content.width.saturating_sub(4)).clamp(1, 6.min(area.height / 4).max(1));
    let header_h = u16::from(body.height >= 10);
    app.areas.preview_thumbs.clear();
    let visual_chips = app
        .chips
        .iter()
        .any(|c| c.parts.iter().any(|p| matches!(p, Part::Image { .. })));
    let entry_preview_h = if approval.is_some()
        || !app.cfg.ui.images
        || app.cfg.ui.attachment_preview == "off"
        || !visual_chips
        || body.height < 18
    {
        0
    } else if app.cfg.ui.attachment_preview == "full" {
        13.min(body.height / 2).max(7)
    } else {
        7.min(body.height / 3).max(5)
    };
    let [header, transcript, notice, preview_area, box_area] = Layout::vertical([
        Constraint::Length(header_h),
        Constraint::Min(3),
        Constraint::Length(said),
        Constraint::Length(entry_preview_h),
        Constraint::Length(bottom),
    ])
    .areas(content);
    if header_h > 0 {
        draw_header(f, header, app);
    }
    draw_transcript(f, transcript, app);
    draw_notice(f, notice, app);
    if entry_preview_h > 0 {
        draw_entry_preview(f, preview_area, app);
    }
    if approval.is_some() {
        draw_approval(f, box_area, app);
    } else {
        draw_input(f, box_area, chips, app);
        draw_hints(f, content, box_area, app);
    }
    draw_status(f, status, app);
    draw_overlay(f, area, app);
}

fn framed(title: &str, color: ratatui::style::Color, t: &Theme) -> Block<'static> {
    Block::bordered()
        .border_type(BorderType::Rounded)
        .border_style(Style::new().fg(color))
        .title(Span::styled(
            format!(" {title} "),
            Style::new().fg(color).add_modifier(Modifier::BOLD),
        ))
        .style(Style::new().bg(t.popup_bg()).fg(t.text))
}

fn centered(area: Rect, width: u16, height: u16) -> Rect {
    let (w, h) = (width.min(area.width), height.min(area.height));
    Rect::new(
        area.x + (area.width - w) / 2,
        area.y + (area.height - h) / 2,
        w,
        h,
    )
}

fn draw_gate(f: &mut Frame, area: Rect, gate: &super::Gate, has_keyring: bool, t: &Theme) {
    let mut lines: Vec<Line> = vec![Line::default()];
    let title = match (&gate.recovery, gate.create) {
        (Some(code), _) => {
            lines.push("Your recovery code:".into());
            lines.push(Line::default());
            lines.push(Line::styled(
                code.clone(),
                Style::new().fg(t.accent).add_modifier(Modifier::BOLD),
            ));
            if gate.keyring_enrolled {
                lines.push(Line::styled(
                    "✓ Auto-unlock enabled via desktop keyring.",
                    Style::new().fg(t.success()),
                ));
            } else if let Some(err) = &gate.error {
                lines.push(Line::styled(
                    format!("Keyring not enabled: {err}"),
                    Style::new().fg(t.warning),
                ));
            }
            lines.push(Line::default());
            lines.push("Write it down now. It is not stored anywhere. If you lose access to the keyring/passphrase and this code, your chats cannot be recovered.".into());
            lines.push(Line::default());
            lines.push(Line::styled(
                "Press Enter when you have saved it.",
                Style::new().fg(t.muted),
            ));
            "Recovery code"
        }
        (None, true) => {
            lines.push("Encrypted on disk (SQLCipher + XChaCha20-Poly1305).".into());
            lines.push(Line::default());
            if gate.first.is_some() {
                lines.push("Type the passphrase again:".into());
            } else {
                lines.push(
                    "Press Enter to unlock automatically with your desktop keyring,".into(),
                );
                lines.push("or type an optional passphrase (8+ characters):".into());
            }
            "Welcome to Lostra"
        }
        (None, false) => {
            lines.push(
                if has_keyring {
                    "Press Enter to unlock with desktop keyring, or type passphrase / recovery code:"
                } else {
                    "Passphrase or recovery code:"
                }
                .into(),
            );
            "Lostra is locked"
        }
    };
    let rect = centered(area, 64, 15);
    let inner = rect.inner(Margin::new(3, 1));
    let field = lines.len();
    if gate.recovery.is_none() {
        let before_chars = gate.input.text[..gate.input.cursor].chars().count();
        let all_chars = gate.input.text.chars().count();
        let avail = (inner.width as usize).saturating_sub(3);
        let skip = before_chars.saturating_sub(avail);
        let shown_n = all_chars.saturating_sub(skip).min(avail);
        lines.push(Line::styled(
            format!("› {}", "•".repeat(shown_n)),
            Style::new().fg(t.accent),
        ));
        lines.push(Line::default());
        lines.push(match (&gate.error, gate.working) {
            (_, true) => Line::styled("Working…", Style::new().fg(t.muted)),
            (Some(e), _) => Line::styled(e.clone(), Style::new().fg(t.error)),
            _ => Line::styled("Enter continues, Ctrl+Q quits", Style::new().fg(t.muted)),
        });
    }
    f.render_widget(framed(title, t.accent, t), rect);
    let text = Paragraph::new(lines.clone()).wrap(Wrap { trim: false });
    f.render_widget(text, inner);
    if gate.recovery.is_none() {
        let above = Paragraph::new(lines[..field].to_vec())
            .wrap(Wrap { trim: false })
            .line_count(inner.width) as u16;
        let before_chars = gate.input.text[..gate.input.cursor].chars().count();
        let avail = (inner.width as usize).saturating_sub(3);
        let cur_col = before_chars.min(avail) as u16;
        let x = inner.x + 2 + cur_col;
        f.set_cursor_position(Position::new(
            x.min(inner.right().saturating_sub(1)),
            inner.y + above,
        ));
    }
}

fn age_short(updated: i64) -> String {
    let diff = crate::store::now().saturating_sub(updated);
    if diff < 60 {
        "now".into()
    } else if diff < 3600 {
        format!("{}m", diff / 60)
    } else if diff < 86_400 {
        format!("{}h", diff / 3600)
    } else if diff < 30 * 86_400 {
        format!("{}d", diff / 86_400)
    } else {
        format!("{}mo", diff / (30 * 86_400))
    }
}

fn draw_header(f: &mut Frame, area: Rect, app: &App) {
    let t = &app.theme;
    let muted = Style::new().fg(t.muted);
    f.render_widget(Block::new().style(Style::new().bg(t.header_bg())), area);
    let mut left = vec![Span::raw("  ")];
    if app.focus == Focus::Transcript {
        left.push(Span::styled(" READING ", t.badge_style(t.accent)));
        left.push(Span::raw(" "));
    }
    let title = app
        .view
        .as_ref()
        .map_or("New chat", |v| v.session.title.as_str());
    left.push(Span::styled(
        clip_width(title, (area.width as usize / 2).max(12)),
        Style::new().fg(t.text).add_modifier(Modifier::BOLD),
    ));
    if let Some(v) = &app.view {
        if v.session.pinned {
            left.push(Span::styled("  ★", Style::new().fg(t.warning)));
        }
        if v.session.archived {
            left.push(Span::styled("  [archived]", muted));
        }
        for tag in v.session.tags.iter().take(3) {
            left.push(Span::styled(format!("  #{tag}"), Style::new().fg(t.accent)));
        }
    }
    let mut right = Vec::new();
    let who = app.personality_display();
    if !who.is_empty() {
        right.push(Span::styled(
            format!("@{who}"),
            Style::new().fg(t.assistant).add_modifier(Modifier::BOLD),
        ));
        right.push(Span::raw("  "));
    }
    match app.mode {
        Mode::Default => {}
        Mode::Plan => {
            right.push(Span::styled(" PLAN ", t.badge_style(t.tool)));
            right.push(Span::raw("  "));
        }
        Mode::Yeet => {
            right.push(Span::styled(" YEET ", t.badge_style(t.error)));
            right.push(Span::raw("  "));
        }
    }
    if (app.cwd_open || app.mode == Mode::Yeet)
        && let Some(rule_file) = [".lostra.md", "AGENTS.md"]
            .into_iter()
            .find(|n| app.cwd.join(n).is_file())
    {
        right.push(Span::styled(
            format!("{rule_file}  "),
            Style::new().fg(t.tool),
        ));
    }
    right.push(Span::styled(
        format!(
            "{}  ",
            clip_width(&tilde(&app.cwd.display().to_string()), 24)
        ),
        muted,
    ));
    let left_line = Line::from(left);
    let right_line = Line::from(right);
    let rw = right_line.width() as u16;
    if left_line.width() as u16 + rw < area.width {
        f.render_widget(
            right_line,
            Rect {
                x: area.right().saturating_sub(rw),
                width: rw,
                ..area
            },
        );
    }
    f.render_widget(left_line, area);
}

fn draw_sidebar(f: &mut Frame, area: Rect, app: &mut App) {
    let t = app.theme;
    let focused = app.focus == Focus::Sidebar;
    let bg = t.sidebar_bg();
    let edge = if focused {
        t.border_focus()
    } else {
        t.border()
    };
    let block = Block::new()
        .borders(Borders::RIGHT)
        .border_style(Style::new().fg(edge))
        .style(Style::new().bg(bg));
    let inner = block.inner(area).inner(Margin::new(1, 0));
    f.render_widget(block, area);
    let width = inner.width as usize;
    let shown = app.shown_sessions();
    let heading = if app.filter.is_empty() && !app.filtering {
        if app.show_archived {
            format!("Archived ({})", shown.len())
        } else {
            format!("Chats ({})", shown.len())
        }
    } else {
        format!("/{}{}", app.filter, if app.filtering { "▍" } else { "" })
    };
    let mut lines = vec![(
        Line::styled(
            heading,
            Style::new()
                .fg(if focused { t.accent } else { t.muted })
                .add_modifier(Modifier::BOLD),
        ),
        None,
    )];
    let mut group = "";
    let mut selected_row = 0;
    if shown.is_empty() {
        lines.push((Line::default(), None));
        let empty = if !app.filter.is_empty() {
            "No matches"
        } else if app.show_archived {
            "No archived chats"
        } else {
            "No chats yet"
        };
        lines.push((Line::styled(empty, Style::new().fg(t.muted)), None));
    }
    for (i, s) in shown.iter().enumerate() {
        let g = super::group(s);
        if g != group {
            group = g;
            lines.push((Line::default(), None));
            lines.push((Line::styled(g, Style::new().fg(t.muted)), None));
        }
        let open = app.view.as_ref().is_some_and(|v| v.session.id == s.id);
        let busy = app.busy_sessions.contains(&s.id);
        let mark = if busy {
            SPINNER[app.frame % 8]
        } else if open {
            "▌"
        } else {
            " "
        };
        let selected = focused && i == app.side_index;
        let mut style = Style::new().fg(if open { t.accent } else { t.text });
        let mut meta_style = Style::new().fg(t.muted);
        if selected {
            style = t.selected_style();
            meta_style = style;
            selected_row = lines.len();
        } else if open && !focused {
            selected_row = lines.len();
        }
        let age = age_short(s.updated);
        let meta = match s.tags.first() {
            Some(tag) if width >= 24 => format!("#{} {age}", clip_width(tag, 7)),
            _ => age,
        };
        let room = width.saturating_sub(meta.width() + 3);
        let text = clip_width(&s.title, room);
        let pad = " ".repeat(width.saturating_sub(text.width() + meta.width() + 2));
        lines.push((
            Line::from(vec![
                Span::styled(format!("{mark} {text}{pad}"), style),
                Span::styled(meta, meta_style),
            ]),
            Some(i),
        ));
    }
    let skip = (selected_row + 2).saturating_sub(inner.height as usize);
    app.areas.side_rows = lines
        .iter()
        .skip(skip)
        .take(inner.height as usize)
        .map(|l| l.1)
        .collect();
    let text: Vec<Line> = lines.into_iter().skip(skip).map(|l| l.0).collect();
    f.render_widget(Paragraph::new(text), inner);
}

fn draw_empty(f: &mut Frame, area: Rect, app: &App) {
    let t = &app.theme;
    let muted = Style::new().fg(t.muted);
    let cwd = tilde(&app.cwd.display().to_string());
    let folder = match app.mode {
        Mode::Yeet => "full access from here",
        _ if app.cwd_open => "open to this chat",
        _ => "not opened: too wide; use /cd or /allow",
    };
    let effort = app
        .view
        .as_ref()
        .map_or("high", |v| v.session.think.as_str());
    let name = app.profile_name();
    let (prof_label, prof_desc) = if name.is_empty() {
        (
            "No model yet".into(),
            "press Ctrl+P and n to add a model file".into(),
        )
    } else {
        (
            name,
            format!("{} context, thinking {effort}", tokens(app.ctx)),
        )
    };
    let cwd_label = clip_width(&cwd, 23);
    let entries = [
        (prof_label, prof_desc, t.text),
        (cwd_label, folder.into(), t.text),
        (String::new(), String::new(), t.text),
        (
            "/".into(),
            "every command, explained as you type".into(),
            t.accent,
        ),
        (
            "↑/↓".into(),
            "cycle previous messages and commands".into(),
            t.accent,
        ),
        (
            "Shift+Tab".into(),
            "switch between default, plan and yeet mode".into(),
            t.accent,
        ),
        (
            "Ctrl+P".into(),
            "models, sampling and prompts".into(),
            t.accent,
        ),
        (
            "/settings".into(),
            "themes, transparency and session cleanup".into(),
            t.accent,
        ),
        ("F1".into(), "all keybindings".into(), t.accent),
    ];
    let col = entries
        .iter()
        .map(|(a, _, _)| a.width())
        .max()
        .unwrap_or(14)
        .clamp(12, 24)
        + 2;
    let mut lines = vec![
        Line::styled(
            "What do you need?",
            Style::new().fg(t.accent).add_modifier(Modifier::BOLD),
        ),
        Line::default(),
    ];
    for (a, b, color) in entries {
        if a.is_empty() && b.is_empty() {
            lines.push(Line::default());
        } else {
            let pad = " ".repeat(col.saturating_sub(a.width()));
            lines.push(Line::from(vec![
                Span::styled(format!("{a}{pad}"), Style::new().fg(color)),
                Span::styled(b, muted),
            ]));
        }
    }
    if let State::Failed { error } = &app.engine {
        lines.extend([
            Line::default(),
            Line::styled(format!("✗ {}", clip(error, 500)), Style::new().fg(t.error)),
        ]);
    }
    let y = area.height.saturating_sub(lines.len() as u16) / 3;
    f.render_widget(
        Paragraph::new(lines).wrap(Wrap { trim: false }),
        Rect {
            y: area.y + y,
            height: area.height - y,
            ..area
        },
    );
}

fn draw_transcript(f: &mut Frame, area: Rect, app: &mut App) {
    let t = app.theme;
    let inner = area.inner(Margin::new(2, 0));
    app.areas.transcript = inner;
    if inner.height == 0 || inner.width == 0 {
        return;
    }
    let prev_total = app.rows.total;
    layout(app, inner.width as usize);
    if !app.find_query.is_empty() && app.rows.total != prev_total {
        app.update_find(None);
    }
    let height = inner.height as usize;
    let max = app.rows.total.saturating_sub(height);
    if app.follow {
        app.scroll = max;
        app.cursor = app.rows.total.saturating_sub(1);
    }
    app.scroll = app.scroll.min(max);
    if app.rows.total == 0 {
        draw_empty(f, inner, app);
        return;
    }
    let focused = app.focus == Focus::Transcript;
    let selection = app.selection_range();
    let chosen = t.selection_style(Style::new());
    let here = t.cursor_bg();
    let mut images: Vec<(Rect, String)> = Vec::new();
    for y in 0..height.min(app.rows.total) {
        let at = app.scroll + y;
        let Some(row) = app.rows.row(at) else {
            continue;
        };
        let rect = Rect {
            y: inner.y + y as u16,
            height: 1,
            ..inner
        };
        if let Some(card) = row.card {
            // As wide as the message box below, with its edge in line with the frame.
            f.buffer_mut().set_style(
                Rect {
                    x: area.x,
                    width: area.width,
                    ..rect
                },
                Style::new().bg(t.fill(card.fill)),
            );
            if let Some(edge) = card.edge {
                f.buffer_mut()[(area.x, rect.y)]
                    .set_symbol("▌")
                    .set_fg(edge);
            }
        }
        f.render_widget(&row.line, rect);
        if let Some(img) = &row.image
            && img.row == 0
            && y + img.height as usize <= height
        {
            for (blob, x_off, w) in &img.slots {
                let sw = (*w).min(inner.width.saturating_sub(*x_off));
                if sw > 0 {
                    images.push((
                        Rect {
                            x: inner.x + x_off,
                            width: sw,
                            height: img.height,
                            ..rect
                        },
                        blob.clone(),
                    ));
                }
            }
        }
        if let Some(((r0, c0), (r1, c1))) = selection {
            if (r0..=r1).contains(&at) && row.skip != DRAWN {
                let from = if at == r0 { c0 } else { 0 }.max(row.skip as usize) as u16;
                let to = (if at == r1 { c1 + 1 } else { usize::MAX }).min(row.line.width()) as u16;
                let x = (inner.x + from).min(inner.right());
                let span = Rect {
                    x,
                    width: (inner.x + to).min(inner.right()).saturating_sub(x),
                    ..rect
                };
                f.buffer_mut().set_style(span, chosen);
            }
        } else {
            if focused && at == app.cursor {
                f.buffer_mut().set_style(
                    Rect {
                        x: area.x,
                        width: area.width,
                        ..rect
                    },
                    Style::new().bg(here),
                );
            }
            if !app.find_hits.is_empty() {
                for (hi, &(hr, c0, c1)) in app.find_hits.iter().enumerate() {
                    if hr == at {
                        let x = (inner.x + c0 as u16).min(inner.right());
                        let w = (inner.x + c1 as u16).min(inner.right()).saturating_sub(x);
                        let st = if hi == app.find_index {
                            t.warn_badge_style()
                        } else {
                            t.find_inactive_style()
                        };
                        f.buffer_mut().set_style(
                            Rect {
                                x,
                                width: w,
                                ..rect
                            },
                            st,
                        );
                    }
                }
            }
        }
    }
    for (rect, blob) in images {
        let key = (blob, rect.width, rect.height);
        match app.images.get(&key) {
            Some(Some(image)) => f.render_widget(ratatui_image::Image::new(image), rect),
            Some(None) => {}
            None => app.wanted_images.push(key),
        }
    }
    if !app.follow {
        let left = app.rows.total - (app.scroll + height).min(app.rows.total);
        if left > 0 && inner.height > 0 {
            let text = format!(" {left} more ↓ ");
            let w = text.width() as u16;
            let rect = Rect::new(
                inner.right().saturating_sub(w),
                inner.bottom().saturating_sub(1),
                w,
                1,
            );
            f.render_widget(Line::styled(text, t.selected_style()), rect);
        }
    }
}

fn notice_text(app: &App) -> Option<Paragraph<'_>> {
    let (text, error, _) = app.notice.as_ref()?;
    let prefix = if *error { "✗ " } else { "• " };
    let style = Style::new().fg(if *error {
        app.theme.error
    } else {
        app.theme.warning
    });
    Some(
        Paragraph::new(format!("{prefix}{}", text.trim()))
            .style(style)
            .wrap(Wrap { trim: true }),
    )
}

/// Errors can need several rows: an engine that does not start says why in its last lines.
pub fn notice_lines(app: &App, width: u16) -> u16 {
    notice_text(app).map_or(0, |p| p.line_count(width) as u16)
}

pub fn draw_notice(f: &mut Frame, area: Rect, app: &App) {
    let inner = area.inner(Margin::new(2, 0));
    if let Some(text) = notice_text(app) {
        // The end of a long message is the part that explains it.
        let skip = (text.line_count(inner.width) as u16).saturating_sub(inner.height);
        f.render_widget(text.scroll((skip, 0)), inner);
        return;
    }
    if app.profiles.is_some() || app.approval().is_some() {
        return;
    }
    let t = &app.theme;
    let muted = Style::new().fg(t.muted);
    let key_st = Style::new().fg(t.accent);
    let history_label;
    let pairs: Vec<(&str, &str)> = match app.focus {
        Focus::Input => {
            if let Some((at, total)) = app.history.position() {
                history_label = format!("history {at}/{total}");
                vec![("↑/↓", &history_label), ("Esc", "draft"), ("Enter", "send")]
            } else {
                let send = if app.cfg.ui.send_key == "enter" {
                    "Enter"
                } else {
                    "Alt+Enter"
                };
                vec![
                    ("/", "commands"),
                    ("↑/↓", "history"),
                    (send, "send"),
                    ("Shift+Tab", "mode"),
                    ("Tab", "focus"),
                    ("F1", "keys"),
                ]
            }
        }
        Focus::Transcript if app.select.is_some() => {
            vec![("hjkl", "move"), ("y", "copy"), ("Esc", "cancel")]
        }
        Focus::Transcript => vec![
            ("j/k", "scroll"),
            ("e", "edit"),
            ("r", "retry"),
            ("y", "copy"),
            ("Tab", "focus"),
            ("Esc", "write"),
        ],
        Focus::Sidebar if app.filtering => {
            vec![("type", "filter"), ("Enter", "keep"), ("Esc", "clear")]
        }
        Focus::Sidebar => vec![
            ("j/k", "move"),
            ("Enter", "open"),
            ("/", "filter"),
            ("p", "pin"),
            ("d", "delete"),
            ("a", "archived"),
            ("Tab", "focus"),
        ],
    };
    let mut spans = Vec::new();
    let mut used = 0usize;
    let limit = inner.width as usize;
    for (i, (k, desc)) in pairs.iter().enumerate() {
        let sep = if i == 0 { "" } else { "  ·  " };
        let piece_w = sep.width() + k.width() + 1 + desc.width();
        if used + piece_w > limit {
            break;
        }
        if !sep.is_empty() {
            spans.push(Span::styled(sep, muted));
        }
        spans.push(Span::styled(*k, key_st));
        spans.push(Span::styled(format!(" {desc}"), muted));
        used += piece_w;
    }
    f.render_widget(Line::from(spans), inner);
}

#[derive(Clone, Copy, PartialEq, Debug)]
pub enum Phase {
    Idle,
    Loading,
    Reading(f32),
    Thinking,
    Writing,
    Tool,
    Compacting,
}

/// What the model is doing, and the words for it.
pub fn phase(app: &App) -> (Phase, String) {
    if !app.busy() {
        return (Phase::Idle, String::new());
    }
    let (done, total) = app.progress;
    let since = seconds(app.phase_since.elapsed().as_secs_f32());
    if app.compacting {
        (
            Phase::Compacting,
            format!("Summarising older turns  {since}"),
        )
    } else if let State::Starting { profile } = &app.engine {
        (Phase::Loading, format!("Loading {profile}  {since}"))
    } else if total > 0 && done < total && app.partial.0.is_empty() && app.partial.1.is_empty() {
        (
            Phase::Reading(done as f32 / total as f32),
            format!(
                "Reading {} of {} tokens",
                tokens(done as usize),
                tokens(total as usize)
            ),
        )
    } else if !app.tool.is_empty() {
        (Phase::Tool, app.tool.clone())
    } else if !app.partial.1.is_empty() {
        let tok = if app.live_tokens > 0 {
            app.live_tokens as usize
        } else {
            crate::context::rough_tokens(&app.partial.1).max(1)
        };
        let metrics = app.current_metrics();
        let speed = metrics
            .filter(|(tps, _, _)| *tps > 0.0)
            .map(|(tps, _, _)| format!(" · {tps:.1} tok/s"))
            .unwrap_or_default();
        let drafts = metrics
            .and_then(|(_, d, _)| d)
            .map(|pct| format!(" · {pct:.0}% drafts"))
            .unwrap_or_default();
        (
            Phase::Writing,
            format!("Writing · {} tok{speed}{drafts}", tokens(tok)),
        )
    } else {
        let tok = if app.live_tokens > 0 {
            app.live_tokens as usize
        } else {
            crate::context::rough_tokens(&app.partial.0)
        };
        let metrics = app.current_metrics();
        let speed = metrics
            .filter(|(tps, _, _)| *tps > 0.0)
            .map(|(tps, _, _)| format!(" · {tps:.1} tok/s"))
            .unwrap_or_default();
        let drafts = metrics
            .and_then(|(_, d, _)| d)
            .map(|pct| format!(" · {pct:.0}% drafts"))
            .unwrap_or_default();
        if tok >= 3 || !speed.is_empty() || !drafts.is_empty() {
            (
                Phase::Thinking,
                format!("Thinking · {} tok{speed}{drafts}", tokens(tok)),
            )
        } else {
            (Phase::Thinking, "Thinking".into())
        }
    }
}

/// The top edge of the message box is the instrument: it fills while the prompt is read, and a light moves along it
/// while the model works.
fn paint_edge(f: &mut Frame, area: Rect, from: u16, to: u16, phase: Phase, app: &App) {
    let t = &app.theme;
    let width = f32::from(area.width.max(1));
    let time = app.born.elapsed().as_secs_f32();
    let color = match phase {
        Phase::Idle => return,
        Phase::Loading | Phase::Compacting => t.warning,
        Phase::Thinking => t.thinking,
        Phase::Tool => t.tool,
        Phase::Reading(_) | Phase::Writing => t.accent,
    };
    let sweep = |period: f32, tail: f32, x: f32| {
        let head = (time / period).fract() * (width + tail);
        let behind = head - x;
        if (0.0..tail).contains(&behind) {
            1.0 - behind / tail
        } else {
            0.0
        }
    };
    for x in from..to {
        let at = f32::from(x - area.x);
        let glow = match phase {
            Phase::Reading(share) => f32::from(u8::from(at / width <= share)),
            _ if app.reduced => 0.6,
            Phase::Loading | Phase::Compacting => 0.5 - 0.5 * (time * TAU / 2.6).cos(),
            Phase::Thinking => {
                (1.0 - ((0.5 - 0.5 * (time * TAU / 4.0).cos()) * width - at).abs() / 11.0).max(0.0)
            }
            Phase::Tool => sweep(1.9, 20.0, at),
            _ => sweep(1.2, 26.0, at),
        };
        let cell = &mut f.buffer_mut()[(x, area.y)];
        cell.set_fg(mix(mix(t.muted, t.background, 0.35), color, glow));
        if matches!(phase, Phase::Reading(_)) && glow > 0.0 {
            cell.set_symbol("━");
        }
    }
}

fn editor_lines(
    ed: &super::Editor,
    width: usize,
    skip: usize,
    style: Style,
    chosen: Style,
) -> Vec<Line<'static>> {
    let sel = ed.selection();
    ed.lines(width)
        .into_iter()
        .skip(skip)
        .map(|(a, b)| match sel.filter(|&(s0, s1)| s0 < b && s1 > a) {
            Some((s0, s1)) => {
                let (lo, hi) = (s0.max(a), s1.min(b));
                let mut spans = Vec::with_capacity(3);
                if a < lo {
                    spans.push(Span::styled(ed.text[a..lo].replace('\t', " "), style));
                }
                spans.push(Span::styled(ed.text[lo..hi].replace('\t', " "), chosen));
                if hi < b {
                    spans.push(Span::styled(ed.text[hi..b].replace('\t', " "), style));
                }
                Line::from(spans)
            }
            None => Line::styled(ed.text[a..b].replace('\t', " "), style),
        })
        .collect()
}

fn draw_input(f: &mut Frame, area: Rect, chips: u16, app: &mut App) {
    let t = app.theme;
    let focused = app.focus == Focus::Input;
    let (phase, label) = phase(app);
    let (kind, edge) = match app.mode {
        Mode::Default => (
            BorderType::Rounded,
            if focused {
                t.border_focus()
            } else {
                t.border()
            },
        ),
        Mode::Plan => (BorderType::LightTripleDashed, t.tool),
        Mode::Yeet => (BorderType::Thick, t.error),
    };
    let block = Block::bordered()
        .border_type(kind)
        .border_style(Style::new().fg(edge));
    let inner = block.inner(area).inner(Margin::new(1, 0));
    f.render_widget(block, area);
    app.areas.input = area;
    let put = |f: &mut Frame, text: String, right: bool, y: u16, style: Style| {
        let text = format!(
            " {} ",
            clip_width(&text, area.width.saturating_sub(8) as usize)
        );
        let w = text.width() as u16;
        let x = if right {
            area.right().saturating_sub(w + 2)
        } else {
            area.x + 2
        };
        f.render_widget(
            Line::styled(text, style),
            Rect {
                x,
                y,
                width: w,
                height: 1,
            },
        );
        (x, x + w)
    };
    if phase != Phase::Idle {
        let from = put(f, label, false, area.y, Style::new().fg(t.text)).1;
        let to = if area.width > 50 {
            put(
                f,
                "Esc stops".into(),
                true,
                area.y,
                Style::new().fg(t.muted),
            )
            .0
        } else {
            area.right() - 1
        };
        paint_edge(f, area, from, to, phase, app);
    }
    match app.mode {
        Mode::Default => {}
        Mode::Plan => drop(put(
            f,
            "plan: looks at everything, changes nothing".into(),
            true,
            area.bottom() - 1,
            Style::new().fg(t.tool),
        )),
        Mode::Yeet => drop(put(
            f,
            "yeet: full access, never asks".into(),
            true,
            area.bottom() - 1,
            Style::new().fg(t.error).add_modifier(Modifier::BOLD),
        )),
    }
    if chips > 0 {
        let mut spans = Vec::new();
        if app.editing.is_some() {
            spans.push(Span::styled(
                "Editing an earlier message, Esc cancels  ",
                Style::new().fg(t.warning),
            ));
        }
        for c in &app.chips {
            spans.push(Span::styled(
                format!(" {}  {} ", c.label, tokens(c.tokens)),
                Style::new().bg(t.chip_bg()).fg(t.tool),
            ));
            spans.push(Span::raw(" "));
        }
        f.render_widget(Line::from(spans), Rect { height: 1, ..inner });
    }
    let field = Rect {
        y: inner.y + chips,
        height: inner.height.saturating_sub(chips),
        ..inner
    };
    let width = field.width as usize;
    app.areas.input_field = field;
    app.input_width = width;
    if app.input.text.is_empty() {
        let hint = match (focused, app.mode) {
            (false, _) => "Tab to write",
            (_, Mode::Plan) => "Describe what you want planned",
            _ => "Message, or / for commands",
        };
        f.render_widget(Line::styled(hint, Style::new().fg(t.muted)), field);
    }
    let (x, y) = app.input.position(width);
    let skip = (y + 1).saturating_sub(field.height as usize);
    app.input_scroll = skip;
    let command = app.input.text.starts_with('/')
        && app.input.text.split_whitespace().next().is_some_and(|w| {
            ACTIONS
                .iter()
                .any(|a| a.scope == Scope::Global && a.name == &w[1..])
        });
    let style = if command {
        Style::new().fg(t.accent)
    } else {
        Style::new()
    };
    let chosen = t.selection_style(style);
    let lines = editor_lines(&app.input, width, skip, style, chosen);
    f.render_widget(Paragraph::new(lines), field);
    if focused && field.height > 0 && matches!(app.overlay, Overlay::None) {
        f.set_cursor_position(Position::new(
            (field.x + x as u16).min(field.right().saturating_sub(1)),
            field.y + y.saturating_sub(skip).min(field.height as usize - 1) as u16,
        ));
    }
}

/// The commands that match what is being typed, with an explanation of the marked one.
fn draw_hints(f: &mut Frame, main: Rect, below: Rect, app: &mut App) {
    let t = app.theme;
    let Some(found) = app.hints() else { return };
    let hints = &found.list;
    let marked = app.hint_index;
    let action = marked
        .and_then(|i| hints.get(i))
        .and_then(|h| h.action)
        .or(found.action);
    let (usage, more) = match action {
        Some(a) => {
            let key = app.keymap.key_for(Scope::Global, a.name);
            let space = |s: &str| {
                if s.is_empty() {
                    String::new()
                } else {
                    format!("  {s}")
                }
            };
            (
                format!(
                    "/{}{}{}",
                    a.name,
                    if a.args.is_empty() {
                        String::new()
                    } else {
                        format!(" {}", a.args)
                    },
                    space(&key)
                ),
                if a.more.is_empty() {
                    format!("{}.", a.about)
                } else {
                    a.more.to_string()
                },
            )
        }
        None => (
            "No command starts like this".into(),
            "Type / alone to see them all.".into(),
        ),
    };
    let title = if found.at_mention {
        " Files "
    } else if found.action.is_some() {
        " Options "
    } else {
        " Commands "
    };
    let width = below.width.saturating_sub(2);
    let inner_w = width.saturating_sub(4);
    let text = Paragraph::new(vec![
        Line::styled(usage, Style::new().fg(t.accent)),
        Line::styled(more, Style::new().fg(t.text)),
    ])
    .wrap(Wrap { trim: true });
    let available = below.y.saturating_sub(main.y);
    if available < 4 {
        return;
    }
    let explain = text.line_count(inner_w.max(1)) as u16;
    let max_rows = available.saturating_sub(explain + 3) as usize;
    let shown = hints.len().min(8).min(max_rows);
    let skip = (marked.unwrap_or(0) + 1).saturating_sub(shown.max(1));
    let rule = u16::from(shown > 0);
    let height = (shown as u16 + rule + explain + 2).min(available);
    let rect = Rect {
        x: below.x + 1,
        y: below.y - height,
        width,
        height,
    };
    let block = Block::bordered()
        .border_type(BorderType::Rounded)
        .border_style(Style::new().fg(t.muted))
        .title(Span::styled(
            title,
            Style::new().fg(t.accent).add_modifier(Modifier::BOLD),
        ))
        .style(Style::new().bg(t.hint_bg()).fg(t.text));
    f.render_widget(Clear, rect);
    let inner = block.inner(rect).inner(Margin::new(1, 0));
    f.render_widget(block, rect);
    let column = hints
        .iter()
        .map(|h| h.label.width())
        .max()
        .unwrap_or(0)
        .min(inner.width as usize / 2);
    for (y, (i, h)) in hints.iter().enumerate().skip(skip).take(shown).enumerate() {
        let on = Some(i) == marked;
        let style = if on {
            t.selected_style()
        } else {
            Style::new().fg(t.text)
        };
        let side = if on { style } else { Style::new().fg(t.muted) };
        let label = format!("{:<column$}  ", clip_width(&h.label, column));
        let about = clip_width(
            &h.about,
            (inner.width as usize).saturating_sub(label.width()),
        );
        let pad = (inner.width as usize).saturating_sub(label.width() + about.width());
        let line = Line::from(vec![
            Span::styled(label, style),
            Span::styled(about, side),
            Span::styled(" ".repeat(pad), style),
        ]);
        f.render_widget(
            line,
            Rect {
                y: inner.y + y as u16,
                height: 1,
                ..inner
            },
        );
    }
    if rule > 0 {
        let more = if hints.len() > shown {
            format!(" {} of {}", marked.map_or(1, |m| m + 1), hints.len())
        } else {
            String::new()
        };
        let line = format!(
            "{}{more}",
            "┄".repeat((inner.width as usize).saturating_sub(more.width()))
        );
        f.render_widget(
            Line::styled(line, Style::new().fg(t.muted)),
            Rect {
                y: inner.y + shown as u16,
                height: 1,
                ..inner
            },
        );
    }
    f.render_widget(
        text,
        Rect {
            y: inner.y + shown as u16 + rule,
            height: inner.height.saturating_sub(shown as u16 + rule),
            ..inner
        },
    );
}

fn draw_approval(f: &mut Frame, area: Rect, app: &App) {
    let t = &app.theme;
    let Some(a) = app.approval() else { return };
    let title = match (a.tool.as_str(), a.folders.is_empty()) {
        ("continue", _) => "Keep going?".to_string(),
        (tool, true) => format!("Allow {tool}?"),
        (tool, false) => format!("Allow {tool} outside your open folders?"),
    };
    f.render_widget(framed(&title, t.warning, t), area);
    let inner = area.inner(Margin::new(2, 1));
    let [body, keys] = Layout::vertical([Constraint::Min(1), Constraint::Length(1)]).areas(inner);
    let edit = ["write_file", "edit_file"].contains(&a.tool.as_str());
    let opens = a.folders.iter().map(|p| {
        Line::from(vec![
            Span::styled("opens ", Style::new().fg(t.muted)),
            Span::styled(tilde(p), Style::new().fg(t.warning)),
        ])
    });
    let preview: Vec<Line<'static>> = if edit {
        diff_lines(&a.preview, t)
            .into_iter()
            .map(|(gutter, _, mut spans)| {
                spans.insert(0, Span::styled(gutter, Style::new().fg(t.muted)));
                Line::from(spans)
            })
            .collect()
    } else {
        a.preview
            .lines()
            .map(|l| Line::styled(l.replace('\t', "    "), Style::new().fg(t.text)))
            .collect()
    };
    let text = Paragraph::new(opens.chain(preview).collect::<Vec<_>>()).wrap(Wrap { trim: false });
    let more = text
        .line_count(body.width)
        .saturating_sub(body.height as usize + app.approval_scroll as usize);
    f.render_widget(text.scroll((app.approval_scroll, 0)), body);
    let always = if a.folders.is_empty() {
        "always in this chat"
    } else {
        "open it for this chat"
    };
    let options: &[(&str, &str)] = if a.tool == "continue" {
        &[("y", "yes"), ("n", "no")]
    } else {
        &[
            ("y", "once"),
            ("a", always),
            ("n", "no"),
            ("e", "edit first"),
            ("Esc", "stop"),
        ]
    };
    let mut line: Vec<Span> = options
        .iter()
        .flat_map(|(k, what)| {
            [
                Span::styled(
                    format!("{k} "),
                    Style::new().fg(t.accent).add_modifier(Modifier::BOLD),
                ),
                Span::styled(format!("{what}   "), Style::new().fg(t.text)),
            ]
        })
        .collect();
    if more > 0 {
        line.push(Span::styled(
            format!("↓ {more} more lines"),
            Style::new().fg(t.warning),
        ));
    }
    f.render_widget(Line::from(line), keys);
}

fn draw_status(f: &mut Frame, area: Rect, app: &App) {
    let t = &app.theme;
    f.render_widget(Block::new().style(Style::new().bg(t.status_bg())), area);
    let muted = Style::new().fg(t.muted);
    let sep = || Span::styled(" │ ", Style::new().fg(t.border()));
    let profile = app.profile_name();
    let mut left = vec![
        Span::raw(" "),
        if profile.is_empty() {
            Span::styled("no model (Ctrl+P)", Style::new().fg(t.warning))
        } else {
            Span::styled(
                profile,
                Style::new().fg(t.accent).add_modifier(Modifier::BOLD),
            )
        },
    ];
    match app.mode {
        Mode::Default => {}
        Mode::Plan => left.push(Span::styled(
            "  PLAN",
            Style::new().fg(t.tool).add_modifier(Modifier::BOLD),
        )),
        Mode::Yeet => left.push(Span::styled(
            "  YEET",
            Style::new().fg(t.error).add_modifier(Modifier::BOLD),
        )),
    }
    if let Some(v) = &app.view {
        let used = v.session.ctx_tokens;
        let share = used as f64 / app.ctx.max(1) as f64;
        let color = if share > 0.85 {
            t.error
        } else if share > 0.6 {
            t.warning
        } else {
            t.text
        };
        let filled = ((share * 8.0).round() as usize).min(8);
        left.push(sep());
        left.push(Span::styled("▰".repeat(filled), Style::new().fg(color)));
        left.push(Span::styled("▱".repeat(8 - filled), muted));
        left.push(Span::styled(
            format!(" {} of {}", tokens(used), tokens(app.ctx)),
            Style::new().fg(color),
        ));
        if v.session.think != "high" {
            left.push(sep());
            left.push(Span::styled(format!("think {}", v.session.think), muted));
        }
    }
    if app
        .view
        .as_ref()
        .is_some_and(|v| !v.session.system_prompt.trim().is_empty())
    {
        left.push(sep());
        left.push(Span::styled("chat prompt", Style::new().fg(t.accent)));
    }
    let (state, color) = match &app.engine {
        State::Stopped => ("○ off", t.muted),
        State::Starting { .. } => ("◌ loading", t.warning),
        State::Ready { .. } => ("● ready", t.success()),
        State::Failed { .. } => ("✗ failed", t.error),
    };
    let mut right = Vec::new();
    if let Some((tps, draft_pct, is_live)) = app.current_metrics() {
        if tps > 0.0 {
            let label = if is_live {
                format!("⚡ {tps:.1} tok/s")
            } else {
                format!("{tps:.1} tok/s")
            };
            right.push(Span::styled(
                label,
                if is_live {
                    Style::new().fg(t.accent).add_modifier(Modifier::BOLD)
                } else {
                    muted
                },
            ));
        }
        if let Some(pct) = draft_pct {
            if tps > 0.0 {
                right.push(sep());
            }
            let dcol = if !is_live {
                t.muted
            } else if pct >= 65.0 {
                t.success()
            } else if pct >= 35.0 {
                t.warning
            } else {
                t.error
            };
            right.push(Span::styled(
                format!("{pct:.0}% drafts"),
                Style::new().fg(dcol),
            ));
        }
        right.push(sep());
    }
    if let Some((used, total)) = app.vram {
        right.push(Span::styled(
            format!(
                "VRAM {:.1}/{:.0}G",
                used as f64 / 1024.0,
                total as f64 / 1024.0
            ),
            muted,
        ));
        right.push(sep());
    }
    right.push(Span::styled(state, Style::new().fg(color)));
    right.push(Span::raw(" "));
    let right_line = Line::from(right);
    let rw = (right_line.width() as u16).min(area.width);
    while !left.is_empty() && Line::from(left.clone()).width() as u16 + rw >= area.width {
        left.pop();
    }
    let left_line = Line::from(left);
    f.render_widget(left_line, area);
    if rw > 0 {
        f.render_widget(
            right_line,
            Rect {
                x: area.right().saturating_sub(rw),
                width: rw,
                ..area
            },
        );
    }
}

fn draw_overlay(f: &mut Frame, area: Rect, app: &mut App) {
    let t = app.theme;
    // Overlays unroll from their top edge.
    let share = if app.reduced {
        1.0
    } else {
        ease(app.overlay_since.elapsed(), UNFOLD_TIME)
    };
    let unroll = |rect: Rect| Rect {
        height: ((f32::from(rect.height) * share) as u16).clamp(3.min(rect.height), rect.height),
        ..rect
    };
    let proto = app.image_protocol_name();
    match &mut app.overlay {
        Overlay::None => {}
        Overlay::Text {
            title,
            text,
            scroll,
        } => {
            let rect = unroll(centered(area, 92, area.height.saturating_sub(4)));
            f.render_widget(Clear, rect);
            f.render_widget(framed(title, t.accent, &t), rect);
            let inner = rect.inner(Margin::new(2, 1));
            let [content, foot] =
                Layout::vertical([Constraint::Min(1), Constraint::Length(1)]).areas(inner);
            let body = Paragraph::new(text.as_str()).wrap(Wrap { trim: false });
            let total = body.line_count(content.width.max(1));
            let view_h = content.height as usize;
            *scroll = (*scroll).min(total.saturating_sub(view_h) as u16);
            f.render_widget(body.scroll((*scroll, 0)), content);
            let left = "j/k scroll · PgUp/PgDn page · Esc close";
            let range = if total > view_h {
                let from = *scroll as usize + 1;
                let to = (from + view_h - 1).min(total);
                format!("{from}–{to} of {total}")
            } else {
                String::new()
            };
            let pad = (foot.width as usize).saturating_sub(left.width() + range.width());
            f.render_widget(
                Line::from(vec![
                    Span::styled(left, Style::new().fg(t.muted)),
                    Span::raw(" ".repeat(pad)),
                    Span::styled(range, Style::new().fg(t.muted)),
                ]),
                foot,
            );
        }
        Overlay::Media(m) => {
            // Avoid unrolling animations so image protocols do not re-encode at intermediate heights.
            let rect = centered(
                area,
                area.width.saturating_sub(4).min(140),
                area.height.saturating_sub(2),
            );
            f.render_widget(Clear, rect);
            let title = m
                .slides
                .get(m.index)
                .map_or("Media preview", |s| s.title.as_str());
            f.render_widget(framed(title, t.accent, &t), rect);
            let inner = rect.inner(Margin::new(2, 1));
            let [meta_area, img_area, foot] = Layout::vertical([
                Constraint::Length(1),
                Constraint::Min(1),
                Constraint::Length(1),
            ])
            .areas(inner);
            if let Some(slide) = m.slides.get(m.index) {
                let mut meta = slide.detail.clone();
                if m.playing && m.slides.len() > 1 {
                    meta.push_str(" · ▶ playing");
                }
                let left = clip_width(
                    &meta,
                    (meta_area.width as usize).saturating_sub(proto.width() + 2),
                );
                let pad = (meta_area.width as usize).saturating_sub(left.width() + proto.width());
                f.render_widget(
                    Line::from(vec![
                        Span::styled(left, Style::new().fg(t.text)),
                        Span::raw(" ".repeat(pad)),
                        Span::styled(proto, Style::new().fg(t.muted)),
                    ]),
                    meta_area,
                );
                if img_area.width > 0 && img_area.height > 0 {
                    let key = (slide.blob.clone(), img_area.width, img_area.height);
                    match app.images.get(&key) {
                        Some(Some(image)) => {
                            f.render_widget(ratatui_image::Image::new(image), img_area)
                        }
                        Some(None) => f.render_widget(
                            Paragraph::new("Could not render image")
                                .centered()
                                .style(Style::new().fg(t.muted)),
                            img_area,
                        ),
                        None => {
                            app.wanted_images.push(key);
                            f.render_widget(
                                Paragraph::new("Loading…")
                                    .centered()
                                    .style(Style::new().fg(t.muted)),
                                img_area,
                            );
                        }
                    }
                    // Pre-queue the next slide so stepping/playback is responsive.
                    if m.slides.len() > 1 {
                        let next = &m.slides[(m.index + 1) % m.slides.len()];
                        let nkey = (next.blob.clone(), img_area.width, img_area.height);
                        if !app.images.contains_key(&nkey) {
                            app.wanted_images.push(nkey);
                        }
                    }
                }
                let legend = if m.slides.len() > 1 && slide.source_path.is_some() {
                    "←/→ step · Space play/pause · o open · Esc close"
                } else if m.slides.len() > 1 {
                    "←/→ step · Space play/pause · Esc close"
                } else if slide.source_path.is_some() {
                    "o open externally · Esc close"
                } else {
                    "Esc / q close"
                };
                f.render_widget(
                    Line::styled(
                        clip_width(legend, foot.width as usize),
                        Style::new().fg(t.muted),
                    ),
                    foot,
                );
            }
        }
        Overlay::Prompt(p) => {
            let max_w = 70u16.min(area.width);
            let hint_lines = Paragraph::new(p.hint.as_str())
                .wrap(Wrap { trim: false })
                .line_count(max_w.saturating_sub(6).max(1)) as u16;
            let rect = centered(area, max_w, (hint_lines + 6).clamp(7, area.height));
            f.render_widget(Clear, rect);
            f.render_widget(framed(&p.title, t.accent, &t), rect);
            let inner = rect.inner(Margin::new(2, 1));
            if inner.height < 3 {
                return;
            }
            let shown_full = if p.secret {
                "•".repeat(p.input.text.chars().count())
            } else {
                p.input.text.clone()
            };
            let cur_col = if p.secret {
                p.input.text[..p.input.cursor].chars().count()
            } else {
                p.input.text[..p.input.cursor].width()
            };
            let width = inner.width.saturating_sub(3) as usize;
            let start_col = cur_col.saturating_sub(width);
            let mut used = 0usize;
            let mut visible = String::new();
            for ch in shown_full.chars() {
                let cw = unicode_width::UnicodeWidthChar::width(ch).unwrap_or(0);
                if used < start_col {
                    used += cw;
                    continue;
                }
                if used - start_col + cw > width {
                    break;
                }
                visible.push(ch);
                used += cw;
            }
            f.render_widget(
                Line::from(vec![
                    Span::styled("› ", Style::new().fg(t.accent)),
                    Span::raw(visible),
                ]),
                Rect {
                    y: inner.y + 1,
                    height: 1,
                    ..inner
                },
            );
            let hint_y = (inner.y + 3).min(inner.bottom().saturating_sub(1));
            f.render_widget(
                Paragraph::new(p.hint.as_str())
                    .style(Style::new().fg(t.muted))
                    .wrap(Wrap { trim: false }),
                Rect {
                    y: hint_y,
                    height: inner.bottom().saturating_sub(hint_y),
                    ..inner
                },
            );
            let before = cur_col.saturating_sub(start_col);
            f.set_cursor_position(Position::new(
                (inner.x + 2 + before as u16).min(inner.right().saturating_sub(1)),
                inner.y + 1,
            ));
        }
        Overlay::Write(w) => {
            let rect = unroll(centered(area, 92, area.height.saturating_sub(4)));
            f.render_widget(Clear, rect);
            let title = format!(
                "{}  ({} tok)",
                w.title,
                tokens(crate::context::rough_tokens(&w.input.text))
            );
            f.render_widget(framed(&title, t.accent, &t), rect);
            let inner = rect.inner(Margin::new(2, 1));
            let [body, foot] =
                Layout::vertical([Constraint::Min(1), Constraint::Length(1)]).areas(inner);
            app.areas.write_body = body;
            w.width = body.width.max(2) as usize;
            let total = w.input.lines(w.width).len();
            let (x, y) = w.input.position(w.width);
            let bh = body.height.max(1) as usize;
            if w.follow_cursor {
                w.scroll = w.scroll.clamp((y + 1).saturating_sub(bh), y);
            }
            w.scroll = w.scroll.min(total.saturating_sub(bh));
            let chosen = t.selection_style(Style::new());
            let lines = editor_lines(&w.input, w.width, w.scroll, Style::new(), chosen);
            f.render_widget(Paragraph::new(lines), body);
            f.render_widget(Line::styled(w.hint.clone(), Style::new().fg(t.muted)), foot);
            if y >= w.scroll && y < w.scroll + bh {
                f.set_cursor_position(Position::new(
                    (body.x + x as u16).min(body.right().saturating_sub(1)),
                    body.y + (y - w.scroll) as u16,
                ));
            }
        }
        Overlay::Pick(p) => {
            let rect = unroll(centered(
                area,
                84,
                (p.shown.len() as u16 + 5).clamp(9, area.height.saturating_sub(4).max(9)),
            ));
            f.render_widget(Clear, rect);
            f.render_widget(framed(&p.title, t.accent, &t), rect);
            let inner = rect.inner(Margin::new(2, 1));
            let [query_row, list_area, foot] = Layout::vertical([
                Constraint::Length(1),
                Constraint::Min(1),
                Constraint::Length(1),
            ])
            .areas(inner);
            let count = format!("{} of {}", p.shown.len(), p.items.len());
            let q_pad =
                (query_row.width as usize).saturating_sub(2 + p.query.text.width() + count.width());
            f.render_widget(
                Line::from(vec![
                    Span::styled("› ", Style::new().fg(t.accent)),
                    Span::raw(p.query.text.clone()),
                    Span::raw(" ".repeat(q_pad)),
                    Span::styled(count, Style::new().fg(t.muted)),
                ]),
                query_row,
            );
            let rows = list_area.height as usize;
            let skip = (p.index + 1).saturating_sub(rows);
            app.areas.pick_area = list_area;
            app.areas.pick_skip = skip;
            for (y, i) in p.shown.iter().skip(skip).take(rows).enumerate() {
                let item = &p.items[*i];
                let on = y + skip == p.index;
                let row_rect = Rect {
                    y: list_area.y + y as u16,
                    height: 1,
                    ..list_area
                };
                let (main, side) = if on {
                    (t.selected_style(), t.selected_style())
                } else {
                    (Style::new().fg(t.text), Style::new().fg(t.muted))
                };
                let check = match &p.multi {
                    Some(sel) if sel.contains(i) => "☑ ",
                    Some(_) => "☐ ",
                    None => "",
                };
                let avail = (list_area.width as usize).saturating_sub(check.width());
                let label = clip_width(&item.label, avail);
                let detail = clip_width(&item.detail, avail.saturating_sub(label.width() + 2));
                let pad = avail.saturating_sub(label.width() + detail.width());
                f.render_widget(
                    Line::from(vec![
                        Span::styled(check, main),
                        Span::styled(label, main),
                        Span::styled(" ".repeat(pad), main),
                        Span::styled(detail, side),
                    ]),
                    row_rect,
                );
            }
            if p.shown.is_empty() {
                f.render_widget(
                    Line::styled("Nothing matches", Style::new().fg(t.muted)),
                    Rect {
                        height: 1,
                        ..list_area
                    },
                );
            }
            let footer = if let Some(sel) = &p.multi {
                format!(
                    "Space toggle · Ctrl+A all · Enter apply ({}) · Esc cancel",
                    sel.len()
                )
            } else {
                "↑↓ move · Enter select · Esc cancel".into()
            };
            f.render_widget(
                Line::styled(
                    clip_width(&footer, foot.width as usize),
                    Style::new().fg(t.muted),
                ),
                foot,
            );
            f.set_cursor_position(Position::new(
                (query_row.x + 2 + p.query.text[..p.query.cursor].width() as u16)
                    .min(query_row.right().saturating_sub(1)),
                query_row.y,
            ));
        }
    }
}

pub(super) fn parse_video_header(s: &str) -> Option<(&str, &str)> {
    s.strip_prefix("[video ")?
        .strip_suffix(" long]")?
        .rsplit_once(", ")
}

pub(super) fn parse_timestamp(s: &str) -> Option<&str> {
    let inner = s.strip_prefix('[')?.strip_suffix(']')?;
    let b = inner.as_bytes();
    (b.len() == 8 && b[2] == b':' && b[5] == b':').then_some(inner)
}

fn pick_indices(len: usize, max: usize) -> Vec<usize> {
    if len <= max {
        return (0..len).collect();
    }
    if max <= 1 {
        return vec![0];
    }
    (0..max).map(|i| i * (len - 1) / (max - 1)).collect()
}

fn draw_entry_preview(f: &mut Frame, area: Rect, app: &mut App) {
    let t = app.theme;
    let full = app.cfg.ui.attachment_preview == "full";
    let card_w: u16 = if full { 38 } else { 22 };
    let gap: u16 = 2;
    let img_h = area.height.saturating_sub(1);
    let mut x = area.x;
    let mut slide_idx = 0usize;
    let mut drawn = Vec::new();
    for chip in &app.chips {
        let mut blobs = Vec::new();
        for p in &chip.parts {
            if let Part::Image { blob, .. } = p {
                blobs.push(blob.clone());
            }
        }
        if blobs.is_empty() {
            continue;
        }
        let first_slide = slide_idx;
        slide_idx += blobs.len();
        if x + 12 > area.right() {
            continue;
        }
        let w = card_w.min(area.right().saturating_sub(x));
        let is_video = chip
            .path
            .as_deref()
            .is_some_and(|p| crate::media::kind(p) == "video")
            || chip
                .parts
                .iter()
                .any(|p| matches!(p, Part::Text { text } if parse_video_header(text).is_some()));
        let title = if is_video {
            format!("▶ {} ({}f)", chip.label, blobs.len())
        } else {
            format!("▧ {}", chip.label)
        };
        let card_rect = Rect::new(x, area.y, w, area.height);
        f.render_widget(
            Line::styled(
                clip_width(&title, w as usize),
                Style::new().fg(t.tool),
            ),
            Rect::new(x, area.y, w, 1),
        );
        if img_h > 0 {
            let img_rect = Rect::new(x, area.y + 1, w, img_h);
            let key = (blobs[0].clone(), img_rect.width, img_rect.height);
            match app.images.get(&key) {
                Some(Some(image)) => f.render_widget(ratatui_image::Image::new(image), img_rect),
                Some(None) => {}
                None => {
                    app.wanted_images.push(key);
                    f.render_widget(
                        Line::styled("loading…", Style::new().fg(t.muted)),
                        Rect::new(x, area.y + 1, w, 1),
                    );
                }
            }
        }
        drawn.push((card_rect, first_slide));
        x = x.saturating_add(w + gap);
    }
    if !drawn.is_empty() {
        let hint = "click / Alt+P: preview";
        let hw = hint.width() as u16;
        if x + hw <= area.right() {
            f.render_widget(
                Line::styled(hint, Style::new().fg(t.muted)),
                Rect::new(area.right().saturating_sub(hw), area.y, hw, 1),
            );
        }
    }
    app.areas.preview_thumbs = drawn;
}

pub fn help(app: &App) -> String {
    let mut out = String::new();
    for (scope, title) in [
        (Scope::Transcript, "Reading (press Tab in the message box)"),
        (Scope::Sidebar, "Chat list"),
        (Scope::Global, "Everywhere"),
    ] {
        out.push_str(&format!("{title}\n"));
        for a in ACTIONS.iter().filter(|a| a.scope == scope) {
            let key = app.keymap.key_for(scope, a.name);
            let shown = if key.is_empty() {
                format!("/{}", a.name)
            } else {
                key
            };
            out.push_str(&format!("  {shown:<15} {}\n", a.about));
        }
        out.push('\n');
    }
    out + "Esc stops a reply. Tab moves between the message box, the chat and the chat list.\n\
           Drag with the mouse to select text; it is copied when you let go. Double-click takes a word, triple-click a line.\n\
           Hold Shift while dragging to use the terminal's own selection."
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn diff_lines_number_and_highlight_changes() {
        let t = super::super::theme::load(
            &crate::config::test_paths(tempfile::tempdir().unwrap().path()),
            "lostra-dusk",
        )
        .unwrap();
        let rows = diff_lines(
            "Wrote a.rs\n@@ line 10 @@\n ctx\n-let x = 1;\n+let x = 22;\n end\n",
            &t,
        );
        assert_eq!(rows[0].0, "  ");
        assert_eq!(rows[2].0, "    10   ");
        assert_eq!(rows[3].0, "    11 - ");
        assert_eq!(rows[4].0, "    11 + ");
        assert_eq!(rows[5].0, "    12   ");
        assert_eq!(rows[3].2.len(), 3, "prefix, changed middle, suffix");
        assert_eq!(rows[3].2[1].content, "1");
        assert_eq!(rows[4].2[1].content, "22");
    }

    #[test]
    fn main_ui_renders_cleanly_at_tiny_and_wide_sizes_with_metrics() {
        let dir = tempfile::tempdir().unwrap();
        let paths = crate::config::test_paths(dir.path());
        let (done, _) = tokio::sync::mpsc::unbounded_channel();
        let mut app = App::new(
            paths,
            crate::client::Client::dummy(),
            done,
            None,
            Mode::Default,
        )
        .unwrap();
        app.view = Some(super::super::SessionView {
            session: crate::store::Session {
                title: "Demo".into(),
                ctx_tokens: 4096,
                think: "high".into(),
                ..Default::default()
            },
            messages: vec![],
            siblings: HashMap::new(),
            compactions: vec![],
            busy: true,
            partial: None,
            approvals: vec![],
        });
        app.ctx = 32_768;
        app.partial.1 = "Streaming reply words".into();
        app.live_tokens = 42;
        app.live_tps = Some(51.4);
        app.live_drafts = Some((15, 20));
        app.engine = State::Ready {
            profile: "demo".into(),
        };
        app.vram = Some((8192, 24576));

        for (w, h) in [(24, 8), (60, 12), (100, 30)] {
            let backend = ratatui::backend::TestBackend::new(w, h);
            let mut term = ratatui::Terminal::new(backend).unwrap();
            term.draw(|f| draw(f, &mut app)).unwrap();
        }
        let backend = ratatui::backend::TestBackend::new(110, 20);
        let mut term = ratatui::Terminal::new(backend).unwrap();
        term.draw(|f| draw(f, &mut app)).unwrap();
        let rendered: String = term
            .backend()
            .buffer()
            .content()
            .iter()
            .map(|c| c.symbol())
            .collect();
        assert!(
            rendered.contains("51.4 tok/s") && rendered.contains("75% drafts"),
            "expected live speed and draft % in buffer"
        );
    }

    #[test]
    fn video_inline_modes_entry_preview_and_media_overlay() {
        assert_eq!(
            parse_video_header("[video clip.mp4, 00:01:23 long]"),
            Some(("clip.mp4", "00:01:23"))
        );
        assert_eq!(parse_video_header("[other]"), None);
        assert_eq!(parse_timestamp("[00:01:05]"), Some("00:01:05"));
        assert_eq!(parse_timestamp("[bad]"), None);
        assert_eq!(pick_indices(6, 4), vec![0, 1, 3, 5]);
        assert_eq!(pick_indices(2, 4), vec![0, 1]);

        let dir = tempfile::tempdir().unwrap();
        let paths = crate::config::test_paths(dir.path());
        std::fs::create_dir_all(paths.config.join("profiles")).unwrap();
        std::fs::write(
            paths.config.join("config.toml"),
            "[ui]\nimage_preview = \"compact\"\nattachment_preview = \"compact\"\n",
        )
        .unwrap();
        let (tx, _rx) = tokio::sync::mpsc::unbounded_channel();
        let client = crate::client::Client::dummy();
        let mut app = App::new(
            paths,
            client,
            tx,
            None,
            Mode::Default,
        )
        .unwrap();
        let video_parts = vec![
            Part::Text {
                text: "[video demo.mp4, 00:00:10 long]".into(),
            },
            Part::Text {
                text: "[00:00:01]".into(),
            },
            Part::Image {
                blob: "b1".into(),
                name: "f1".into(),
                w: 320,
                h: 180,
            },
            Part::Text {
                text: "[00:00:03]".into(),
            },
            Part::Image {
                blob: "b2".into(),
                name: "f2".into(),
                w: 320,
                h: 180,
            },
            Part::Text {
                text: "[00:00:05]".into(),
            },
            Part::Image {
                blob: "b3".into(),
                name: "f3".into(),
                w: 320,
                h: 180,
            },
            Part::Text {
                text: "[00:00:08]".into(),
            },
            Part::Image {
                blob: "b4".into(),
                name: "f4".into(),
                w: 320,
                h: 180,
            },
        ];
        let msg = Message::new("s", None, Role::User, video_parts.clone());
        let (args, answered) = Default::default();
        let make_look = |full_media| Look {
            t: &app.theme,
            width: 88,
            sibling: None,
            open: &|_, _| true,
            args: &args,
            answered: &answered,
            show_thinking: false,
            tight: false,
            busy: false,
            show_images: true,
            full_media,
            session_profile: "",
            speaker: "",
        };
        let compact = message_block(&msg, &make_look(false));
        assert_eq!(compact.rows.iter().filter(|r| r.image.is_some()).count(), 10);
        let full = message_block(&msg, &make_look(true));
        let first_img = full.rows.iter().find_map(|r| r.image.as_ref()).unwrap();
        assert_eq!(first_img.slots.len(), 4);

        // Entry preview strip populates hitbox and queues thumbnail.
        app.chips.push(super::super::Chip {
            label: "demo.mp4".into(),
            tokens: 400,
            parts: video_parts,
            path: None,
        });
        let backend = ratatui::backend::TestBackend::new(100, 30);
        let mut term = ratatui::Terminal::new(backend).unwrap();
        term.draw(|f| draw(f, &mut app)).unwrap();
        assert_eq!(app.areas.preview_thumbs.len(), 1);
        assert!(!app.wanted_images.is_empty());

        // Full media preview modal renders header, loading placeholder, and footer.
        app.open_media_preview();
        term.draw(|f| draw(f, &mut app)).unwrap();
        let buf: String = term
            .backend()
            .buffer()
            .content()
            .iter()
            .map(|c| c.symbol())
            .collect();
        assert!(buf.contains("demo.mp4") && buf.contains("frame 1/4"));
    }
}
