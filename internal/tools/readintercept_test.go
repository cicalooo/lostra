package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lostra/internal/config"
	"lostra/internal/gate"
)

func TestParseReadCommand(t *testing.T) {
	for _, c := range []struct {
		cmd  string
		ok   bool
		want readRequest
	}{
		{"cat main.go", true, readRequest{Path: "main.go"}},
		{"cat -n main.go", true, readRequest{Path: "main.go"}},
		{"head -n 20 a.go", true, readRequest{Path: "a.go", Limit: 20}},
		{"head -5 a.go", true, readRequest{Path: "a.go", Limit: 5}},
		{"tail -n 3 a.go", true, readRequest{Path: "a.go", Tail: 3}},
		{"sed -n '10,20p' a.go", true, readRequest{Path: "a.go", Offset: 10, Limit: 11}},
		{"sed -n 7p a.go", true, readRequest{Path: "a.go", Offset: 7, Limit: 1}},
		{"cat a.go | grep x", false, readRequest{}},
		{"cat *.go", false, readRequest{}},
		{"cat > a.go", false, readRequest{}},
		{"sed -i 's/a/b/' a.go", false, readRequest{}},
		{"cat $HOME/x", false, readRequest{}},
		{"go test ./...", false, readRequest{}},
	} {
		rs, ok := parseReadCommand(c.cmd)
		if ok != c.ok || (ok && rs[0] != c.want) {
			t.Errorf("%q: got %+v %v", c.cmd, rs, ok)
		}
	}
}

func TestBashServesReads(t *testing.T) {
	ws := t.TempDir()
	os.WriteFile(filepath.Join(ws, "a.txt"), []byte("one\ntwo\nthree\nfour\n"), 0o644)
	g, _ := gate.New(config.Permissions{Default: "deny"}) // bash itself would be denied
	env := &Env{Workspace: ws, Gate: g, OutputLimit: 10000}
	run := func(cmd string) Result {
		args, _ := json.Marshal(map[string]string{"command": cmd})
		r, err := Bash{}.Run(context.Background(), env, args)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := run("tail -n 2 a.txt")
	if r.IsError || !strings.Contains(r.Output, "3:") || !strings.Contains(r.Output, "| four") || strings.Contains(r.Output, "| two") {
		t.Fatalf("tail: %+v", r)
	}
	if r := run("cat missing.txt"); !r.IsError || strings.Contains(r.Output, "served by") {
		t.Fatalf("missing file should fall through to bash (denied): %+v", r)
	}
}
