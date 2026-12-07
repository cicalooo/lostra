//go:build livebasalt

package agent

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"lostra/internal/basalt"
	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/gate"
	"lostra/internal/session"
	"lostra/internal/tools"
)

// TestLiveImageAttachment sends a user image to a running Basalt server.
func TestLiveImageAttachment(t *testing.T) {
	img, err := os.ReadFile(os.Getenv("LIVE_IMG"))
	if err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	cfg := config.Defaults()
	cfg.Workspace = ws
	cfg.Sessions.AutoName = false
	cfg.Permissions.Default = "allow"
	dirs := config.Dirs{Config: t.TempDir(), State: t.TempDir()}
	g, _ := gate.New(cfg.Permissions)
	client := basalt.New("http://127.0.0.1:8080")
	model, err := client.FindModel(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	mgr := session.NewManager(dirs.State, ws, nil)
	sess, _ := mgr.Create(event.SessionStartedP{})
	b := bus.New(sess.Store, sess.ID)
	reg := tools.NewRegistry()
	reg.Add(tools.Core()...)
	ag := New(Deps{Cfg: cfg, Dirs: dirs, Client: client, Model: model, Sessions: mgr, Registry: reg, Gate: g, Bus: b}, sess)
	defer ag.Close()
	if e := os.Getenv("LIVE_EFFORT"); e != "" {
		ag.SetEffort(e)
	}
	text := os.Getenv("LIVE_TEXT")
	if err := ag.Submit(text, "", []Attachment{{Name: "clipboard-1.png", MIME: "image/png", Data: img}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	ag.WaitIdle()
	req, _ := ag.buildRequest()
	for _, m := range req.Messages {
		if m.Role == basalt.RoleUser {
			raw, _ := json.Marshal(m)
			s := string(raw)
			if i := strings.Index(s, "base64,"); i > 0 {
				s = s[:i+20] + "…" + s[strings.Index(s[i:], "\"")+i:]
			}
			t.Logf("user msg sent: %s", s)
			break
		}
	}
	sys, _ := json.Marshal(req.Messages[0])
	if i := strings.Index(string(sys), "ttach"); i > 0 {
		t.Logf("system mentions attach: …%s…", string(sys)[max(0, i-200):min(len(sys), i+200)])
	}
	for _, e := range sess.Store.Events() {
		if p, ok := e.Typed().(event.AssistantMessageP); ok {
			t.Logf("answer (prompt %d, cached %d): %.80s", p.Usage.PromptTokens, p.Usage.Details.CachedTokens, p.Text)
		}
	}
}
