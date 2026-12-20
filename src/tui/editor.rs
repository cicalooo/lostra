//! The multi-line input box.
use unicode_segmentation::UnicodeSegmentation;
use unicode_width::UnicodeWidthStr;

#[derive(Default, Clone)]
pub struct Editor {
    pub text: String,
    pub cursor: usize,
}

impl Editor {
    pub fn set(&mut self, text: String) {
        self.cursor = text.len();
        self.text = text;
    }
    pub fn take(&mut self) -> String {
        self.cursor = 0;
        std::mem::take(&mut self.text)
    }
    pub fn insert(&mut self, s: &str) {
        let clean = s.replace("\r\n", "\n").replace('\r', "\n");
        self.text.insert_str(self.cursor, &clean);
        self.cursor += clean.len();
    }
    fn before(&self) -> usize {
        self.text[..self.cursor].graphemes(true).next_back().map_or(self.cursor, |g| self.cursor - g.len())
    }
    fn after(&self) -> usize {
        self.text[self.cursor..].graphemes(true).next().map_or(self.cursor, |g| self.cursor + g.len())
    }
    fn word_before(&self) -> usize {
        self.text[..self.cursor].unicode_word_indices().next_back().map_or(0, |w| w.0)
    }
    fn word_after(&self) -> usize {
        self.text[self.cursor..].unicode_word_indices().next().map_or(self.text.len(), |w| self.cursor + w.0 + w.1.len())
    }
    pub fn left(&mut self) {
        self.cursor = self.before();
    }
    pub fn right(&mut self) {
        self.cursor = self.after();
    }
    pub fn word_left(&mut self) {
        self.cursor = self.word_before();
    }
    pub fn word_right(&mut self) {
        self.cursor = self.word_after();
    }
    pub fn home(&mut self) {
        self.cursor = self.text[..self.cursor].rfind('\n').map_or(0, |i| i + 1);
    }
    pub fn end(&mut self) {
        self.cursor = self.text[self.cursor..].find('\n').map_or(self.text.len(), |i| self.cursor + i);
    }
    pub fn backspace(&mut self) {
        let from = self.before();
        self.cut(from, self.cursor);
    }
    pub fn delete(&mut self) {
        let to = self.after();
        self.cut(self.cursor, to);
    }
    pub fn delete_word(&mut self) {
        let from = self.word_before();
        self.cut(from, self.cursor);
    }
    pub fn delete_to_start(&mut self) {
        let end = self.cursor;
        self.home();
        self.cut(self.cursor, end);
    }
    fn cut(&mut self, from: usize, to: usize) {
        self.text.replace_range(from..to, "");
        self.cursor = from;
    }

    /// Byte ranges of the lines as shown at this width. Breaks after a space if there is one; spaces hang over the edge.
    pub fn lines(&self, width: usize) -> Vec<(usize, usize)> {
        let mut out = Vec::new();
        let mut start = 0;
        for line in self.text.split('\n') {
            let (mut from, mut used) = (start, 0);
            let mut word = start;
            for (i, g) in line.grapheme_indices(true) {
                let w = g.width();
                if used + w > width.max(2) && g != " " {
                    let cut = if word > from { word } else { start + i };
                    out.push((from, cut));
                    (from, used) = (cut, self.text[cut..start + i].width());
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

    /// Cursor position as (column, line) at this width.
    pub fn position(&self, width: usize) -> (usize, usize) {
        let lines = self.lines(width);
        let row = lines.iter().rposition(|l| l.0 <= self.cursor).unwrap_or(0);
        (self.text[lines[row].0..self.cursor].width(), row)
    }

    /// Move up or down one shown line. False when there is none, so the caller can do something else.
    pub fn vertical(&mut self, width: usize, down: bool) -> bool {
        let lines = self.lines(width);
        let (column, row) = self.position(width);
        let Some(&(from, to)) = (if down { lines.get(row + 1) } else { row.checked_sub(1).and_then(|r| lines.get(r)) }) else {
            return false;
        };
        let mut used = 0;
        self.cursor = to;
        for (i, g) in self.text[from..to].grapheme_indices(true) {
            if used + g.width() > column {
                self.cursor = from + i;
                break;
            }
            used += g.width();
        }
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
        assert!(e.vertical(4, false) && e.position(4) == (2, 1));
        assert!(e.vertical(4, false) && e.vertical(4, true));
        e.cursor = 0;
        assert!(!e.vertical(4, false));
        e.insert("a\r\nb");
        assert!(e.text.starts_with("a\nb"));
        let mut e = Editor::default();
        e.set("some words here and averyverylongword".into());
        let shown: Vec<&str> = e.lines(10).into_iter().map(|(a, b)| &e.text[a..b]).collect();
        assert_eq!(shown, ["some words ", "here and ", "averyveryl", "ongword"]);
    }
}
