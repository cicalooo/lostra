package tools

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// readRequest is a bash command that only views a file, rewritten as read.
type readRequest struct {
	Path          string
	Offset, Limit int
	Tail          int // last N lines (resolved against the file length)
}

var (
	reSedRange = regexp.MustCompile(`^'?(\d+),(\d+)p'?$`)
	reSedLine  = regexp.MustCompile(`^'?(\d+)p'?$`)
)

// parseReadCommand recognises plain file viewing (cat, head, tail, nl,
// sed -n 'a,bp') with no pipes, redirects or globs. Models reach for these
// out of habit; served through read they get hash anchors edit can use.
func parseReadCommand(cmd string) ([]readRequest, bool) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || strings.ContainsAny(cmd, "|;&<>$`*?(){}\n\\\"") {
		return nil, false
	}
	f := strings.Fields(cmd)
	files := func(args []string) ([]readRequest, bool) {
		var out []readRequest
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				return nil, false
			}
			out = append(out, readRequest{Path: strings.Trim(a, "'")})
		}
		return out, len(out) > 0
	}
	switch f[0] {
	case "cat", "nl":
		if len(f) > 1 && f[0] == "cat" && f[1] == "-n" {
			return files(f[2:])
		}
		return files(f[1:])
	case "head", "tail":
		n := 10
		args := f[1:]
		if len(args) >= 2 && args[0] == "-n" {
			v, err := strconv.Atoi(strings.TrimPrefix(args[1], "+"))
			if err != nil {
				return nil, false
			}
			n, args = v, args[2:]
		} else if len(args) >= 1 && strings.HasPrefix(args[0], "-") {
			v, err := strconv.Atoi(args[0][1:])
			if err != nil {
				return nil, false
			}
			n, args = v, args[1:]
		}
		rs, ok := files(args)
		if !ok || len(rs) != 1 || n <= 0 {
			return nil, false
		}
		if f[0] == "head" {
			rs[0].Limit = n
		} else {
			rs[0].Tail = n
		}
		return rs, true
	case "sed":
		if len(f) != 4 || f[1] != "-n" {
			return nil, false
		}
		if m := reSedRange.FindStringSubmatch(f[2]); m != nil {
			a, _ := strconv.Atoi(m[1])
			b, _ := strconv.Atoi(m[2])
			if a < 1 || b < a {
				return nil, false
			}
			return []readRequest{{Path: strings.Trim(f[3], "'"), Offset: a, Limit: b - a + 1}}, true
		}
		if m := reSedLine.FindStringSubmatch(f[2]); m != nil {
			a, _ := strconv.Atoi(m[1])
			return []readRequest{{Path: strings.Trim(f[3], "'"), Offset: a, Limit: 1}}, a >= 1
		}
	}
	return nil, false
}

// interceptRead serves a file-viewing bash command with the read tool. It
// returns ok=false when the command is not one, or a path is not a regular
// file in the workspace (then bash runs it normally).
func interceptRead(ctx context.Context, env *Env, cmd string) (Result, bool) {
	reqs, ok := parseReadCommand(cmd)
	if !ok {
		return Result{}, false
	}
	for i, r := range reqs {
		abs, _, err := env.Resolve(r.Path)
		if err != nil {
			return Result{}, false
		}
		fi, err := os.Stat(abs)
		if err != nil || !fi.Mode().IsRegular() {
			return Result{}, false
		}
		if r.Tail > 0 {
			data, err := os.ReadFile(abs)
			if err != nil {
				return Result{}, false
			}
			lines := strings.Count(string(data), "\n")
			if len(data) > 0 && !strings.HasSuffix(string(data), "\n") {
				lines++
			}
			reqs[i].Offset, reqs[i].Limit = max(1, lines-r.Tail+1), r.Tail
		}
	}
	var out strings.Builder
	var res Result
	out.WriteString("(served by the read tool: lines carry N:hash anchors that edit accepts; prefer read for viewing files)\n")
	for _, r := range reqs {
		args, _ := json.Marshal(map[string]any{"path": r.Path, "offset": r.Offset, "limit": r.Limit})
		rr, err := Read{}.Run(ctx, env, args)
		if err != nil {
			return Result{}, false
		}
		if len(reqs) > 1 {
			out.WriteString("== " + r.Path + " ==\n")
		}
		out.WriteString(rr.Output)
		res.IsError = res.IsError || rr.IsError
		res.Paths = append(res.Paths, rr.Paths...)
	}
	res.Output = out.String()
	res.Meta = map[string]any{"served_by": "read"}
	return res, true
}
