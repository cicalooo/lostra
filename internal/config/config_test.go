package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLayeredLoad(t *testing.T) {
	dirs := Dirs{Config: t.TempDir(), State: t.TempDir()}
	ws := t.TempDir()
	os.WriteFile(filepath.Join(dirs.Config, "config.yaml"), []byte(`
engine: gpu
agent:
  max_steps: 10
permissions:
  allow: ["bash(go test *)"]
roles:
  review: {description: reviewer, read_only: true, effort: high}
`), 0o644)
	os.MkdirAll(filepath.Join(ws, ".lostra"), 0o755)
	os.WriteFile(filepath.Join(ws, ".lostra", "config.yaml"), []byte("agent:\n  bash_timeout: 30s\n"), 0o644)
	t.Setenv("LOSTRA_ROLE", "review")
	c, err := Load(dirs, ws)
	if err != nil {
		t.Fatal(err)
	}
	if c.Engine != "gpu" || c.Agent.MaxSteps != 10 || c.Agent.BashTimeout.D() != 30*time.Second {
		t.Fatalf("%+v", c.Agent)
	}
	if c.Agent.CompactAt != 0.75 {
		t.Fatal("default lost by overlay")
	}
	if _, ok := c.Roles["build"]; !ok {
		t.Fatal("built-in roles lost when adding one")
	}
	if c.Agent.Role != "review" || len(c.Sources) != 2 {
		t.Fatalf("role %q sources %v", c.Agent.Role, c.Sources)
	}
}

func TestValidate(t *testing.T) {
	c := Defaults()
	c.Agent.CompactTarget = 0.9
	c.Permissions.Default = "maybe"
	if err := c.Validate(); err == nil {
		t.Fatal("want errors")
	}
}

func TestEngineProfile(t *testing.T) {
	dirs := Dirs{Config: t.TempDir()}
	inst := t.TempDir()
	cfg := filepath.Join(inst, "serve.json")
	os.WriteFile(cfg, []byte(`{"version":2,"models":[{"model":"../m.basalt","alias":"qwen"}],"server":{"host":"0.0.0.0","port":9090}}`), 0o644)
	os.MkdirAll(filepath.Join(dirs.Config, "engines"), 0o755)
	os.WriteFile(filepath.Join(dirs.Config, "engines", "gpu.yaml"), []byte("root: "+inst+"\nconfig: "+cfg+"\n"), 0o644)
	m, err := LoadEngines(dirs, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := m["gpu"]
	if p.URL != "http://127.0.0.1:9090" || p.Model != "qwen" || p.Build != "sm86" || p.Launch != LaunchAuto {
		t.Fatalf("%+v", p)
	}
	sc, _ := p.ReadServeConfig()
	if got := p.PackPath(sc); got != filepath.Join(filepath.Dir(inst), "m.basalt") {
		t.Fatalf("pack path %s", got)
	}
	os.WriteFile(filepath.Join(dirs.Config, "engines", "bad.yaml"), []byte("kind: llama\nurl: http://x\nunknown_key: 1\n"), 0o644)
	if _, err := LoadEngines(dirs, t.TempDir()); err == nil {
		t.Fatal("unknown key / kind must fail")
	}
}
