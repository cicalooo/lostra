//! Drawing. Reads the app state and records where things ended up, for the mouse and the cursor.
use super::keys::{ACTIONS, Scope};
use super::markdown::{self, Doc, Row};
use super::theme::Theme;
use super::{App, Focus, Overlay};
use crate::context::clip;
use crate::engine::State;
use crate::store::{Message, Part, Role};
use ratatui::Frame;
use ratatui::layout::{Constraint, Layout, Margin, Position, Rect};
use ratatui::style::{Modifier, Style};
use ratatui::text::{Line, Span};
use ratatui::widgets::{Block, BorderType, Clear, Paragraph, Wrap};
use std::rc::Rc;
use unicode_width::UnicodeWidthStr;

pub const SPINNER: [&str; 8] = ["⠋", "⠙", "⠸", "⠴", "⠦", "⠇", "⠏", "⠹"];
const THUMB_ROWS: u16 = 10;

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
    pub fn locate(&self, row: usize) -> Option<(&Block_, usize)> {
        let i = self.starts.partition_point(|s| *s <= row).checked_sub(1)?;
        let block = &self.blocks[i];
        (row - self.starts[i] < block.doc.rows.len()).then(|| (block.as_ref(), row - self.starts[i]))
    }
    pub fn row(&self, row: usize) -> Option<&Row> {
        self.locate(row).map(|(b, i)| &b.doc.rows[i])
    }
    pub fn message_at(&self, row: usize) -> Option<usize> {
        self.locate(row.min(self.total.saturating_sub(1))).and_then(|(b, _)| b.message)
    }
    pub fn start_of(&self, message: usize) -> Option<usize> {
        self.blocks.iter().position(|b| b.message == Some(message)).map(|i| self.starts[i])
    }
}

pub fn tokens(n: usize) -> String {
    if n >= 1000 { format!("{}K", (n + 500) / 1000) } else { n.to_string() }
}

fn seconds(s: f32) -> String {
    if s >= 60.0 { format!("{}m {}s", s as u32 / 60, s as u32 % 60) } else { format!("{}s", s.round()) }
}

fn thinking(doc: &mut Doc, text: &str, label: String, open: bool, width: usize, t: &Theme) {
    let style = Style::new().fg(t.thinking).add_modifier(Modifier::ITALIC);
    doc.rows.push(Line::styled(format!("{} {label}", if open { "▾" } else { "▸" }), style).into());
    if open {
        doc.rows.extend(markdown::plain(text.trim(), width, style, "  "));
    }
}

pub fn message_block(m: &Message, sibling: Option<(u64, u64)>, expanded: bool, show_thinking: bool, width: usize, t: &Theme) -> Doc {
    let mut doc = Doc::default();
    let muted = Style::new().fg(t.muted);
    let (name, color) = match m.role {
        Role::User => ("You", t.user),
        Role::Assistant => ("Lostra", t.assistant),
        Role::Tool => ("", t.tool),
    };
    if m.role != Role::Tool {
        let mut head = vec![Span::styled(name, Style::new().fg(color).add_modifier(Modifier::BOLD))];
        if let Some((at, of)) = sibling {
            head.push(Span::styled(format!("  [ {at}/{of} ]"), Style::new().fg(t.accent)));
        }
        if m.pinned {
            head.push(Span::styled("  pinned", Style::new().fg(t.warning)));
        }
        if let Some(s) = m.stats.as_ref().filter(|s| s.output_tokens > 0) {
            head.push(Span::styled(format!("  {:.0} tok/s", s.tps), muted));
        }
        doc.rows.push(Line::from(head).into());
    }
    for part in &m.parts {
        match part {
            Part::Reasoning { text, secs } => thinking(&mut doc, text, format!("Thought for {}", seconds(*secs)), show_thinking, width, t),
            Part::Text { text } if m.role == Role::User => {
                for mut row in markdown::plain(text, width, Style::new().fg(t.text), "") {
                    if row.line.width() == 0 {
                        row = Row::default();
                    }
                    doc.rows.push(row);
                }
            }
            Part::Text { text } => {
                let mut body = markdown::render(text, width, t, true);
                let known = doc.codes.len();
                body.rows.iter_mut().for_each(|r| r.code = r.code.map(|c| c + known));
                doc.rows.append(&mut body.rows);
                doc.codes.append(&mut body.codes);
            }
            Part::Document { name, text } => {
                let size = format!("▤ {name}  ({} lines)", text.lines().count());
                doc.rows.push(Line::styled(clip_width(&size, width), Style::new().fg(t.tool)).into());
                if expanded {
                    doc.rows.extend(markdown::plain(text, width, muted, "  "));
                }
            }
            Part::Image { blob, name, .. } => {
                doc.rows.push(Line::styled(clip_width(&format!("▧ {name}"), width), Style::new().fg(t.tool)).into());
                if m.role == Role::User || expanded {
                    doc.rows.extend((0..THUMB_ROWS).map(|i| Row { image: Some((blob.clone(), i)), ..Default::default() }));
                }
            }
            Part::ToolCall { name, args, .. } => {
                let args: String = match serde_json::from_str::<serde_json::Value>(args) {
                    Ok(serde_json::Value::Object(o)) => {
                        o.iter().map(|(k, v)| format!("{k}={}", v.as_str().map_or_else(|| v.to_string(), str::to_string))).collect::<Vec<_>>().join("  ")
                    }
                    _ => args.clone(),
                };
                let args = args.replace('\n', " ");
                let mut line = vec![Span::styled(format!("→ {name}  "), Style::new().fg(t.tool).add_modifier(Modifier::BOLD))];
                line.push(Span::styled(clip_width(&args, width.saturating_sub(name.width() + 4)), muted));
                doc.rows.push(Line::from(line).into());
            }
            Part::ToolResult { name, text, ok, .. } => {
                let (mark, color) = if *ok { ("✓", t.tool) } else { ("✗", t.error) };
                let lines = text.lines().count();
                let folded = !expanded && lines > 4;
                let hint = if folded { format!("  {lines} lines, Enter expands") } else { String::new() };
                let head = vec![Span::styled(format!("{mark} {name}"), Style::new().fg(color)), Span::styled(hint, muted)];
                doc.rows.push(Line::from(head).into());
                let shown: String = text.lines().take(if folded { 3 } else { 1000 }).map(|l| format!("{}\n", clip(l, 2000))).collect();
                doc.rows.extend(markdown::plain(&shown, width, muted, "│ "));
            }
        }
    }
    doc.rows.push(Row::default());
    doc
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

/// Lay out the transcript, reusing finished messages that have not changed.
pub fn layout(app: &mut App, width: usize) {
    if app.cache_key != (width, app.theme_name.clone(), app.show_thinking) {
        app.cache.clear();
        app.cache_key = (width, app.theme_name.clone(), app.show_thinking);
    }
    let mut rows = Rows::default();
    let add = |rows: &mut Rows, block: Rc<Block_>| {
        rows.starts.push(rows.total);
        rows.total += block.doc.rows.len();
        rows.blocks.push(block);
    };
    if let Some(v) = &app.view {
        for (i, m) in v.messages.iter().enumerate() {
            let sibling = v.siblings.get(&m.id).copied();
            let expanded = app.expanded.contains(&m.id);
            let key = (i, m.id.clone(), sibling, expanded, m.pinned);
            let block = app.cache.entry(key).or_insert_with(|| {
                Rc::new(Block_ { doc: message_block(m, sibling, expanded, app.show_thinking, width, &app.theme), message: Some(i) })
            });
            add(&mut rows, block.clone());
            for c in v.compactions.iter().filter(|c| c.upto == m.id && c.kind != "draft") {
                let what = if c.kind == "summary" { "summarised" } else { "trimmed" };
                let text = format!("── {} turns {what} for the model, {} tokens saved; the originals stay here ──", c.turns, tokens(c.saved));
                let mut doc = Doc::default();
                doc.rows.push(Line::styled(clip_width(&text, width), Style::new().fg(app.theme.warning)).into());
                doc.rows.push(Row::default());
                add(&mut rows, Rc::new(Block_ { doc, message: Some(i) }));
            }
        }
    }
    if app.busy() {
        let mut doc = Doc::default();
        let t = &app.theme;
        let (reasoning, text) = &app.partial;
        if !reasoning.is_empty() || !text.is_empty() {
            doc.rows.push(Line::styled("Lostra", Style::new().fg(t.assistant).add_modifier(Modifier::BOLD)).into());
        }
        if !reasoning.is_empty() {
            let open = text.is_empty() || app.show_thinking;
            thinking(&mut doc, reasoning, if text.is_empty() { "Thinking".into() } else { "Thought".into() }, open, width, t);
        }
        if !text.is_empty() {
            // Plain code while it streams; colors come when the message is done.
            let body = markdown::render(text, width, t, false);
            doc.rows.extend(body.rows);
            if let Some(last) = doc.rows.last_mut() {
                last.line.spans.push(Span::styled("▍", Style::new().fg(t.accent)));
            }
        }
        doc.rows.push(Row::default());
        add(&mut rows, Rc::new(Block_ { doc, message: None }));
    }
    app.rows = rows;
}

pub fn draw(f: &mut Frame, app: &mut App) {
    let t = app.theme;
    let area = f.area();
    f.render_widget(Block::new().style(Style::new().bg(t.background).fg(t.text)), area);
    if area.width < 24 || area.height < 8 {
        f.render_widget(Paragraph::new("Make the window larger"), area);
        return;
    }
    if let Some(gate) = &app.gate {
        draw_gate(f, area, gate, &t);
        return;
    }
    let side = if app.sidebar && area.width >= 70 { 30 } else { 0 };
    let [list, main] = Layout::horizontal([Constraint::Length(side), Constraint::Min(20)]).areas(area);
    app.areas.sidebar = list;
    if side > 0 {
        draw_sidebar(f, list, app);
    }
    let inner = main.width.saturating_sub(4) as usize;
    let input_rows = if app.approval().is_some() { 0 } else { app.input.lines(inner).len().clamp(1, 10) as u16 };
    let chips = u16::from(!app.chips.is_empty() || app.editing.is_some());
    let approval = app.approval().map(|a| (a.preview.lines().count() as u16 + 5).clamp(7, area.height / 2));
    let bottom = approval.unwrap_or(input_rows + 2 + chips);
    let [transcript, activity, box_area, status] =
        Layout::vertical([Constraint::Min(3), Constraint::Length(1), Constraint::Length(bottom), Constraint::Length(1)]).areas(main);
    draw_transcript(f, transcript, app);
    draw_activity(f, activity, app);
    if approval.is_some() {
        draw_approval(f, box_area, app);
    } else {
        draw_input(f, box_area, chips, app);
    }
    draw_status(f, status, app);
    draw_overlay(f, area, app);
}

fn framed(title: &str, color: ratatui::style::Color, t: &Theme) -> Block<'static> {
    Block::bordered()
        .border_type(BorderType::Rounded)
        .border_style(Style::new().fg(color))
        .title(Span::styled(format!(" {title} "), Style::new().fg(color).add_modifier(Modifier::BOLD)))
        .style(Style::new().bg(t.background).fg(t.text))
}

fn centered(area: Rect, width: u16, height: u16) -> Rect {
    let (w, h) = (width.min(area.width), height.min(area.height));
    Rect::new(area.x + (area.width - w) / 2, area.y + (area.height - h) / 2, w, h)
}

fn draw_gate(f: &mut Frame, area: Rect, gate: &super::Gate, t: &Theme) {
    let mut lines: Vec<Line> = vec![Line::default()];
    let title = match (&gate.recovery, gate.create) {
        (Some(code), _) => {
            lines.push("Your recovery code:".into());
            lines.push(Line::default());
            lines.push(Line::styled(code.clone(), Style::new().fg(t.accent).add_modifier(Modifier::BOLD)));
            lines.push(Line::default());
            lines.push("Write it down now. It is not stored anywhere. If you lose both the passphrase and this code, your chats cannot be recovered.".into());
            lines.push(Line::default());
            lines.push(Line::styled("Press Enter when you have saved it.", Style::new().fg(t.muted)));
            "Recovery code"
        }
        (None, true) => {
            lines.push("Everything Lostra stores is encrypted with a key that only your passphrase opens.".into());
            lines.push(Line::default());
            lines.push(if gate.first.is_some() { "Type it again:" } else { "Choose a passphrase (8 characters or more):" }.into());
            "Welcome to Lostra"
        }
        (None, false) => {
            lines.push("Passphrase or recovery code:".into());
            "Lostra is locked"
        }
    };
    let field = lines.len();
    if gate.recovery.is_none() {
        lines.push(Line::styled(format!("› {}", "•".repeat(gate.input.text.chars().count())), Style::new().fg(t.accent)));
        lines.push(Line::default());
        lines.push(match (&gate.error, gate.working) {
            (_, true) => Line::styled("Working…", Style::new().fg(t.muted)),
            (Some(e), _) => Line::styled(e.clone(), Style::new().fg(t.error)),
            _ => Line::styled("Enter continues, Ctrl+Q quits", Style::new().fg(t.muted)),
        });
    }
    let rect = centered(area, 62, 13);
    let inner = rect.inner(Margin::new(3, 1));
    f.render_widget(framed(title, t.accent, t), rect);
    let text = Paragraph::new(lines.clone()).wrap(Wrap { trim: false });
    f.render_widget(text, inner);
    if gate.recovery.is_none() {
        let above = Paragraph::new(lines[..field].to_vec()).wrap(Wrap { trim: false }).line_count(inner.width) as u16;
        let x = inner.x + 2 + gate.input.text.chars().count() as u16;
        f.set_cursor_position(Position::new(x.min(inner.right().saturating_sub(1)), inner.y + above));
    }
}

fn draw_sidebar(f: &mut Frame, area: Rect, app: &mut App) {
    let t = app.theme;
    let focused = app.focus == Focus::Sidebar;
    f.render_widget(Block::new().style(Style::new().bg(t.surface)), area);
    let inner = area.inner(Margin::new(1, 0));
    let width = inner.width as usize;
    let filter = if app.filter.is_empty() && !app.filtering { "Chats".to_string() } else { format!("/{}{}", app.filter, if app.filtering { "▍" } else { "" }) };
    let mut lines = vec![(Line::styled(filter, Style::new().fg(if focused { t.accent } else { t.muted }).add_modifier(Modifier::BOLD)), None)];
    let mut group = "";
    let shown = app.shown_sessions();
    let mut selected_row = 0;
    for (i, s) in shown.iter().enumerate() {
        let g = super::group(s);
        if g != group {
            group = g;
            lines.push((Line::default(), None));
            lines.push((Line::styled(g, Style::new().fg(t.muted)), None));
        }
        let open = app.view.as_ref().is_some_and(|v| v.session.id == s.id);
        let busy = app.busy_sessions.contains(&s.id);
        let mark = if busy { SPINNER[app.frame % 8] } else if open { "▌" } else { " " };
        let mut style = Style::new().fg(if open { t.accent } else { t.text });
        if focused && i == app.side_index {
            style = style.bg(t.accent).fg(t.background);
            selected_row = lines.len();
        }
        let text = clip_width(&s.title, width.saturating_sub(2));
        let pad = " ".repeat(width.saturating_sub(text.width() + 2));
        lines.push((Line::styled(format!("{mark} {text}{pad}"), style), Some(i)));
    }
    let skip = (selected_row + 2).saturating_sub(inner.height as usize);
    app.areas.side_rows = lines.iter().skip(skip).take(inner.height as usize).map(|l| l.1).collect();
    let text: Vec<Line> = lines.into_iter().skip(skip).map(|l| l.0).collect();
    f.render_widget(Paragraph::new(text), inner);
}

fn draw_transcript(f: &mut Frame, area: Rect, app: &mut App) {
    let t = app.theme;
    let inner = area.inner(Margin::new(2, 0));
    layout(app, inner.width as usize);
    app.areas.transcript = inner;
    let height = inner.height as usize;
    let max = app.rows.total.saturating_sub(height);
    if app.follow {
        app.scroll = max;
        app.cursor = app.rows.total.saturating_sub(1);
    }
    app.scroll = app.scroll.min(max);
    if app.rows.total == 0 {
        let engine = match &app.engine {
            State::Failed { error } => Line::styled(clip(error, 400), Style::new().fg(t.error)),
            _ => Line::styled(format!("{}  ·  Ctrl+K commands  ·  F1 keys", app.profile_name()), Style::new().fg(t.muted)),
        };
        let hello = vec![Line::styled("What do you need?", Style::new().fg(t.accent).add_modifier(Modifier::BOLD)), engine];
        let y = inner.height / 3;
        f.render_widget(Paragraph::new(hello).wrap(Wrap { trim: true }), Rect { y: inner.y + y, height: inner.height - y, ..inner });
        return;
    }
    let focused = app.focus == Focus::Transcript;
    let selection = app.selection_range();
    let mut images: Vec<(Rect, String)> = Vec::new();
    for y in 0..height.min(app.rows.total) {
        let at = app.scroll + y;
        let Some(row) = app.rows.row(at) else { continue };
        let rect = Rect { y: inner.y + y as u16, height: 1, ..inner };
        f.render_widget(&row.line, rect);
        if let Some((blob, 0)) = &row.image
            && y + THUMB_ROWS as usize <= height
        {
            images.push((Rect { height: THUMB_ROWS, ..rect }, blob.clone()));
        }
        if let Some(((r0, c0), (r1, c1))) = selection {
            if (r0..=r1).contains(&at) {
                let from = if at == r0 { c0 } else { 0 } as u16;
                let to = if at == r1 { c1 + 1 } else { row.line.width().max(1) } as u16;
                let x = (inner.x + from).min(inner.right());
                let span = Rect { x, width: (inner.x + to).min(inner.right()).saturating_sub(x), ..rect };
                f.buffer_mut().set_style(span, Style::new().bg(t.accent).fg(t.background));
            }
        } else if focused && at == app.cursor {
            f.buffer_mut().set_style(Rect { x: area.x, width: area.width, ..rect }, Style::new().bg(t.surface));
        }
    }
    for (rect, blob) in images {
        match app.images.get(&blob) {
            Some(Some(image)) => f.render_widget(ratatui_image::Image::new(image), rect),
            Some(None) => {}
            None => app.wanted_images.push(blob),
        }
    }
    if !app.follow {
        let left = app.rows.total - (app.scroll + height).min(app.rows.total);
        if left > 0 {
            let text = format!(" {left} more ↓ ");
            let w = text.width() as u16;
            let rect = Rect::new(inner.right().saturating_sub(w), inner.bottom() - 1, w, 1);
            f.render_widget(Line::styled(text, Style::new().bg(t.surface).fg(t.muted)), rect);
        }
    }
}

fn draw_activity(f: &mut Frame, area: Rect, app: &App) {
    let t = &app.theme;
    let area = area.inner(Margin::new(2, 0));
    if let Some((text, error, _)) = &app.notice {
        let style = Style::new().fg(if *error { t.error } else { t.warning });
        f.render_widget(Line::styled(clip_width(&text.replace('\n', " "), area.width as usize), style), area);
        return;
    }
    if !app.busy() {
        return;
    }
    let spin = if app.reduced { "•" } else { SPINNER[app.frame % 8] };
    let (done, total) = app.progress;
    let text = if app.approval().is_some() {
        "Waiting for your answer".to_string()
    } else if app.compacting {
        format!("{spin} Summarising older turns")
    } else if let State::Starting { profile } = &app.engine {
        format!("{spin} Loading {profile}  {}", seconds(app.since.elapsed().as_secs_f32()))
    } else if total > 0 && done < total && app.partial.0.is_empty() && app.partial.1.is_empty() {
        let width = 20;
        let filled = (done as usize * width) / total as usize;
        format!(
            "{spin} Reading the prompt {}{} {}%  ({} of {})",
            "━".repeat(filled), "┄".repeat(width - filled), done * 100 / total, tokens(done as usize), tokens(total as usize)
        )
    } else if !app.tool.is_empty() {
        format!("{spin} {}", app.tool)
    } else if !app.partial.1.is_empty() {
        format!("{spin} Writing")
    } else {
        format!("{spin} Thinking")
    };
    f.render_widget(Line::styled(clip_width(&text, area.width as usize), Style::new().fg(t.accent)), area);
}

fn draw_input(f: &mut Frame, area: Rect, chips: u16, app: &mut App) {
    let t = app.theme;
    let focused = app.focus == Focus::Input;
    let block = Block::bordered().border_type(BorderType::Rounded).border_style(Style::new().fg(if focused { t.accent } else { t.muted }));
    let inner = block.inner(area).inner(Margin::new(1, 0));
    f.render_widget(block, area);
    app.areas.input = area;
    if chips > 0 {
        let mut spans = Vec::new();
        if app.editing.is_some() {
            spans.push(Span::styled("editing (Esc cancels)  ", Style::new().fg(t.warning)));
        }
        for c in &app.chips {
            spans.push(Span::styled(format!(" {} · {} ", c.label, tokens(c.tokens)), Style::new().bg(t.surface).fg(t.tool)));
            spans.push(Span::raw(" "));
        }
        f.render_widget(Line::from(spans), Rect { height: 1, ..inner });
    }
    let field = Rect { y: inner.y + chips, height: inner.height.saturating_sub(chips), ..inner };
    let width = field.width as usize;
    app.input_width = width;
    if app.input.text.is_empty() {
        let hint = if app.focus == Focus::Input { "Message, or / for commands" } else { "Tab to write" };
        f.render_widget(Line::styled(hint, Style::new().fg(t.muted)), field);
    }
    let (x, y) = app.input.position(width);
    let skip = (y + 1).saturating_sub(field.height as usize);
    let lines: Vec<Line> = app.input.lines(width).into_iter().skip(skip).map(|(a, b)| Line::raw(app.input.text[a..b].replace('\t', " "))).collect();
    f.render_widget(Paragraph::new(lines), field);
    if focused && matches!(app.overlay, Overlay::None) {
        f.set_cursor_position(Position::new((field.x + x as u16).min(field.right()), field.y + (y - skip) as u16));
    }
}

fn draw_approval(f: &mut Frame, area: Rect, app: &App) {
    let t = &app.theme;
    let Some(a) = app.approval() else { return };
    let title = if a.tool == "continue" { "Keep going?".to_string() } else { format!("Allow {}?", a.tool) };
    f.render_widget(framed(&title, t.warning, t), area);
    let inner = area.inner(Margin::new(2, 1));
    let [body, keys] = Layout::vertical([Constraint::Min(1), Constraint::Length(1)]).areas(inner);
    let edit = ["write_file", "edit_file"].contains(&a.tool.as_str());
    let lines: Vec<Line> = a
        .preview
        .lines()
        .map(|l| {
            let color = match l.chars().next() {
                Some('+') if edit => t.code[1],
                Some('-') if edit => t.error,
                Some('@') if edit => t.muted,
                _ => t.text,
            };
            Line::styled(l.replace('\t', "    "), Style::new().fg(color))
        })
        .collect();
    let text = Paragraph::new(lines).wrap(Wrap { trim: false });
    let more = text.line_count(body.width).saturating_sub(body.height as usize + app.approval_scroll as usize);
    f.render_widget(text.scroll((app.approval_scroll, 0)), body);
    let mut hint = if a.tool == "continue" { "y yes   n no".to_string() } else { "y allow   n refuse   a always in this chat   e edit".to_string() };
    if more > 0 {
        hint = format!("{hint}   ↓ {more} more lines");
    }
    f.render_widget(Line::styled(hint, Style::new().fg(t.accent)), keys);
}

fn draw_status(f: &mut Frame, area: Rect, app: &App) {
    let t = &app.theme;
    f.render_widget(Block::new().style(Style::new().bg(t.surface)), area);
    let muted = Style::new().fg(t.muted);
    let mut left = vec![Span::raw(" "), Span::styled(app.profile_name(), Style::new().fg(t.accent))];
    if let Some(v) = &app.view {
        left.push(Span::styled(format!(" · think {}", v.session.think), muted));
        let used = v.session.ctx_tokens;
        let share = used as f64 / app.ctx.max(1) as f64;
        let color = if share > 0.85 { t.error } else if share > 0.6 { t.warning } else { t.text };
        let filled = ((share * 8.0).round() as usize).min(8);
        left.push(Span::styled(format!("  {}{} ", "▰".repeat(filled), "▱".repeat(8 - filled)), Style::new().fg(color)));
        left.push(Span::styled(format!("{} / {}", tokens(used), tokens(app.ctx)), Style::new().fg(color)));
        if let Some(s) = v.messages.iter().rev().find_map(|m| m.stats.as_ref()).filter(|s| s.output_tokens > 0) {
            left.push(Span::styled(format!("  {:.0} tok/s", s.tps), muted));
        }
    }
    let (state, color) = match &app.engine {
        State::Stopped => ("○ off", t.muted),
        State::Starting { .. } => ("◌ loading", t.warning),
        State::Ready { .. } => ("● ready", t.user),
        State::Failed { .. } => ("● failed", t.error),
    };
    let mut right = Vec::new();
    if let Some((used, total)) = app.vram {
        right.push(Span::styled(format!("VRAM {:.1}/{:.0} GB  ", used as f64 / 1024.0, total as f64 / 1024.0), muted));
    }
    right.push(Span::styled(state, Style::new().fg(color)));
    right.push(Span::raw(" "));
    let right = Line::from(right);
    let w = (right.width() as u16).min(area.width);
    let left = Line::from(left);
    if left.width() as u16 + w < area.width {
        f.render_widget(right, Rect { x: area.right() - w, width: w, ..area });
    }
    f.render_widget(left, area);
}

fn draw_overlay(f: &mut Frame, area: Rect, app: &mut App) {
    let t = app.theme;
    match &mut app.overlay {
        Overlay::None => {}
        Overlay::Text { title, text, scroll } => {
            let rect = centered(area, 92, area.height.saturating_sub(4));
            f.render_widget(Clear, rect);
            f.render_widget(framed(title, t.accent, &t), rect);
            let inner = rect.inner(Margin::new(2, 1));
            let body = Paragraph::new(text.as_str()).wrap(Wrap { trim: false });
            *scroll = (*scroll).min((body.line_count(inner.width) as u16).saturating_sub(inner.height));
            f.render_widget(body.scroll((*scroll, 0)), inner);
        }
        Overlay::Prompt(p) => {
            let rect = centered(area, 70, 6);
            f.render_widget(Clear, rect);
            f.render_widget(framed(&p.title, t.accent, &t), rect);
            let inner = rect.inner(Margin::new(2, 1));
            let shown = if p.secret { "•".repeat(p.input.text.chars().count()) } else { p.input.text.clone() };
            let width = inner.width as usize - 1;
            // Show the end of a long value, where the cursor is.
            let skip = shown.chars().count().saturating_sub(width);
            let shown: String = shown.chars().skip(skip).collect();
            f.render_widget(Line::raw(shown.clone()), Rect { y: inner.y + 1, height: 1, ..inner });
            f.render_widget(Line::styled(p.hint.clone(), Style::new().fg(t.muted)), Rect { y: inner.y + 3, height: 1, ..inner });
            let before = if skip > 0 || p.secret { shown.width() } else { p.input.text[..p.input.cursor].width() };
            f.set_cursor_position(Position::new(inner.x + before as u16, inner.y + 1));
        }
        Overlay::Pick(p) => {
            let rect = centered(area, 84, (p.shown.len() as u16 + 4).clamp(8, area.height.saturating_sub(4)));
            f.render_widget(Clear, rect);
            f.render_widget(framed(&p.title, t.accent, &t), rect);
            let inner = rect.inner(Margin::new(2, 1));
            f.render_widget(Line::from(vec![Span::styled("› ", Style::new().fg(t.accent)), Span::raw(p.query.text.clone())]), Rect { height: 1, ..inner });
            let rows = inner.height.saturating_sub(1) as usize;
            let skip = (p.index + 1).saturating_sub(rows);
            for (y, i) in p.shown.iter().skip(skip).take(rows).enumerate() {
                let item = &p.items[*i];
                let on = y + skip == p.index;
                let rect = Rect { y: inner.y + 1 + y as u16, height: 1, ..inner };
                let (main, side) = if on { (Style::new().bg(t.accent).fg(t.background), Style::new().bg(t.accent).fg(t.background)) } else { (Style::new(), Style::new().fg(t.muted)) };
                let label = clip_width(&item.label, inner.width as usize);
                let detail = clip_width(&item.detail, (inner.width as usize).saturating_sub(label.width() + 2));
                let pad = (inner.width as usize).saturating_sub(label.width() + detail.width());
                f.render_widget(Line::from(vec![Span::styled(label, main), Span::styled(" ".repeat(pad), main), Span::styled(detail, side)]), rect);
            }
            if p.shown.is_empty() {
                f.render_widget(Line::styled("Nothing matches", Style::new().fg(t.muted)), Rect { y: inner.y + 1, height: 1, ..inner });
            }
            f.set_cursor_position(Position::new(inner.x + 2 + p.query.text.width() as u16, inner.y));
        }
    }
}

pub fn help(app: &App) -> String {
    let mut out = String::new();
    for (scope, title) in [(Scope::Global, "Everywhere"), (Scope::Transcript, "Reading (Tab or Esc from the input)"), (Scope::Sidebar, "Chat list")] {
        out.push_str(&format!("{title}\n"));
        for a in ACTIONS.iter().filter(|a| a.scope == scope) {
            let key = app.keymap.key_for(scope, a.name);
            let shown = if key.is_empty() { format!("/{}", a.name) } else { key };
            out.push_str(&format!("  {shown:<12} {}\n", a.about));
        }
        out.push('\n');
    }
    out + "Tab moves between the input, the reading view and the chat list."
}
