package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lostra/internal/testutil/fakebasalt"
)

func TestCheckConfigAttachOnly(t *testing.T) {
	srv := fakebasalt.New()
	defer srv.Close()
	cfg, state := t.TempDir(), t.TempDir()
	t.Setenv("LOSTRA_CONFIG_DIR", cfg)
	t.Setenv("LOSTRA_STATE_DIR", state)
	os.MkdirAll(filepath.Join(cfg, "engines"), 0o755)
	os.WriteFile(filepath.Join(cfg, "engines", "remote.yaml"), []byte("url: "+srv.URL+"\nlaunch: attach\n"), 0o644)
	os.WriteFile(filepath.Join(cfg, "config.yaml"), []byte("engine: remote\n"), 0o644)
	var out []string
	if err := CheckConfig(Options{Workspace: t.TempDir()}, func(s string) { out = append(out, s) }); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(out, "\n")
	for _, want := range []string{"engine profile remote", "server ok", "loaded"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}
