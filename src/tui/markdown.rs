//! Markdown to wrapped, styled terminal rows.
use super::theme::Theme;
use pulldown_cmark::{
    BlockQuoteKind, CodeBlockKind, Event, HeadingLevel, Options, Parser, Tag, TagEnd,
};
use ratatui::style::{Color, Modifier, Style};
use ratatui::text::{Line, Span};
use std::sync::OnceLock;
use syntect::easy::HighlightLines;
use syntect::highlighting::{
    Color as SynColor, ScopeSelectors, StyleModifier, Theme as SynTheme, ThemeItem, ThemeSettings,
};
use syntect::parsing::SyntaxSet;
use unicode_segmentation::UnicodeSegmentation;
use unicode_width::UnicodeWidthStr;

#[derive(Clone, Debug)]
pub struct InlineImage {
    /// `(blob_id, col_offset, col_width)` slots rendered horizontally on row 0.
    pub slots: Vec<(String, u16, u16)>,
    pub row: u16,
    pub height: u16,
}

#[derive(Clone, Debug, Default)]
pub struct Row {
    pub line: Line<'static>,
    /// Set on the header row of a code block: its number in the message, from 0.
    pub code: Option<usize>,
    /// Inline image(s) drawn over this row (and subsequent rows up to `height`).
    pub image: Option<InlineImage>,
    /// The collapsible section this row belongs to, and whether it is the section's header.
    pub fold: Option<(std::rc::Rc<str>, bool)>,
    /// Continues the row above: one line of text that was wrapped here.
    pub soft: bool,
    /// Columns at the start that are drawing, not text. `DRAWN` means all of them.
    pub skip: u16,
    pub card: Option<Card>,
    /// Index into `Doc::links` if this row holds a link.
    pub link: Option<usize>,
}

/// The background a row is drawn on, and the color of its left edge.
#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Card {
    pub fill: Fill,
    pub edge: Option<Color>,
}

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Fill {
    /// Something the user wrote.
    User,
    /// The line of a thought or tool call that opens it.
    Head,
    /// What is inside, and code.
    Body,
}

pub const DRAWN: u16 = u16::MAX;

impl From<Line<'static>> for Row {
    fn from(line: Line<'static>) -> Self {
        Row {
            line,
            ..Default::default()
        }
    }
}

#[derive(Clone, Default)]
pub struct Doc {
    pub rows: Vec<Row>,
    pub codes: Vec<String>,
    pub links: Vec<String>,
}

fn clean(s: &str) -> String {
    s.replace('\t', "    ")
}

/// Wrap styled text at spaces; words wider than a line are split.
/// `skip` is how many columns of `first` are drawing; all of `rest` is.
pub fn wrap(
    spans: &[Span<'static>],
    width: usize,
    first: &str,
    rest: &str,
    prefix: Style,
    skip: usize,
) -> Vec<Row> {
    let width = width.max(3);
    let mut out: Vec<Row> = Vec::new();
    let mut next = (false, skip as u16);
    let mut line = vec![Span::styled(first.to_string(), prefix)];
    let mut used = first.width();
    let mut fresh = true;
    let mut flush = |line: &mut Vec<Span<'static>>, used: &mut usize, soft: bool| {
        let line = Line::from(std::mem::replace(
            line,
            vec![Span::styled(rest.to_string(), prefix)],
        ));
        let (this, skip) = std::mem::replace(&mut next, (soft, rest.width() as u16));
        out.push(Row {
            line,
            soft: this,
            skip,
            ..Default::default()
        });
        *used = rest.width();
    };
    for span in spans {
        for word in clean(&span.content).split_inclusive(' ') {
            if word == "\n" {
                flush(&mut line, &mut used, false);
                fresh = true;
                continue;
            }
            let trimmed = word.trim_end_matches(' ').width();
            if used + trimmed > width && !fresh {
                flush(&mut line, &mut used, true);
            }
            if used + trimmed > width {
                for g in word.graphemes(true) {
                    if used + g.width() > width {
                        flush(&mut line, &mut used, true);
                    }
                    used += g.width();
                    line.push(Span::styled(g.to_string(), span.style));
                }
            } else {
                used += word.width();
                line.push(Span::styled(word.to_string(), span.style));
            }
            fresh = false;
        }
    }
    flush(&mut line, &mut used, false);
    out
}

/// Plain text with a rail or indent in front of every row.
pub fn plain(text: &str, width: usize, style: Style, rail: &str, rail_style: Style) -> Vec<Row> {
    text.lines()
        .flat_map(|l| {
            wrap(
                &[Span::styled(l.to_string(), style)],
                width,
                rail,
                rail,
                rail_style,
                rail.width(),
            )
        })
        .collect()
}

fn syntaxes() -> &'static SyntaxSet {
    static SET: OnceLock<SyntaxSet> = OnceLock::new();
    SET.get_or_init(SyntaxSet::load_defaults_newlines)
}

// syntect wants RGB, so each role gets a marker color that is mapped back to the theme's own color.
fn syntax_theme() -> &'static SynTheme {
    static THEME: OnceLock<SynTheme> = OnceLock::new();
    THEME.get_or_init(|| {
        let scopes = [
            "keyword, storage, keyword.operator.word",
            "string",
            "comment",
            "constant",
            "entity.name.function, support.function, variable.function",
            "entity.name.type, entity.name.class, support.type, support.class, storage.type, entity.name.tag",
        ];
        let marker = |r: u8| SynColor { r, g: 0, b: 0, a: 255 };
        SynTheme {
            settings: ThemeSettings { foreground: Some(marker(255)), ..Default::default() },
            scopes: scopes
                .iter()
                .enumerate()
                .map(|(i, s)| ThemeItem {
                    scope: s.parse::<ScopeSelectors>().expect("valid scope"),
                    style: StyleModifier { foreground: Some(marker(i as u8)), background: None, font_style: None },
                })
                .collect(),
            ..Default::default()
        }
    })
}

fn code_rows(
    doc: &mut Doc,
    lang: &str,
    code: &str,
    width: usize,
    t: &Theme,
    indent: &str,
    highlight: bool,
) {
    let (n, top) = (doc.codes.len(), doc.rows.len());
    let label = format!(
        "{indent}╭ {} {}  ⧉ copy",
        n + 1,
        if lang.is_empty() { "text" } else { lang }
    );
    doc.rows.push(Row {
        line: Line::styled(label, Style::new().fg(t.muted)),
        code: Some(n),
        skip: DRAWN,
        ..Default::default()
    });
    let syntax = syntaxes()
        .find_syntax_by_token(lang)
        .filter(|_| highlight && code.len() < 200_000);
    let mut highlighter = syntax.map(|s| HighlightLines::new(s, syntax_theme()));
    let bar = format!("{indent}│ ");
    for line in code.split_inclusive('\n') {
        let spans: Vec<Span<'static>> = match highlighter
            .as_mut()
            .and_then(|h| h.highlight_line(line, syntaxes()).ok())
        {
            Some(parts) => parts
                .into_iter()
                .map(|(s, text)| {
                    let color = t
                        .code
                        .get(s.foreground.r as usize)
                        .copied()
                        .unwrap_or(t.text);
                    Span::styled(clean(text.trim_end_matches('\n')), Style::new().fg(color))
                })
                .collect(),
            None => vec![Span::styled(
                clean(line.trim_end_matches('\n')),
                Style::new().fg(t.text),
            )],
        };
        // Code wraps anywhere, without a hanging indent, so nothing is hidden.
        let (mut row, mut used) = (
            vec![Span::styled(bar.clone(), Style::new().fg(t.muted))],
            bar.width(),
        );
        let (mut soft, skip) = (false, bar.width() as u16);
        for span in spans {
            let mut piece = String::new();
            for g in span.content.graphemes(true) {
                if used + g.width() > width.max(bar.width() + 4) {
                    row.push(Span::styled(std::mem::take(&mut piece), span.style));
                    let line = Line::from(std::mem::replace(
                        &mut row,
                        vec![Span::styled(bar.clone(), Style::new().fg(t.muted))],
                    ));
                    doc.rows.push(Row {
                        line,
                        soft,
                        skip,
                        ..Default::default()
                    });
                    soft = true;
                    used = bar.width();
                }
                piece.push_str(g);
                used += g.width();
            }
            row.push(Span::styled(piece, span.style));
        }
        doc.rows.push(Row {
            line: Line::from(row),
            soft,
            skip,
            ..Default::default()
        });
    }
    doc.rows.push(Row {
        line: Line::styled(format!("{indent}╰"), Style::new().fg(t.muted)),
        skip: DRAWN,
        ..Default::default()
    });
    doc.rows[top..].iter_mut().for_each(|r| {
        r.card = Some(Card {
            fill: Fill::Body,
            edge: None,
        })
    });
    doc.codes.push(code.trim_end_matches('\n').to_string());
}

fn table_rows(doc: &mut Doc, rows: &[Vec<String>], width: usize, t: &Theme) {
    let columns = rows.iter().map(Vec::len).max().unwrap_or(0);
    if columns == 0 {
        return;
    }
    let mut widths: Vec<usize> = (0..columns)
        .map(|c| {
            rows.iter()
                .filter_map(|r| r.get(c))
                .map(|s| s.width())
                .max()
                .unwrap_or(0)
                .max(3)
        })
        .collect();
    let room = width.saturating_sub(3 * (columns - 1)).max(columns * 4);
    while widths.iter().sum::<usize>() > room {
        let widest = (0..columns).max_by_key(|c| widths[*c]).unwrap_or(0);
        widths[widest] -= 1;
    }
    for (i, row) in rows.iter().enumerate() {
        let style = if i == 0 {
            Style::new().fg(t.accent).add_modifier(Modifier::BOLD)
        } else {
            Style::new().fg(t.text)
        };
        let cells: Vec<Vec<String>> = (0..columns)
            .map(|c| {
                let text = row.get(c).cloned().unwrap_or_default();
                wrap(&[Span::raw(text)], widths[c], "", "", style, 0)
                    .iter()
                    .map(|r| r.line.to_string().trim_end().to_string())
                    .collect()
            })
            .collect();
        for line in 0..cells.iter().map(Vec::len).max().unwrap_or(1) {
            let mut spans = Vec::new();
            for (c, cell) in cells.iter().enumerate() {
                if c > 0 {
                    spans.push(Span::styled(" │ ", Style::new().fg(t.muted)));
                }
                let text = cell.get(line).cloned().unwrap_or_default();
                let pad = widths[c].saturating_sub(text.width());
                spans.push(Span::styled(format!("{text}{}", " ".repeat(pad)), style));
            }
            doc.rows.push(Line::from(spans).into());
        }
        if i == 0 {
            let rule: Vec<String> = widths.iter().map(|w| "─".repeat(*w)).collect();
            doc.rows
                .push(Line::styled(rule.join("─┼─"), Style::new().fg(t.muted)).into());
        }
    }
}

/// Models write `a \`b\` c` for code that contains backticks. Markdown knows no such escape and would end the code at
/// the first one and turn the rest of the paragraph inside out, so write it the way markdown wants it.
fn mend(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    let mut fenced = false;
    for line in text.split_inclusive('\n') {
        let fence = line.trim_start().starts_with("```");
        fenced ^= fence;
        if fence || fenced || !line.contains("\\`") {
            out.push_str(line);
            continue;
        }
        let mut rest = line;
        while let Some(at) = rest.find('`') {
            let run = rest[at..].chars().take_while(|c| *c == '`').count();
            let body = &rest[at + run..];
            out.push_str(&rest[..at]);
            let escaped = run > 1 || rest[..at].ends_with('\\');
            // The first backtick without a backslash ends the code.
            let end = (!escaped)
                .then(|| {
                    body.match_indices('`')
                        .map(|m| m.0)
                        .find(|i| !body[..*i].ends_with('\\'))
                })
                .flatten();
            let inside = end.map(|e| &body[..e]).filter(|b| {
                let n = b.matches("\\`").count();
                n > 0 && n % 2 == 0
            });
            if let (Some(code), Some(end)) = (inside, end) {
                out.push_str(&format!("`` {} ``", code.replace("\\`", "`")));
                rest = &body[end + 1..];
                continue;
            }
            // Ordinary code: step over all of it, so its end is not taken for a beginning.
            let mark = "`".repeat(run);
            let next = if rest[..at].ends_with('\\') {
                0
            } else {
                body.find(&mark).map_or(0, |e| e + run)
            };
            out.push_str(&rest[at..at + run + next]);
            rest = &body[next..];
        }
        out.push_str(rest);
    }
    out
}

pub fn render(text: &str, width: usize, t: &Theme, highlight: bool) -> Doc {
    let mut doc = Doc::default();
    let base = Style::new().fg(t.text);
    let mut style = vec![base];
    let mut spans: Vec<Span<'static>> = Vec::new();
    let mut lists: Vec<Option<u64>> = Vec::new();
    let mut marker: Option<String> = None;
    let mut quotes = 0usize;
    let mut alerts: Vec<Option<(Color, &'static str)>> = Vec::new();
    let mut alert_head = false;
    let mut code: Option<(String, String)> = None;
    let mut table: Option<Vec<Vec<String>>> = None;
    let mut link = String::new();
    let mut in_link = 0usize;
    let mut row_link: Option<usize> = None;

    fn flush(
        doc: &mut Doc,
        spans: &mut Vec<Span<'static>>,
        marker: &mut Option<String>,
        width: usize,
        ctx: (usize, usize, Color, usize),
        row_link: &mut Option<usize>,
    ) {
        let (quotes, depth, bar_color, in_link) = ctx;
        if spans.is_empty() && marker.is_none() {
            return;
        }
        let bar = "▎ ".repeat(quotes);
        let pad = "  ".repeat(depth.saturating_sub(1));
        let bullet = marker.take();
        let first = format!(
            "{bar}{pad}{}",
            bullet.clone().unwrap_or_else(|| if depth > 0 {
                "  ".into()
            } else {
                String::new()
            })
        );
        let rest = format!(
            "{bar}{pad}{}",
            if depth > 0 {
                " ".repeat(bullet.map_or(2, |b| b.width()))
            } else {
                String::new()
            }
        );
        let link_idx = if in_link > 0 {
            *row_link
        } else {
            row_link.take()
        };
        let mut rows = wrap(
            spans,
            width,
            &first,
            &rest,
            Style::new().fg(bar_color),
            bar.width(),
        );
        if link_idx.is_some() {
            rows.iter_mut().for_each(|r| r.link = link_idx);
        }
        doc.rows.extend(rows);
        spans.clear();
    }
    let gap = |doc: &mut Doc| {
        if doc.rows.last().is_some_and(|r| r.line.width() > 0) {
            doc.rows.push(Row::default());
        }
    };

    let text = mend(text);
    for event in Parser::new_ext(
        &text,
        Options::ENABLE_TABLES
            | Options::ENABLE_STRIKETHROUGH
            | Options::ENABLE_TASKLISTS
            | Options::ENABLE_GFM,
    ) {
        let top = *style.last().unwrap_or(&base);
        let bar_color = alerts
            .iter()
            .rev()
            .flatten()
            .next()
            .map_or(t.muted, |a| a.0);
        let fctx = (quotes, lists.len(), bar_color, in_link);
        match event {
            Event::Start(tag) => match tag {
                Tag::Paragraph if lists.is_empty() => {
                    if !std::mem::take(&mut alert_head) {
                        gap(&mut doc);
                    }
                }
                Tag::Paragraph => alert_head = false,
                Tag::Heading { level, .. } => {
                    alert_head = false;
                    gap(&mut doc);
                    let extra = if level <= HeadingLevel::H2 {
                        Modifier::BOLD | Modifier::UNDERLINED
                    } else {
                        Modifier::BOLD
                    };
                    style.push(top.fg(t.accent).add_modifier(extra));
                }
                Tag::BlockQuote(kind) => {
                    let alert = kind.map(|k| match k {
                        BlockQuoteKind::Note => (t.tool, "Note"),
                        BlockQuoteKind::Tip => (t.success(), "Tip"),
                        BlockQuoteKind::Important => (t.accent, "Important"),
                        BlockQuoteKind::Warning => (t.warning, "Warning"),
                        BlockQuoteKind::Caution => (t.error, "Caution"),
                    });
                    if let Some((color, title)) = alert {
                        gap(&mut doc);
                        let bar = "▎ ".repeat(quotes + 1);
                        let skip = bar.width() as u16;
                        doc.rows.push(Row {
                            line: Line::from(vec![
                                Span::styled(bar, Style::new().fg(color)),
                                Span::styled(
                                    title,
                                    Style::new().fg(color).add_modifier(Modifier::BOLD),
                                ),
                            ]),
                            skip,
                            ..Default::default()
                        });
                        alert_head = true;
                    }
                    alerts.push(alert);
                    quotes += 1;
                }
                Tag::CodeBlock(kind) => {
                    flush(
                        &mut doc,
                        &mut spans,
                        &mut marker,
                        width,
                        fctx,
                        &mut row_link,
                    );
                    let lang = if let CodeBlockKind::Fenced(l) = kind {
                        l.split([' ', ',']).next().unwrap_or("").to_string()
                    } else {
                        String::new()
                    };
                    code = Some((lang, String::new()));
                }
                Tag::List(start) => {
                    flush(
                        &mut doc,
                        &mut spans,
                        &mut marker,
                        width,
                        fctx,
                        &mut row_link,
                    );
                    if lists.is_empty() {
                        gap(&mut doc);
                    }
                    lists.push(start);
                }
                Tag::Item => {
                    marker = Some(match lists.last_mut() {
                        Some(Some(n)) => {
                            *n += 1;
                            format!("{}. ", *n - 1)
                        }
                        _ => "• ".into(),
                    });
                }
                Tag::Emphasis => style.push(top.add_modifier(Modifier::ITALIC)),
                Tag::Strong => style.push(top.add_modifier(Modifier::BOLD)),
                Tag::Strikethrough => style.push(top.add_modifier(Modifier::CROSSED_OUT)),
                Tag::Link { dest_url, .. } => {
                    link = dest_url.to_string();
                    in_link += 1;
                    if link.starts_with("http://") || link.starts_with("https://") {
                        row_link.get_or_insert_with(|| {
                            let idx = doc.links.len();
                            doc.links.push(link.clone());
                            idx
                        });
                    }
                    style.push(top.fg(t.tool).add_modifier(Modifier::UNDERLINED));
                }
                Tag::Table(_) => {
                    gap(&mut doc);
                    table = Some(Vec::new());
                }
                Tag::TableHead | Tag::TableRow => {
                    if let Some(rows) = &mut table {
                        rows.push(Vec::new());
                    }
                }
                _ => {}
            },
            Event::End(tag) => match tag {
                TagEnd::Paragraph | TagEnd::Item => {
                    flush(
                        &mut doc,
                        &mut spans,
                        &mut marker,
                        width,
                        fctx,
                        &mut row_link,
                    );
                }
                TagEnd::Heading(_) => {
                    flush(
                        &mut doc,
                        &mut spans,
                        &mut marker,
                        width,
                        fctx,
                        &mut row_link,
                    );
                    style.pop();
                }
                TagEnd::BlockQuote(_) => {
                    flush(
                        &mut doc,
                        &mut spans,
                        &mut marker,
                        width,
                        fctx,
                        &mut row_link,
                    );
                    alert_head = false;
                    alerts.pop();
                    quotes = quotes.saturating_sub(1);
                }
                TagEnd::CodeBlock => {
                    if let Some((lang, body)) = code.take() {
                        code_rows(
                            &mut doc,
                            &lang,
                            &body,
                            width,
                            t,
                            &"  ".repeat(lists.len()),
                            highlight,
                        );
                    }
                }
                TagEnd::List(_) => {
                    lists.pop();
                }
                TagEnd::Emphasis | TagEnd::Strong | TagEnd::Strikethrough => {
                    style.pop();
                }
                TagEnd::Link => {
                    style.pop();
                    in_link = in_link.saturating_sub(1);
                    let shown: String = spans.iter().map(|s| s.content.as_ref()).collect();
                    if !link.is_empty() && !shown.ends_with(&link) {
                        spans.push(Span::styled(format!(" ({link})"), Style::new().fg(t.muted)));
                    }
                }
                TagEnd::TableCell => {
                    if let Some(row) = table.as_mut().and_then(|r| r.last_mut()) {
                        row.push(spans.drain(..).map(|s| s.content.into_owned()).collect());
                    }
                }
                TagEnd::Table => {
                    if let Some(rows) = table.take() {
                        table_rows(&mut doc, &rows, width, t);
                    }
                }
                _ => {}
            },
            Event::Text(s) => match &mut code {
                Some((_, body)) => body.push_str(&s),
                None => spans.push(Span::styled(s.to_string(), top)),
            },
            Event::Code(s) => spans.push(Span::styled(s.to_string(), top.fg(t.code[1]))),
            Event::Html(s) | Event::InlineHtml(s) => {
                spans.push(Span::styled(s.to_string(), Style::new().fg(t.muted)))
            }
            Event::SoftBreak => spans.push(Span::styled(" ", top)),
            Event::HardBreak => spans.push(Span::raw("\n")),
            Event::Rule => {
                gap(&mut doc);
                doc.rows
                    .push(Line::styled("─".repeat(width.min(40)), Style::new().fg(t.muted)).into());
            }
            Event::TaskListMarker(done) => {
                marker = Some(if done { "☑ ".into() } else { "☐ ".into() })
            }
            _ => {}
        }
    }
    let bar_color = alerts
        .iter()
        .rev()
        .flatten()
        .next()
        .map_or(t.muted, |a| a.0);
    flush(
        &mut doc,
        &mut spans,
        &mut marker,
        width,
        (quotes, lists.len(), bar_color, in_link),
        &mut row_link,
    );
    doc
}

#[cfg(test)]
mod tests {
    use super::*;

    fn theme() -> Theme {
        let dir = tempfile::tempdir().unwrap();
        crate::tui::theme::load(&crate::config::test_paths(dir.path()), "terminal").unwrap()
    }

    #[test]
    fn escaped_backticks_stay_inside_code() {
        assert_eq!(
            mend(r"a `new Error(\`HTTP ${s}\`)` and `b`"),
            "a `` new Error(`HTTP ${s}`) `` and `b`"
        );
        for same in [
            "`a` and `b`",
            r"a lone `\` and `x`",
            r"\`not code\`",
            "``x \\`y\\` z``",
            "```\n`\\`a\\``\n```\n",
        ] {
            assert_eq!(mend(same), same);
        }
        let doc = render(r"say `a \`b\` c` now", 80, &theme(), false);
        assert_eq!(doc.rows[0].line.to_string(), "say a `b` c now");
    }

    #[test]
    fn everything_fits_the_width_and_nothing_is_lost() {
        let text = "# Title\n\nA paragraph with **bold** words that has to wrap somewhere, and averyveryverylongwordthatcannotfit.\n\n1. one\n2. two\n   - nested item that is long enough to wrap around\n\n> quoted\n\n```rust\nfn main() { println!(\"hello, a rather long line of code\"); }\n```\n\n| a | b |\n|---|---|\n| cell one is long | x |\n";
        for width in [20, 40, 100] {
            let doc = render(text, width, &theme(), true);
            for row in &doc.rows {
                assert!(
                    row.line.width() <= width.max(24),
                    "{width}: {:?}",
                    row.line.to_string()
                );
            }
            let all: String = doc
                .rows
                .iter()
                .map(|r| r.line.to_string())
                .collect::<String>()
                .replace(['│', ' '], "");
            for want in [
                "averyveryverylongwordthatcannotfit",
                "1.one",
                "2.two",
                "•nested",
                "println!(\"hello,",
                "quoted",
            ] {
                assert!(all.contains(want), "{width}: {want} missing in {all}");
            }
            assert_eq!(
                doc.codes,
                ["fn main() { println!(\"hello, a rather long line of code\"); }"]
            );
            assert_eq!(doc.rows.iter().filter(|r| r.code == Some(0)).count(), 1);
        }
    }

    #[test]
    fn gfm_alerts_and_links_are_rendered() {
        let doc = render(
            "> [!WARNING]\n> watch out\n\nSee [docs](https://example.com/a).",
            80,
            &theme(),
            false,
        );
        assert_eq!(doc.rows[0].line.to_string(), "▎ Warning");
        assert!(doc.rows[1].line.to_string().contains("watch out"));
        assert_eq!(doc.links, ["https://example.com/a"]);
        assert!(doc.rows.iter().any(|r| r.link == Some(0)));
    }
}
