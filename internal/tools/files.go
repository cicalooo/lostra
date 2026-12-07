package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"lostra/internal/gate"
	"lostra/internal/hashline"
	"lostra/internal/history"
)

const maxReadLines = 2000

// Read shows a file with hash anchors.
type Read struct{}

func (Read) Name() string   { return "read" }
func (Read) ReadOnly() bool { return true }
func (Read) Description() string {
	return "Read a text file. Each line is shown as `N:hhh| text`; pass `N:hhh` anchors to `edit`. " +
		"Use offset/limit for large files (max 2000 lines per call). Reading a directory lists it."
}
func (Read) Schema() json.RawMessage {
	return schema(`"path":{"type":"string","description":"file path, relative to the workspace or absolute"},`+
		`"offset":{"type":"integer","description":"first line (1-based)"},`+
		`"limit":{"type":"integer","description":"number of lines"}`, "path")
}

func (Read) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	abs, rel, err := env.Resolve(a.Path)
	if err != nil {
		return Errorf("%v", err), nil
	}
	if ans, err := env.Gate.Check(ctx, gate.Request{Tool: "read", Target: rel, ReadOnly: true, Summary: "read " + rel}); err != nil {
		return Result{}, err
	} else if !ans.Allow {
		return Result{Output: deniedText(ans), IsError: true}, nil
	}
	st, err := os.Stat(abs)
	if err != nil {
		return Errorf("%v", err), nil
	}
	if st.IsDir() {
		ents, err := os.ReadDir(abs)
		if err != nil {
			return Errorf("%v", err), nil
		}
		var b strings.Builder
		for _, e := range ents {
			name := e.Name()
			if e.IsDir() {
				name += "/"
			}
			b.WriteString(name + "\n")
		}
		return Result{Output: b.String(), Paths: []string{rel}}, nil
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return Errorf("%v", err), nil
	}
	if !utf8.Valid(data) || strings.ContainsRune(string(data[:min(len(data), 8000)]), 0) {
		return Errorf("%s is a binary file (%d bytes); use view_media for images/videos", rel, len(data)), nil
	}
	lines, _ := hashline.Split(string(data))
	if len(lines) == 0 {
		return Result{Output: fmt.Sprintf("(%s is empty)", rel), Paths: []string{rel}}, nil
	}
	from := max(1, a.Offset)
	limit := a.Limit
	if limit <= 0 || limit > maxReadLines {
		limit = maxReadLines
	}
	to := min(len(lines), from+limit-1)
	if from > len(lines) {
		return Errorf("offset %d past end (%d lines)", from, len(lines)), nil
	}
	out, shown := page(lines, from, to, env.OutputLimit)
	if shown < len(lines) {
		out += fmt.Sprintf("… showing lines %d-%d of %d (%d KiB file); next offset %d\n",
			from, shown, len(lines), (len(data)+1023)/1024, shown+1)
	}
	return Result{Output: out, Paths: []string{rel}, Meta: map[string]any{"lines": len(lines)}}, nil
}

// maxLineBytes clips a single long line (minified code, data) in read output.
const maxLineBytes = 2000

// page formats lines from..to with anchors, stopping before the output
// passes budget bytes (at least one line is always shown). It returns the
// text and the last line shown. A read is never cut in the middle: the model
// gets whole lines and the offset to continue from.
func page(lines []string, from, to, budget int) (string, int) {
	if budget <= 0 {
		budget = 1 << 30
	}
	width := len(strconv.Itoa(to))
	var b strings.Builder
	shown := from - 1
	for i := from; i <= to; i++ {
		text := lines[i-1]
		if len(text) > maxLineBytes {
			cut := maxLineBytes
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
			text = text[:cut] + fmt.Sprintf(" … [line clipped: %d bytes; replace it whole, don't copy this text]", len(lines[i-1]))
		}
		l := fmt.Sprintf("%*d:%s| %s\n", width, i, hashline.Hash(lines[i-1]), text)
		if i > from && b.Len()+len(l) > budget {
			break
		}
		b.WriteString(l)
		shown = i
	}
	return b.String(), shown
}

// Edit applies hash-anchored ops to a file.
type Edit struct{}

func (Edit) Name() string   { return "edit" }
func (Edit) ReadOnly() bool { return false }
func (Edit) Description() string {
	return "Edit a file. Either with line anchors from `read` (`N:hhh`) in ops: replace (start[,end]), delete (start[,end]), " +
		"insert_after (start; \"0\" = top of file), insert_before (start); all ops apply atomically, an anchor whose line moved " +
		"is followed when that is unambiguous, otherwise a stale anchor fails the edit and returns current lines. " +
		"Or with old_string/new_string: replace exact text that occurs once in the file (replace_all for every occurrence). " +
		"Do not include the `N:hhh| ` prefix in content or old_string."
}
func (Edit) Schema() json.RawMessage {
	return schema(`"path":{"type":"string"},"ops":{"type":"array","items":{"type":"object","properties":{`+
		`"op":{"type":"string","enum":["replace","delete","insert_after","insert_before"]},`+
		`"start":{"type":"string"},"end":{"type":"string"},"content":{"type":"string"}},"required":["op","start"]}},`+
		`"old_string":{"type":"string","description":"exact text to replace (instead of ops)"},`+
		`"new_string":{"type":"string"},"replace_all":{"type":"boolean"}`,
		"path")
}

func (Edit) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Path       string        `json:"path"`
		Ops        []hashline.Op `json:"ops"`
		OldString  *string       `json:"old_string"`
		NewString  string        `json:"new_string"`
		ReplaceAll bool          `json:"replace_all"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	if history.IsPlaceholder(a.NewString) {
		return placeholderError(), nil
	}
	for _, op := range a.Ops {
		if history.IsPlaceholder(op.Content) {
			return placeholderError(), nil
		}
	}
	if len(a.Ops) == 0 && a.OldString == nil {
		return Errorf("give ops (with anchors from read) or old_string/new_string"), nil
	}
	abs, rel, err := env.Resolve(a.Path)
	if err != nil {
		return Errorf("%v", err), nil
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return Errorf("%v (use write to create files)", err), nil
	}
	old, nl := hashline.Split(string(data))
	if a.OldString != nil {
		text, err := replaceText(string(data), old, *a.OldString, a.NewString, a.ReplaceAll)
		if err != nil {
			return Errorf("%v", err), nil
		}
		updated, unl := hashline.Split(text)
		return commit(ctx, env, "edit", abs, rel, old, updated, unl, true)
	}
	updated, moved, err := hashline.ApplyMoved(old, a.Ops)
	if err != nil {
		return Errorf("%v", err), nil
	}
	res, err := commit(ctx, env, "edit", abs, rel, old, updated, nl, true)
	if err == nil && !res.IsError && len(moved) > 0 {
		res.Output += "\nnote: anchors had moved since your read and were followed (" + strings.Join(moved, ", ") + "); use the fresh anchors above"
	}
	return res, err
}

// placeholderError answers a call that sent back one of pruning's
// placeholders (copied from its history) instead of real content.
func placeholderError() Result {
	return Errorf("that is a placeholder lostra put in your history where it pruned old content, not real content; " +
		"nothing was written. Send the actual text in full (re-read files first if you need their current state)")
}

// replaceText swaps old for repl in s: old must occur exactly once unless
// all is set. A miss explains itself with the lines that come closest.
func replaceText(s string, lines []string, old, repl string, all bool) (string, error) {
	if old == "" {
		return "", fmt.Errorf("old_string is empty: to add text use ops (insert_after) or write with append")
	}
	if old == repl {
		return "", fmt.Errorf("old_string and new_string are the same")
	}
	n := strings.Count(s, old)
	if n == 0 && strings.Contains(s, "\r\n") && !strings.Contains(old, "\r") {
		// a CRLF file edited with \n text
		old, repl = strings.ReplaceAll(old, "\n", "\r\n"), strings.ReplaceAll(repl, "\n", "\r\n")
		n = strings.Count(s, old)
	}
	switch {
	case n == 1 || (n > 1 && all):
		return strings.ReplaceAll(s, old, repl), nil
	case n > 1:
		return "", fmt.Errorf("old_string occurs %d times; include more surrounding lines to make it unique, or set replace_all", n)
	}
	// not found: point at where its first line is, if anywhere
	first := ""
	for _, l := range strings.Split(old, "\n") {
		if strings.TrimSpace(l) != "" {
			first = strings.TrimSpace(l)
			break
		}
	}
	var near []string
	for i, l := range lines {
		if first != "" && strings.TrimSpace(l) == first {
			near = append(near, fmt.Sprintf("%d:%s| %s", i+1, hashline.Hash(l), l))
			if len(near) == 3 {
				break
			}
		}
	}
	msg := "old_string not found in the file (it must match exactly, whitespace included); re-read the lines you mean to change"
	if len(near) > 0 {
		msg += "\nits first line is at:\n" + strings.Join(near, "\n")
	}
	return "", fmt.Errorf("%s", msg)
}

// Write creates or overwrites a file.
type Write struct{}

func (Write) Name() string   { return "write" }
func (Write) ReadOnly() bool { return false }
func (Write) Description() string {
	return "Create a file, or overwrite one entirely. With append, add content to the end instead (creating the file " +
		"if needed): build a large new file in parts that way, one section per call. Prefer `edit` for changes to existing files."
}
func (Write) Schema() json.RawMessage {
	return schema(`"path":{"type":"string"},"content":{"type":"string"},`+
		`"append":{"type":"boolean","description":"add content to the end of the file instead of replacing it"}`, "path", "content")
}

func (Write) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Path    string `json:"path"`
		Content string `json:"content"`
		Append  bool   `json:"append"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	if history.IsPlaceholder(a.Content) {
		return placeholderError(), nil
	}
	abs, rel, err := env.Resolve(a.Path)
	if err != nil {
		return Errorf("%v", err), nil
	}
	var old []string
	existed := false
	if data, err := os.ReadFile(abs); err == nil {
		old, _ = hashline.Split(string(data))
		existed = true
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Errorf("%v", err), nil
	}
	updated, nl := hashline.Split(a.Content)
	if a.Content != "" && !nl {
		nl = true // files end with a newline unless empty
	}
	if a.Append && existed {
		if len(updated) == 0 {
			return Errorf("append needs content"), nil
		}
		updated = append(old[:len(old):len(old)], updated...)
	}
	res, err := commit(ctx, env, "write", abs, rel, old, updated, nl, existed)
	if a.Append && err == nil && strings.Contains(res.Output, "\nsyntax error") {
		res.Output += "\n(expected only while more parts are still to come; the finished file must pass)"
	}
	return res, err
}

// commit asks the gate (with a reviewable diff) and writes accepted hunks.
func commit(ctx context.Context, env *Env, tool, abs, rel string, old, updated []string, nl, existed bool) (Result, error) {
	hunks := hashline.Diff(old, updated)
	if len(hunks) == 0 && existed {
		return Result{Output: "no changes", Paths: []string{rel}}, nil
	}
	diff := hashline.Unified(rel, hunks)
	var hunkTexts []string
	for _, h := range hunks {
		hunkTexts = append(hunkTexts, hashline.HunkText(h))
	}
	add, del := hashline.Stat(hunks)
	ans, err := env.Gate.Check(ctx, gate.Request{Tool: tool, Target: rel, Diff: diff, Hunks: hunkTexts,
		Summary: fmt.Sprintf("%s %s (+%d −%d)", tool, rel, add, del)})
	if err != nil {
		return Result{}, err
	}
	if !ans.Allow {
		return Result{Output: deniedText(ans), IsError: true, Diff: diff, Paths: []string{rel}}, nil
	}
	final := updated
	partial := false
	if ans.Hunks != nil && len(ans.Hunks) < len(hunks) {
		final = hashline.ApplyHunks(old, hunks, ans.Hunks)
		partial = true
		hunks = hashline.Diff(old, final)
		diff = hashline.Unified(rel, hunks)
		if len(hunks) == 0 {
			return Result{Output: "user rejected every hunk; file unchanged" + feedback(ans), IsError: true, Paths: []string{rel}}, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return Errorf("%v", err), nil
	}
	mode := fs.FileMode(0o644)
	if st, err := os.Stat(abs); err == nil {
		mode = st.Mode().Perm()
	}
	if err := writeAtomic(abs, []byte(hashline.Join(final, nl)), mode); err != nil {
		return Errorf("%v", err), nil
	}
	add, del = hashline.Stat(hunks)
	out := fmt.Sprintf("applied to %s (+%d −%d)", rel, add, del)
	if partial {
		out += "; the user accepted only some hunks — re-read the file before further edits" + feedback(ans)
	}
	echoed := false
	if !existed && !partial {
		// a new file's lines are what was just sent: no need to echo them
		out = fmt.Sprintf("created %s (%d lines)", rel, len(final))
	} else if len(hunks) > 0 && len(final) > 0 {
		// show the changed region with fresh anchors so the model can keep editing without re-reading
		first := hunks[0].NewStart
		last := hunks[len(hunks)-1].NewStart + len(hunks[len(hunks)-1].New)
		from, to := max(1, first-2), min(len(final), last+2)
		if to-from < 80 {
			out += "\n" + hashline.Format(final, from, to)
			echoed = true
		}
	}
	if !echoed && len(final) > 0 {
		// the end of the file with anchors: enough to insert before a
		// closing line or keep appending without a re-read
		out += fmt.Sprintf("\nfile now has %d lines; it ends:\n", len(final)) + hashline.Format(final, max(1, len(final)-2), len(final))
	}
	if !env.NoSyntaxCheck {
		if chk := syntaxCheck(ctx, abs); chk != "" {
			out += "\n" + chk
		}
	}
	if env.AfterEdit != nil {
		if diag := env.AfterEdit(ctx, abs); diag != "" {
			out += "\n" + diag
		}
	}
	return Result{Output: out, Diff: diff, Paths: []string{rel}}, nil
}

func writeAtomic(path string, data []byte, mode fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".lostra-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func deniedText(a gate.Answer) string {
	s := "the user denied this action"
	if a.ByRule != "" {
		s = "denied by permission rule " + a.ByRule
	}
	return s + feedback(a)
}

func feedback(a gate.Answer) string {
	if a.Feedback == "" {
		return ""
	}
	return "\nuser feedback: " + a.Feedback
}
