package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// syntaxCheck parses a file just written with the language's own checker
// when one is installed (node --check, python ast, gofmt -e, bash -n, or
// built-in JSON/YAML parsing). A model learns about a broken file in the
// same step instead of when something runs it much later. It returns "" for
// file types it does not know.
func syntaxCheck(ctx context.Context, path string) string {
	name := strings.ToLower(filepath.Base(path))
	ext := filepath.Ext(name)
	var argv []string
	switch ext {
	case ".js", ".mjs", ".cjs":
		argv = []string{"node", "--check", path}
	case ".py":
		argv = []string{"python3", "-c", "import ast,sys; ast.parse(open(sys.argv[1],'rb').read(), sys.argv[1])", path}
	case ".go":
		argv = []string{"gofmt", "-e", "-l", path}
	case ".sh", ".bash":
		argv = []string{"bash", "-n", path}
	case ".json":
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		var v any
		if err := json.Unmarshal(data, &v); err != nil {
			if se, ok := err.(*json.SyntaxError); ok {
				line := 1 + bytes.Count(data[:min(int(se.Offset), len(data))], []byte("\n"))
				return fmt.Sprintf("syntax error (json): line %d: %v", line, err)
			}
			return "syntax error (json): " + err.Error()
		}
		return "syntax ok (json)"
	case ".yaml", ".yml":
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		var v any
		if err := yaml.Unmarshal(data, &v); err != nil {
			return "syntax error (yaml): " + err.Error()
		}
		return "syntax ok (yaml)"
	default:
		return ""
	}
	if _, err := exec.LookPath(argv[0]); err != nil {
		return ""
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, argv[0], argv[1:]...)
	cmd.Dir = filepath.Dir(path)
	out, err := cmd.CombinedOutput()
	label := strings.Join(argv[:min(2, len(argv))], " ")
	if argv[0] == "python3" {
		label = "python ast.parse"
	}
	if cctx.Err() != nil {
		return ""
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 1500 {
			msg = msg[:1500] + "…"
		}
		return fmt.Sprintf("syntax error (%s) — fix it before moving on:\n%s", label, msg)
	}
	return "syntax ok (" + label + ")"
}

var reCheckable = regexp.MustCompile(`[\w./~+-]+\.(?:js|mjs|cjs|py|go|json|sh|bash|ya?ml)\b`)

// checkTouched runs syntaxCheck on files a bash command names and changed
// (heredocs, sed -i, generators), so writing through the shell gets the
// same feedback as write and edit.
func checkTouched(ctx context.Context, env *Env, command string, since time.Time) string {
	var out []string
	seen := map[string]bool{}
	for _, m := range reCheckable.FindAllString(command, -1) {
		abs, rel, err := env.Resolve(m)
		if err != nil || seen[abs] {
			continue
		}
		seen[abs] = true
		st, err := os.Stat(abs)
		if err != nil || !st.Mode().IsRegular() || st.ModTime().Before(since) {
			continue
		}
		if chk := syntaxCheck(ctx, abs); chk != "" {
			out = append(out, rel+": "+chk)
		}
		if len(out) == 3 {
			break
		}
	}
	return strings.Join(out, "\n")
}
