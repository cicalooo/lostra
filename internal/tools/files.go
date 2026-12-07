package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"lostra/internal/gate"
	"lostra/internal/hashline"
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
	out := hashline.Format(lines, from, to)
	if to < len(lines) {
		out += fmt.Sprintf("… %d more lines (next offset %d)\n", len(lines)-to, to+1)
	}
	return Result{Output: env.Limit(out), Paths: []string{rel}, Meta: map[string]any{"lines": len(lines)}}, nil
}

// Edit applies hash-anchored ops to a file.
type Edit struct{}

func (Edit) Name() string   { return "edit" }
func (Edit) ReadOnly() bool { return false }
func (Edit) Description() string {
	return "Edit a file with line anchors from `read` (`N:hhh`). Ops: replace (start[,end]), delete (start[,end]), " +
		"insert_after (start; \"0\" = top of file), insert_before (start). All ops apply atomically against the " +
		"file as last read; a stale anchor fails the whole edit and returns current lines. Do not include the " +
		"`N:hhh| ` prefix in content."
}
func (Edit) Schema() json.RawMessage {
	return schema(`"path":{"type":"string"},"ops":{"type":"array","items":{"type":"object","properties":{`+
		`"op":{"type":"string","enum":["replace","delete","insert_after","insert_before"]},`+
		`"start":{"type":"string"},"end":{"type":"string"},"content":{"type":"string"}},"required":["op","start"]}}`,
		"path", "ops")
}

func (Edit) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Path string        `json:"path"`
		Ops  []hashline.Op `json:"ops"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	if len(a.Ops) == 0 {
		return Errorf("no ops"), nil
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
	updated, err := hashline.Apply(old, a.Ops)
	if err != nil {
		return Errorf("%v", err), nil
	}
	return commit(ctx, env, "edit", abs, rel, old, updated, nl, true)
}

// Write creates or overwrites a file.
type Write struct{}

func (Write) Name() string   { return "write" }
func (Write) ReadOnly() bool { return false }
func (Write) Description() string {
	return "Create a file, or overwrite one entirely. Prefer `edit` for changes to existing files."
}
func (Write) Schema() json.RawMessage {
	return schema(`"path":{"type":"string"},"content":{"type":"string"}`, "path", "content")
}

func (Write) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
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
	res, err := commit(ctx, env, "write", abs, rel, old, updated, nl, existed)
	if err == nil && !res.IsError && !existed {
		res.Output = fmt.Sprintf("created %s (%d lines)", rel, len(updated))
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
	// show the changed region with fresh anchors so the model can keep editing without re-reading
	if len(hunks) > 0 && len(final) > 0 {
		first := hunks[0].NewStart
		last := hunks[len(hunks)-1].NewStart + len(hunks[len(hunks)-1].New)
		from, to := max(1, first-2), min(len(final), last+2)
		if to-from < 80 {
			out += "\n" + hashline.Format(final, from, to)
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
