//! Text selection, fuzzy matching, pasted paths, file listing and branch tree formatting.
use super::{Item, markdown, view};
use crate::config::expand;
use crate::store::{Message, Role};
use nucleo_matcher::pattern::{CaseMatching, Normalization, Pattern};
use nucleo_matcher::{Matcher, Utf32Str};
use std::collections::{HashMap, HashSet};
use std::path::{Path, PathBuf};

pub(super) type Range = ((usize, usize), (usize, usize));

pub(super) fn fuzzy(query: &str, items: &[Item]) -> Vec<usize> {
    if query.is_empty() {
        return (0..items.len()).collect();
    }
    let pattern = Pattern::parse(query, CaseMatching::Smart, Normalization::Smart);
    let mut matcher = Matcher::new(nucleo_matcher::Config::DEFAULT);
    let mut buffer = Vec::new();
    let mut scored: Vec<(u32, usize)> = items
        .iter()
        .enumerate()
        .filter_map(|(i, item)| Some((pattern.score(Utf32Str::new(&item.label, &mut buffer), &mut matcher)?, i)))
        .collect();
    scored.sort_by(|a, b| b.0.cmp(&a.0).then(a.1.cmp(&b.1)));
    scored.into_iter().map(|s| s.1).collect()
}

/// A dropped or pasted file arrives as a path, sometimes quoted or as a file:// URL.
pub(super) fn pasted_path(text: &str) -> Option<PathBuf> {
    let t = text.trim();
    if t.is_empty() || t.contains('\n') || t.len() > 4096 {
        return None;
    }
    let cleaned = crate::model::clean_path(t);
    if !cleaned.starts_with('/') && !cleaned.starts_with("~/") {
        return None;
    }
    let decoded = expand(&cleaned);
    decoded.is_file().then_some(decoded)
}

/// If every non-empty line (1..=32) resolves to an existing file path, return all of them.
pub(super) fn pasted_paths(text: &str) -> Vec<PathBuf> {
    let lines: Vec<&str> = text.lines().map(str::trim).filter(|l| !l.is_empty()).collect();
    if lines.is_empty() || lines.len() > 32 {
        return Vec::new();
    }
    lines.into_iter().map(pasted_path).collect::<Option<Vec<_>>>().unwrap_or_default()
}

pub(super) fn format_paths(paths: &[PathBuf]) -> String {
    paths
        .iter()
        .map(|p| {
            let s = p.display().to_string();
            if s.chars().any(char::is_whitespace) {
                format!("'{}'", s.replace('\'', "'\\''"))
            } else {
                s
            }
        })
        .collect::<Vec<_>>()
        .join(" ")
}

pub(super) fn text_between(rows: &view::Rows, (r0, c0): (usize, usize), (r1, c1): (usize, usize)) -> String {
    use unicode_width::UnicodeWidthChar;
    let mut out = String::new();
    let mut first = true;
    for r in r0..=r1 {
        let Some(row) = rows.row(r) else { break };
        if row.skip == markdown::DRAWN {
            continue;
        }
        let from = if r == r0 { c0 } else { 0 }.max(row.skip as usize);
        let to = if r == r1 { c1 } else { usize::MAX };
        if !first && !row.soft {
            out.truncate(out.trim_end_matches(' ').len());
            out.push('\n');
        }
        first = false;
        let mut at = 0;
        out.extend(row.line.spans.iter().flat_map(|s| s.content.chars()).filter(|c| {
            let here = at;
            at += c.width().unwrap_or(0);
            here >= from && here <= to
        }));
    }
    out.trim_end().to_string()
}

pub(super) fn url_in_text(s: &str) -> Option<String> {
    let start = s.find("https://").or_else(|| s.find("http://"))?;
    let tail = &s[start..];
    let raw = tail.split(|c: char| c.is_whitespace() || "\"'<>".contains(c)).next()?;
    let trimmed = raw.trim_end_matches(|c: char| ".,;:!?)]".contains(c));
    (trimmed.starts_with("http://") || trimmed.starts_with("https://")).then(|| trimmed.to_string())
}

/// The word, path or address under the mouse.
pub(super) fn word_at(rows: &view::Rows, (row, column): (usize, usize)) -> Option<Range> {
    use unicode_width::UnicodeWidthChar;
    let r = rows.row(row).filter(|r| r.skip != markdown::DRAWN)?;
    let mut at = 0;
    let cells: Vec<(usize, char)> = r.line.spans.iter().flat_map(|s| s.content.chars()).map(|c| { let here = at; at += c.width().unwrap_or(0); (here, c) }).collect();
    let hit = cells.iter().rposition(|c| c.0 <= column)?;
    let inside = |i: usize| cells[i].0 >= r.skip as usize && (cells[i].1.is_alphanumeric() || "_-./~:@".contains(cells[i].1));
    if column >= at || !inside(hit) {
        return None;
    }
    let from = (0..=hit).rev().take_while(|i| inside(*i)).last()?;
    let to = (hit..cells.len()).take_while(|i| inside(*i)).last()?;
    Some(((row, cells[from].0), (row, cells[to].0)))
}

/// The whole line at a row, including the rows it was wrapped onto.
pub(super) fn line_at(rows: &view::Rows, row: usize) -> Range {
    let soft = |r: usize| rows.row(r).is_some_and(|r| r.soft);
    let from = (0..=row).rev().find(|r| !soft(*r)).unwrap_or(row);
    let to = (row + 1..rows.total).take_while(|r| soft(*r)).last().unwrap_or(row);
    ((from, 0), (to, rows.row(to).map_or(0, |r| r.line.width())))
}

pub(super) fn files_below(root: &Path, limit: usize) -> Vec<String> {
    let mut out = Vec::new();
    let mut queue = std::collections::VecDeque::from([root.to_path_buf()]);
    while let Some(dir) = queue.pop_front() {
        for e in std::fs::read_dir(&dir).into_iter().flatten().flatten() {
            let name = e.file_name().to_string_lossy().into_owned();
            let Ok(kind) = e.file_type() else { continue };
            if name.starts_with('.') || ["node_modules", "target", "__pycache__"].contains(&name.as_str()) {
                continue;
            }
            if kind.is_dir() {
                queue.push_back(e.path());
            } else if out.len() < limit {
                out.push(e.path().strip_prefix(root).unwrap_or(&e.path()).display().to_string());
            } else {
                return out;
            }
        }
    }
    out
}

/// User and assistant messages as an indented list. Only forks add a level.
pub(super) fn tree_items(all: &[Message], current: &HashSet<String>) -> Vec<Item> {
    let mut children: HashMap<Option<&str>, Vec<&Message>> = HashMap::new();
    for m in all {
        children.entry(m.parent.as_deref()).or_default().push(m);
    }
    let mut out = Vec::new();
    let mut stack: Vec<(&Message, usize)> = children.get(&None).into_iter().flatten().rev().map(|m| (*m, 0)).collect();
    while let Some((m, depth)) = stack.pop() {
        if m.role != Role::Tool {
            let text = m.text().lines().next().unwrap_or("").to_string();
            let text = if text.is_empty() { "(tool calls)".into() } else { text };
            let mark = if current.contains(&m.id) { "●" } else { "○" };
            let who = if m.role == Role::User { "you" } else { "lostra" };
            out.push(Item { label: format!("{}{mark} {}", "  ".repeat(depth), view::clip_width(&text, 70)), detail: who.into(), value: m.id.clone() });
        }
        let next = children.get(&Some(m.id.as_str())).map_or(&[][..], Vec::as_slice);
        let deeper = depth + usize::from(next.len() > 1);
        stack.extend(next.iter().rev().map(|c| (*c, deeper)));
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::store::Part;
    use crate::tui::theme::{self, Theme};
    use std::rc::Rc;

    fn dusk() -> Theme {
        theme::load(&crate::config::test_paths(tempfile::tempdir().unwrap().path()), "lostra-dusk").unwrap()
    }

    #[test]
    fn pasted_paths_and_fuzzy_search() {
        let dir = tempfile::tempdir().unwrap();
        let file = dir.path().join("my file.png");
        std::fs::write(&file, "").unwrap();
        let raw = file.display().to_string();
        for text in [raw.clone(), format!("'{raw}'"), raw.replace(' ', "\\ "), format!("file://{}", raw.replace(' ', "%20"))] {
            assert_eq!(pasted_path(&text), Some(file.clone()), "{text}");
        }
        assert_eq!(pasted_path("/no/such/file"), None);
        assert_eq!(pasted_path("hello"), None);
        let file2 = dir.path().join("other's.txt");
        std::fs::write(&file2, "").unwrap();
        let both = format!("file://{}\n{}", raw.replace(' ', "%20"), file2.display());
        assert_eq!(pasted_paths(&both), vec![file.clone(), file2.clone()]);
        assert!(pasted_paths(&format!("{raw}\nhello")).is_empty());
        assert_eq!(
            format_paths(&[file.clone(), file2.clone()]),
            format!("'{}' {}", file.display(), file2.display())
        );
        let items: Vec<Item> = ["src/main.rs", "README.md"].map(|l| Item { label: l.into(), detail: String::new(), value: l.into() }).into();
        assert_eq!(fuzzy("mnrs", &items), [0]);
        assert_eq!(fuzzy("", &items), [0, 1]);
    }

    #[test]
    fn selected_text_is_what_was_written() {
        let text = "One paragraph that is long enough to wrap over more than one row.\n\n- an item that also has to wrap somewhere\n\n```sh\necho 'a long command that wraps too' --flag\n  indented\n```\n\nlast";
        let mut rows = view::Rows::default();
        rows.add(Rc::new(view::Block_ { doc: markdown::render(text, 24, &dusk(), false), message: None }));
        let all = text_between(&rows, (0, 0), (rows.total - 1, 500));
        for want in ["One paragraph that is long enough to wrap over more than one row.", "an item that also has to wrap somewhere", "echo 'a long command that wraps too' --flag\n  indented"] {
            assert!(all.contains(want), "{want:?} missing in {all:?}");
        }
        assert!(!all.contains(['│', '╭', '╰']) && all.ends_with("\n\nlast"), "{all:?}");

        assert_eq!(word_at(&rows, (0, 5)).map(|(a, b)| text_between(&rows, a, b)).as_deref(), Some("paragraph"));
        assert_eq!(word_at(&rows, (0, 3)), None, "between words");
        let (from, to) = line_at(&rows, 1);
        assert_eq!(text_between(&rows, from, to), "One paragraph that is long enough to wrap over more than one row.");
    }

    #[test]
    fn tree_indents_only_at_forks() {
        let m = |p: Option<&Message>, role, t: &str| Message::new("s", p.map(|m| m.id.clone()), role, vec![Part::Text { text: t.into() }]);
        let q = m(None, Role::User, "q");
        let a = m(Some(&q), Role::Assistant, "a");
        let b = m(Some(&q), Role::Assistant, "b");
        let q2 = m(Some(&a), Role::User, "q2");
        let labels: Vec<String> = tree_items(&[q, a, b, q2], &HashSet::new()).into_iter().map(|i| i.label).collect();
        assert_eq!(labels, ["○ q", "  ○ a", "  ○ q2", "  ○ b"]);
        assert_eq!(url_in_text("see (https://example.com/a?b=1)."), Some("https://example.com/a?b=1".into()));
        assert_eq!(url_in_text("no link here"), None);
    }
}
