package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const maxGlobResults = 500

var skipDirs = map[string]bool{".git": true, "node_modules": true, ".lostra": true, "vendor": true, "__pycache__": true, ".venv": true}

// Glob lists files matching a pattern.
type Glob struct{}

func (Glob) Name() string   { return "glob" }
func (Glob) ReadOnly() bool { return true }
func (Glob) Description() string {
	return "Find files by glob (`**` crosses directories, e.g. `**/*.go`, `internal/**/test*`). Respects .gitignore. " +
		"Results sorted by modification time, newest first."
}
func (Glob) Schema() json.RawMessage {
	return schema(`"pattern":{"type":"string"},"path":{"type":"string","description":"directory to search (default workspace)"}`, "pattern")
}

func (Glob) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	root := env.Workspace
	if a.Path != "" {
		var err error
		if root, _, err = env.Resolve(a.Path); err != nil {
			return Errorf("%v", err), nil
		}
	}
	re, err := globToRegexp(a.Pattern)
	if err != nil {
		return Errorf("bad pattern: %v", err), nil
	}
	files, err := listFiles(ctx, root)
	if err != nil {
		return Errorf("%v", err), nil
	}
	type hit struct {
		path string
		mod  int64
	}
	var hits []hit
	for _, f := range files {
		if re.MatchString(f) || (!strings.Contains(a.Pattern, "/") && re.MatchString(filepath.Base(f))) {
			var mod int64
			if st, err := os.Stat(filepath.Join(root, f)); err == nil {
				mod = st.ModTime().UnixNano()
			}
			hits = append(hits, hit{f, mod})
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].mod > hits[j].mod })
	var b strings.Builder
	for i, h := range hits {
		if i == maxGlobResults {
			fmt.Fprintf(&b, "… %d more (narrow the pattern)\n", len(hits)-maxGlobResults)
			break
		}
		p := h.path
		if root != env.Workspace {
			if r, err := filepath.Rel(env.Workspace, filepath.Join(root, p)); err == nil && !strings.HasPrefix(r, "..") {
				p = r
			}
		}
		b.WriteString(p + "\n")
	}
	if len(hits) == 0 {
		return Result{Output: "no files match " + a.Pattern}, nil
	}
	return Result{Output: b.String(), Meta: map[string]any{"count": len(hits)}}, nil
}

// listFiles returns root-relative files, using `rg --files` (gitignore-aware) when available.
func listFiles(ctx context.Context, root string) ([]string, error) {
	if rg, err := exec.LookPath("rg"); err == nil {
		cmd := exec.CommandContext(ctx, rg, "--files", "--hidden", "--glob", "!.git/")
		cmd.Dir = root
		out, err := cmd.Output()
		if err == nil || len(out) > 0 {
			var files []string
			sc := bufio.NewScanner(bytes.NewReader(out))
			for sc.Scan() {
				files = append(files, strings.TrimPrefix(sc.Text(), "./"))
			}
			return files, nil
		}
	}
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if p != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		files = append(files, rel)
		return nil
	})
	return files, err
}

func globToRegexp(p string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '*' && i+1 < len(p) && p[i+1] == '*':
			i++
			if i+1 < len(p) && p[i+1] == '/' {
				i++
				b.WriteString("(?:.*/)?")
			} else {
				b.WriteString(".*")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '{':
			end := strings.IndexByte(p[i:], '}')
			if end < 0 {
				b.WriteString(regexp.QuoteMeta("{"))
				continue
			}
			alts := strings.Split(p[i+1:i+end], ",")
			for k := range alts {
				alts[k] = regexp.QuoteMeta(alts[k])
			}
			b.WriteString("(?:" + strings.Join(alts, "|") + ")")
			i += end
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// Grep searches file contents.
type Grep struct{}

func (Grep) Name() string   { return "grep" }
func (Grep) ReadOnly() bool { return true }
func (Grep) Description() string {
	return "Search file contents with a regular expression (ripgrep syntax). Returns `path:line: text` matches. " +
		"Use `glob` to filter files (e.g. `*.go`), `context` for surrounding lines, `ignore_case` for case-insensitive."
}
func (Grep) Schema() json.RawMessage {
	return schema(`"pattern":{"type":"string"},"path":{"type":"string"},"glob":{"type":"string"},`+
		`"context":{"type":"integer"},"ignore_case":{"type":"boolean"},"max_results":{"type":"integer"}`, "pattern")
}

func (Grep) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		Glob       string `json:"glob"`
		Context    int    `json:"context"`
		IgnoreCase bool   `json:"ignore_case"`
		MaxResults int    `json:"max_results"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	if a.Pattern == "" {
		return Errorf("pattern is required"), nil
	}
	target := "."
	if a.Path != "" {
		abs, _, err := env.Resolve(a.Path)
		if err != nil {
			return Errorf("%v", err), nil
		}
		target = abs
	}
	if a.MaxResults <= 0 || a.MaxResults > 1000 {
		a.MaxResults = 200
	}
	if rg, err := exec.LookPath("rg"); err == nil {
		argv := []string{"--line-number", "--no-heading", "--color=never", "--max-columns=300",
			"--max-columns-preview", "--hidden", "--glob", "!.git/"}
		if a.IgnoreCase {
			argv = append(argv, "-i")
		}
		if a.Context > 0 {
			argv = append(argv, fmt.Sprintf("-C%d", min(a.Context, 10)))
		}
		if a.Glob != "" {
			argv = append(argv, "--glob", a.Glob)
		}
		argv = append(argv, "-e", a.Pattern, "--", target)
		cmd := exec.CommandContext(ctx, rg, argv...)
		cmd.Dir = env.Workspace
		out, err := cmd.Output()
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return Result{Output: "no matches"}, nil
		} else if err != nil && len(out) == 0 {
			msg := err.Error()
			if ee, ok := err.(*exec.ExitError); ok {
				msg = strings.TrimSpace(string(ee.Stderr))
			}
			return Errorf("rg: %s", msg), nil
		}
		lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
		total := len(lines)
		if total > a.MaxResults {
			lines = append(lines[:a.MaxResults], fmt.Sprintf("… %d more lines (narrow the search)", total-a.MaxResults))
		}
		return Result{Output: env.Limit(strings.Join(lines, "\n")), Meta: map[string]any{"count": total}}, nil
	}
	return grepFallback(ctx, env, a.Pattern, target, a.Glob, a.IgnoreCase, a.MaxResults)
}

func grepFallback(ctx context.Context, env *Env, pattern, target, glob string, icase bool, max int) (Result, error) {
	if icase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return Errorf("bad pattern: %v", err), nil
	}
	root := target
	if root == "." {
		root = env.Workspace
	}
	var gre *regexp.Regexp
	if glob != "" {
		gre, _ = globToRegexp(glob)
	}
	files, err := listFiles(ctx, root)
	if err != nil {
		return Errorf("%v", err), nil
	}
	var b strings.Builder
	n := 0
	for _, f := range files {
		if gre != nil && !gre.MatchString(filepath.Base(f)) && !gre.MatchString(f) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, f))
		if err != nil || bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0 {
			continue
		}
		for i, line := range strings.Split(string(data), "\n") {
			if re.MatchString(line) {
				n++
				if n <= max {
					fmt.Fprintf(&b, "%s:%d:%s\n", f, i+1, line)
				}
			}
		}
	}
	if n == 0 {
		return Result{Output: "no matches"}, nil
	}
	if n > max {
		fmt.Fprintf(&b, "… %d more matches\n", n-max)
	}
	return Result{Output: env.Limit(b.String())}, nil
}
