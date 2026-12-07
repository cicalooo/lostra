package engine

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lostra/internal/config"
	"lostra/internal/testutil/fakebasalt"
)

// writePack writes a minimal BASALTMF v2 header with the given sections.
func writePack(t *testing.T, path string, names ...string) {
	t.Helper()
	buf := make([]byte, 64+128*len(names))
	copy(buf, "BASALTMF")
	binary.LittleEndian.PutUint32(buf[8:], 2)
	binary.LittleEndian.PutUint32(buf[12:], uint32(len(names)))
	for i, n := range names {
		copy(buf[64+128*i:], n)
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAttachToRunningServer(t *testing.T) {
	srv := fakebasalt.New()
	defer srv.Close()
	p := config.EngineProfile{Name: "t", URL: srv.URL, Model: "fake-model", Launch: config.LaunchNever,
		StartupTimeout: config.Duration(5 * time.Second)}
	s, err := New(p, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var phases []Phase
	s.OnStatus = func(st Status) { phases = append(phases, st.Phase) }
	m, err := s.Ensure(context.Background())
	if err != nil || m.ID != "fake-model" {
		t.Fatalf("%+v %v", m, err)
	}
	if s.Owned() {
		t.Fatal("attached server must not be owned")
	}
	if phases[len(phases)-1] != PhaseReady {
		t.Fatalf("phases %v", phases)
	}
	if err := s.Stop(context.Background()); err == nil {
		t.Fatal("stopping a foreign server must fail")
	}
}

func TestWaitsForLoad(t *testing.T) {
	srv := fakebasalt.New()
	srv.SetLoaded(false)
	defer srv.Close()
	go func() { time.Sleep(1500 * time.Millisecond); srv.SetLoaded(true) }()
	p := config.EngineProfile{Name: "t", URL: srv.URL, Launch: config.LaunchAttach, StartupTimeout: config.Duration(10 * time.Second)}
	s, _ := New(p, t.TempDir())
	if _, err := s.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestNeverWithoutServer(t *testing.T) {
	p := config.EngineProfile{Name: "t", URL: "http://127.0.0.1:1", Launch: config.LaunchNever, StartupTimeout: config.Duration(time.Second)}
	s, _ := New(p, t.TempDir())
	if _, err := s.Ensure(context.Background()); err == nil {
		t.Fatal("want error")
	}
}

func TestCheckPackPerBuild(t *testing.T) {
	dir := t.TempDir()
	base := []string{"dense", "dense.index", "experts", "experts.layout", "gguf", "meta", "vision/mmproj"}
	writePack(t, filepath.Join(dir, "old.basalt"), append(base, "hc8")...)
	writePack(t, filepath.Join(dir, "new.basalt"), append(base, "hc_fp8", "dense_i8")...)
	cfg := filepath.Join(dir, "serve.json")
	os.WriteFile(cfg, []byte(`{"version":2,"models":[{"model":"old.basalt","alias":"old"},{"model":"new.basalt","alias":"new"}]}`), 0o644)

	cases := []struct {
		build, model string
		ok           bool
	}{{"sm86", "old", true}, {"sm86", "new", false}, {"sm120", "new", true}}
	for _, c := range cases {
		s, _ := New(config.EngineProfile{Name: "t", Build: c.build, Config: cfg, Model: c.model, URL: "http://x"}, dir)
		rep, _, err := s.CheckPack()
		if err != nil || rep.Compatible != c.ok {
			t.Errorf("%s/%s: compatible=%v want %v (%v %v)", c.build, c.model, rep.Compatible, c.ok, rep.Reasons, err)
		}
		if !c.ok && !strings.Contains(strings.Join(rep.Reasons, " "), "another build") {
			t.Errorf("reason %v", rep.Reasons)
		}
	}
}
