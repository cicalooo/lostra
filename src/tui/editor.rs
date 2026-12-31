//! The multi-line input box.
use unicode_segmentation::UnicodeSegmentation;
use unicode_width::UnicodeWidthStr;

const MAX_HISTORY: usize = 200;

#[derive(Default, Clone)]
pub struct History {
    entries: Vec<String>,
    index: Option<usize>,
    draft: String,
}

impl History {
    pub fn push(&mut self, text: &str) {
        let trimmed = text.trim();
        self.index = None;
        self.draft.clear();
        if trimmed.is_empty() || self.entries.last().is_some_and(|last| last == text) {
            return;
        }
        if self.entries.len() >= MAX_HISTORY {
            self.entries.remove(0);
        }
        self.entries.push(text.to_string());
    }

    pub fn up(&mut self, current: &str) -> Option<&str> {
        if self.entries.is_empty() {
            return None;
        }
        let next = match self.index {
            None => {
                self.draft = current.to_string();
                self.entries.len() - 1
            }
            Some(0) => return None,
            Some(i) => i - 1,
        };
        self.index = Some(next);
        Some(&self.entries[next])
    }

    pub fn down(&mut self) -> Option<String> {
        let i = self.index?;
        if i + 1 < self.entries.len() {
            self.index = Some(i + 1);
            Some(self.entries[i + 1].clone())
        } else {
            self.index = None;
            Some(std::mem::take(&mut self.draft))
        }
    }

    pub fn cancel(&mut self) -> Option<String> {
        self.index?;
        self.index = None;
        Some(std::mem::take(&mut self.draft))
    }

    pub fn reset(&mut self) {
        self.index = None;
        self.draft.clear();
    }

    pub fn clear(&mut self) {
        self.entries.clear();
        self.index = None;
        self.draft.clear();
    }

    pub fn is_browsing(&self) -> bool {
        self.index.is_some()
    }

    pub fn position(&self) -> Option<(usize, usize)> {
        self.index.map(|i| (i + 1, self.entries.len()))
    }
}

#[derive(Default, Clone)]
pub struct Editor {
    pub text: String,
    pub cursor: usize,
    pub anchor: Option<usize>,
}

impl Editor {
    pub fn set(&mut self, text: String) {
        self.cursor = text.len();
        self.text = text;
        self.anchor = None;
    }
    pub fn take(&mut self) -> String {
        self.cursor = 0;
        self.anchor = None;
        std::mem::take(&mut self.text)
    }
    pub fn selection(&self) -> Option<(usize, usize)> {
        let a = self.anchor?;
        (a != self.cursor).then(|| (a.min(self.cursor), a.max(self.cursor)))
    }
    pub fn selected(&self) -> Option<&str> {
        self.selection().map(|(a, b)| &self.text[a..b])
    }
    pub fn clear_selection(&mut self) {
        self.anchor = None;
    }
    fn delete_selection(&mut self) -> bool {
        let Some((a, b)) = self.selection() else {
            return false;
        };
        self.cut(a, b);
        true
    }
    fn step(&mut self, to: usize, select: bool) {
        if select {
            self.anchor.get_or_insert(self.cursor);
        } else {
            self.anchor = None;
        }
        self.cursor = to;
    }
    pub fn insert(&mut self, s: &str) {
        self.delete_selection();
        let clean = s.replace("\r\n", "\n").replace('\r', "\n");
        self.text.insert_str(self.cursor, &clean);
        self.cursor += clean.len();
    }
    fn before(&self) -> usize {
        self.text[..self.cursor]
            .graphemes(true)
            .next_back()
            .map_or(self.cursor, |g| self.cursor - g.len())
    }
    fn after(&self) -> usize {
        self.text[self.cursor..]
            .graphemes(true)
            .next()
            .map_or(self.cursor, |g| self.cursor + g.len())
    }
    fn word_before(&self) -> usize {
        self.text[..self.cursor]
            .unicode_word_indices()
            .next_back()
            .map_or(0, |w| w.0)
    }
    fn word_after(&self) -> usize {
        self.text[self.cursor..]
            .unicode_word_indices()
            .next()
            .map_or(self.text.len(), |w| self.cursor + w.0 + w.1.len())
    }
    pub fn left(&mut self, select: bool) {
        if !select && let Some((a, _)) = self.selection() {
            return self.step(a, false);
        }
        self.step(self.before(), select);
    }
    pub fn right(&mut self, select: bool) {
        if !select && let Some((_, b)) = self.selection() {
            return self.step(b, false);
        }
        self.step(self.after(), select);
    }
    pub fn word_left(&mut self, select: bool) {
        self.step(self.word_before(), select);
    }
    pub fn word_right(&mut self, select: bool) {
        self.step(self.word_after(), select);
    }
    pub fn home(&mut self, select: bool) {
        self.step(
            self.text[..self.cursor].rfind('\n').map_or(0, |i| i + 1),
            select,
        );
    }
    pub fn end(&mut self, select: bool) {
        self.step(
            self.text[self.cursor..]
                .find('\n')
                .map_or(self.text.len(), |i| self.cursor + i),
            select,
        );
    }
    pub fn backspace(&mut self) {
        if self.delete_selection() {
            return;
        }
        let from = self.before();
        self.cut(from, self.cursor);
    }
    pub fn delete(&mut self) {
        if self.delete_selection() {
            return;
        }
        let to = self.after();
        self.cut(self.cursor, to);
    }
    pub fn delete_word(&mut self) {
        if self.delete_selection() {
            return;
        }
        let from = self.word_before();
        self.cut(from, self.cursor);
    }
    pub fn delete_word_forward(&mut self) {
        if self.delete_selection() {
            return;
        }
        let to = self.word_after();
        self.cut(self.cursor, to);
    }
    pub fn delete_to_start(&mut self) {
        if self.delete_selection() {
            return;
        }
        let end = self.cursor;
        self.home(false);
        self.cut(self.cursor, end);
    }
    fn cut(&mut self, from: usize, to: usize) {
        self.text.replace_range(from..to, "");
        self.cursor = from;
        self.anchor = None;
    }

    /// Byte ranges of the lines as shown at this width. Breaks after a space if there is one; spaces hang over the edge.
    pub fn lines(&self, width: usize) -> Vec<(usize, usize)> {
        let mut out = Vec::new();
        let mut start = 0;
        for line in self.text.split('\n') {
            let (mut from, mut used) = (start, 0);
            let mut word = start;
            for (i, g) in line.grapheme_indices(true) {
                let w = if g == "\t" { 1 } else { g.width() };
                if used + w > width.max(2) && g != " " {
                    let cut = if word > from { word } else { start + i };
                    out.push((from, cut));
                    (from, used) = (cut, self.display_width(&self.text[cut..start + i]));
                }
                used += w;
                if g == " " {
                    word = start + i + 1;
                }
            }
            out.push((from, start + line.len()));
            start += line.len() + 1;
        }
        out
    }

    fn display_width(&self, s: &str) -> usize {
        s.graphemes(true)
            .map(|g| if g == "\t" { 1 } else { g.width() })
            .sum()
    }

    /// Cursor position as (column, line) at this width.
    pub fn position(&self, width: usize) -> (usize, usize) {
        let lines = self.lines(width);
        let row = lines.iter().rposition(|l| l.0 <= self.cursor).unwrap_or(0);
        (
            self.display_width(&self.text[lines[row].0..self.cursor]),
            row,
        )
    }

    fn offset_in(&self, from: usize, to: usize, column: usize) -> usize {
        let mut used = 0;
        for (i, g) in self.text[from..to].grapheme_indices(true) {
            let w = if g == "\t" { 1 } else { g.width() };
            if used + w > column {
                return from + i;
            }
            used += w;
        }
        to
    }

    pub fn offset_at(&self, width: usize, row: usize, column: usize) -> usize {
        let lines = self.lines(width);
        let &(from, to) = &lines[row.min(lines.len().saturating_sub(1))];
        self.offset_in(from, to, column)
    }

    pub fn word_range(&self, at: usize) -> Option<(usize, usize)> {
        let inside = |c: char| c.is_alphanumeric() || "_-./~:@".contains(c);
        let ch = self.text[at..].chars().next().filter(|c| inside(*c))?;
        let start = self.text[..at]
            .char_indices()
            .rev()
            .take_while(|(_, c)| inside(*c))
            .last()
            .map_or(at, |(i, _)| i);
        let after = at + ch.len_utf8();
        let end = self.text[after..]
            .char_indices()
            .take_while(|(_, c)| inside(*c))
            .last()
            .map_or(after, |(i, c)| after + i + c.len_utf8());
        Some((start, end))
    }

    pub fn line_range(&self, at: usize) -> (usize, usize) {
        let start = self.text[..at].rfind('\n').map_or(0, |i| i + 1);
        let end = self.text[at..]
            .find('\n')
            .map_or(self.text.len(), |i| at + i);
        (start, end)
    }

    /// Move up or down one shown line. False when there is none, so the caller can do something else.
    pub fn vertical(&mut self, width: usize, down: bool, select: bool) -> bool {
        let lines = self.lines(width);
        let (column, row) = self.position(width);
        let Some(&(from, to)) = (if down {
            lines.get(row + 1)
        } else {
            row.checked_sub(1).and_then(|r| lines.get(r))
        }) else {
            return false;
        };
        let mut target = self.offset_in(from, to, column);
        // On a soft-wrapped line, `to == lines[row].0` maps back to the start of `row` in `position()`.
        if !down
            && target == lines[row].0
            && from < target
            && let Some((prev_i, _)) = self.text[from..target].grapheme_indices(true).next_back()
        {
            target = from + prev_i;
        }
        self.step(target, select);
        true
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn edits_respect_graphemes_and_wrapping() {
        let mut e = Editor::default();
        e.insert("héllo 👩‍👩‍👧 wörld");
        e.delete_word();
        e.backspace();
        e.backspace();
        assert_eq!(e.text, "héllo ");
        e.set("abcdef\nxy".into());
        assert_eq!(e.lines(4), [(0, 4), (4, 6), (7, 9)]);
        assert_eq!(e.position(4), (2, 2));
        assert!(e.vertical(4, false, false) && e.position(4) == (2, 1));
        assert!(e.vertical(4, false, false) && e.vertical(4, true, false));
        e.cursor = 0;
        assert!(!e.vertical(4, false, false));
        e.insert("a\r\nb");
        assert!(e.text.starts_with("a\nb"));
        let mut e = Editor::default();
        e.set("some words here and averyverylongword".into());
        let shown: Vec<&str> = e
            .lines(10)
            .into_iter()
            .map(|(a, b)| &e.text[a..b])
            .collect();
        assert_eq!(shown, ["some words ", "here and ", "averyveryl", "ongword"]);
    }

    #[test]
    fn selection_and_hit_testing() {
        let mut e = Editor::default();
        e.set("héllo world\nsecond line".into());
        e.home(false);
        e.word_right(true);
        assert_eq!(e.selected(), Some("second"));
        e.right(false);
        assert_eq!(
            (e.selection(), e.cursor),
            (None, "héllo world\nsecond".len())
        );
        e.word_left(true);
        assert_eq!(e.selected(), Some("second"));
        e.insert("2nd");
        assert_eq!(e.text, "héllo world\n2nd line");
        e.home(false);
        e.end(true);
        e.backspace();
        assert_eq!(e.text, "héllo world\n");

        e.set("héllo world\nfoo/bar baz".into());
        assert_eq!(
            e.word_range(e.offset_at(20, 0, 1))
                .map(|(a, b)| &e.text[a..b]),
            Some("héllo")
        );
        assert_eq!(e.word_range(e.offset_at(20, 0, 5)), None);
        let p = e.offset_at(20, 1, 2);
        assert_eq!(e.word_range(p).map(|(a, b)| &e.text[a..b]), Some("foo/bar"));
        let (a, b) = e.line_range(p);
        assert_eq!(&e.text[a..b], "foo/bar baz");
        e.set("abcdef\nxy".into());
        assert_eq!(e.offset_at(4, 2, 1), 8);
    }

    #[test]
    fn history_cycles_deduplicates_restores_draft_and_caps() {
        let mut h = History::default();
        assert_eq!(h.up("draft"), None);
        assert_eq!(h.down(), None);
        assert_eq!(h.cancel(), None);

        h.push("   ");
        h.push("first");
        h.push("first");
        h.push("second");
        assert!(!h.is_browsing());
        assert_eq!(h.position(), None);

        assert_eq!(h.up("wip"), Some("second"));
        assert_eq!(h.position(), Some((2, 2)));
        assert_eq!(h.up("second"), Some("first"));
        assert_eq!(h.position(), Some((1, 2)));
        assert_eq!(h.up("first"), None);
        assert!(h.is_browsing());

        assert_eq!(h.down(), Some("second".into()));
        assert_eq!(h.down(), Some("wip".into()));
        assert!(!h.is_browsing());
        assert_eq!(h.down(), None);

        assert_eq!(h.up("keep me"), Some("second"));
        assert_eq!(h.cancel(), Some("keep me".into()));
        assert!(!h.is_browsing());

        assert_eq!(h.up("temp"), Some("second"));
        h.reset();
        assert!(!h.is_browsing());
        assert_eq!(h.up("again"), Some("second"));
        h.clear();
        assert_eq!(h.up("after clear"), None);

        for i in 0..(MAX_HISTORY + 5) {
            h.push(&format!("entry {i}"));
        }
        assert_eq!(
            h.up(""),
            Some(format!("entry {}", MAX_HISTORY + 4).as_str())
        );
        assert_eq!(h.position(), Some((MAX_HISTORY, MAX_HISTORY)));
    }

    #[test]
    fn vertical_up_escapes_soft_wrapped_row() {
        let mut ed = Editor::default();
        ed.set("abcd efghijklm".into());
        assert_eq!(ed.lines(10).len(), 2);
        ed.cursor = ed.text.len();
        assert!(ed.vertical(10, false, false));
        assert_eq!(
            ed.position(10).1,
            0,
            "up arrow must land on row 0, not stay on row 1"
        );
    }

    #[test]
    fn delete_word_backward_and_forward() {
        let mut e = Editor::default();
        e.set("héllo  wörld foo".into());
        e.cursor = "héllo  ".len();
        e.delete_word_forward();
        assert_eq!(e.text, "héllo   foo");
        e.delete_word_forward();
        assert_eq!(e.text, "héllo  ");
        e.delete_word_forward(); // at end
        assert_eq!(e.text, "héllo  ");
        e.delete_word();
        assert_eq!(e.text, "");
        e.delete_word(); // at start
        assert_eq!(e.text, "");
        e.set("alpha beta gamma".into());
        e.anchor = Some(6);
        e.cursor = 10;
        e.delete_word_forward();
        assert_eq!(e.text, "alpha  gamma");
        assert_eq!(e.cursor, 6);
    }
}
