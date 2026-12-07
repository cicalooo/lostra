package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"

	"lostra/internal/agent"
	"lostra/internal/basalt"
	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/gate"
	"lostra/internal/session"
	"lostra/internal/testutil/fakebasalt"
	"lostra/internal/tools"
)

type tuiHarness struct {
	t   *testing.T
	m   *Model
	ag  *agent.Agent
	srv *fakebasalt.Server
	ws  string
}

func newTUI(t *testing.T, perms config.Permissions, turns ...fakebasalt.Turn) *tuiHarness {
	t.Helper()
	t.Setenv("LOSTRA_STATE_DIR", t.TempDir())
	srv := fakebasalt.New(turns...)
	t.Cleanup(srv.Close)
	ws := t.TempDir()
	cfg := config.Defaults()
	cfg.Workspace = ws
	cfg.Sessions.AutoName = false
	cfg.UI.Images = imagesBlocks
	if perms.Default == "" {
		perms.Default = "allow"
	}
	cfg.Permissions = perms
	g, _ := gate.New(perms)
	client := basalt.New(srv.URL)
	model, err := client.FindModel(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	dirs := config.Dirs{Config: t.TempDir(), State: t.TempDir()}
	mgr := session.NewManager(dirs.State, ws, nil)
	sess, _ := mgr.Create(event.SessionStartedP{})
	b := bus.New(nil, "")
	reg := tools.NewRegistry()
	reg.Add(tools.Core()...)
	ag := agent.New(agent.Deps{Cfg: cfg, Dirs: dirs, Client: client, Model: model, Sessions: mgr, Registry: reg, Gate: g, Bus: b}, sess)
	t.Cleanup(ag.Close)
	m := New(context.Background(), Options{Cfg: cfg, Bus: b, Boot: func(ctx context.Context) (*agent.Agent, error) { return ag, nil }})
	h := &tuiHarness{t: t, m: m, ag: ag, srv: srv, ws: ws}
	h.send(tea.WindowSizeMsg{Width: 100, Height: 40})
	h.send(bootedMsg{ag: ag})
	return h
}

func (h *tuiHarness) send(msg tea.Msg) {
	h.m.Update(msg)
}

func (h *tuiHarness) typeText(s string) {
	for _, r := range s {
		h.send(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

func (h *tuiHarness) key(code rune, mod tea.KeyMod) {
	h.send(tea.KeyPressMsg{Code: code, Mod: mod})
}

// pump feeds bus events into the model until cond holds.
func (h *tuiHarness) pump(cond func(screen string) bool) string {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if evs := h.m.sub.Drain(); len(evs) > 0 {
			h.send(busMsg{evs: evs})
		}
		screen := h.screen()
		if cond(screen) {
			return screen
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("condition not met; screen:\n%s", h.screen())
	return ""
}

func (h *tuiHarness) screen() string { return ansi.Strip(h.m.View().Content) }

func TestTUIChatTurn(t *testing.T) {
	h := newTUI(t, config.Permissions{}, fakebasalt.Turn{Reasoning: "consider", Content: "**Hello** from `lostra`"})
	h.typeText("hi there")
	h.key(tea.KeyEnter, 0)
	s := h.pump(func(s string) bool { return strings.Contains(s, "Hello from lostra") && strings.Contains(s, "✓") })
	if !strings.Contains(s, "hi there") || !strings.Contains(s, "consider") {
		t.Fatalf("screen:\n%s", s)
	}
	if !strings.Contains(s, "tok/s") {
		t.Fatalf("no footer stats:\n%s", s)
	}
	// history recall
	h.key(tea.KeyUp, 0)
	if h.m.in.Value() != "hi there" {
		t.Fatalf("history: %q", h.m.in.Value())
	}
}

func TestTUIApprovalAndDiff(t *testing.T) {
	h := newTUI(t, config.Permissions{Default: "ask", ReviewEdits: true},
		fakebasalt.Turn{Calls: []fakebasalt.Call{{Name: "write", Args: `{"path":"a.txt","content":"one\ntwo\n"}`}}},
		fakebasalt.Turn{Content: "written"})
	h.typeText("make a.txt")
	h.key(tea.KeyEnter, 0)
	s := h.pump(func(s string) bool { return strings.Contains(s, "WRITE") })
	if !strings.Contains(s, "+one") || !strings.Contains(s, "y allow") {
		t.Fatalf("approval panel:\n%s", s)
	}
	h.typeText("y")
	h.pump(func(s string) bool { return strings.Contains(s, "written") })
	if b, err := os.ReadFile(filepath.Join(h.ws, "a.txt")); err != nil || string(b) != "one\ntwo\n" {
		t.Fatalf("file %q %v", b, err)
	}
}

func TestTUIDenyWithFeedback(t *testing.T) {
	h := newTUI(t, config.Permissions{Default: "ask"},
		fakebasalt.Turn{Calls: []fakebasalt.Call{{Name: "bash", Args: `{"command":"rm -rf build"}`}}},
		fakebasalt.Turn{Content: "understood"})
	h.typeText("clean")
	h.key(tea.KeyEnter, 0)
	h.pump(func(s string) bool { return strings.Contains(s, "BASH") })
	h.typeText("e")
	h.typeText("use make clean")
	h.key(tea.KeyEnter, 0)
	h.pump(func(s string) bool { return strings.Contains(s, "understood") })
	evs := h.ag.Session().Store.Events()
	found := false
	for _, e := range evs {
		if p, ok := e.Typed().(event.ToolResultP); ok && strings.Contains(p.Output, "use make clean") {
			found = true
		}
	}
	if !found {
		t.Fatal("feedback not passed to the model")
	}
}

func TestTUISlashCompletionAndCommands(t *testing.T) {
	h := newTUI(t, config.Permissions{})
	h.typeText("/ro")
	if h.m.comp == nil || len(h.m.comp.visible()) != 1 {
		t.Fatalf("completion %+v", h.m.comp)
	}
	h.key(tea.KeyTab, 0)
	if h.m.in.Value() != "/role " {
		t.Fatalf("after tab %q", h.m.in.Value())
	}
	h.typeText("plan")
	_, cmd := h.m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	runCmd(t, h, cmd)
	if r, _ := h.ag.Role(); r != "plan" {
		t.Fatalf("role %q", r)
	}
	h.pump(func(s string) bool { return strings.Contains(s, "plan") })
}

// runCmd executes a command (one batch level) and feeds results back.
func runCmd(t *testing.T, h *tuiHarness, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		return
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case msg := <-done:
		if b, ok := msg.(tea.BatchMsg); ok {
			for _, c := range b {
				runCmd(t, h, c)
			}
			return
		}
		if msg != nil {
			h.send(msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("command did not finish")
	}
}

func TestTUIHelpAndSessions(t *testing.T) {
	h := newTUI(t, config.Permissions{})
	h.typeText("?")
	if h.m.modal != modalHelp || !strings.Contains(h.screen(), "/compact") {
		t.Fatalf("help not shown:\n%s", h.screen())
	}
	h.key(tea.KeyEscape, 0)
	if h.m.modal != modalNone {
		t.Fatal("esc did not close")
	}
	h.key('r', tea.ModCtrl)
	if h.m.modal != modalSessions {
		t.Fatal("ctrl+r did not open sessions")
	}
}

func TestMarkdownRender(t *testing.T) {
	md := Markdown{t: NewTheme("dark")}
	out := ansi.Strip(md.Render("# Title\n\nSome **bold** and `code`.\n\n- one\n- two\n\n```go\nfunc x() {}\n```", 60))
	for _, want := range []string{"Title", "Some bold and code.", "• one", "func x() {}"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestTUIDump(t *testing.T) {
	if os.Getenv("LOSTRA_DUMP") == "" {
		t.Skip("set LOSTRA_DUMP=1 to print a rendered screen")
	}
	h := newTUI(t, config.Permissions{Default: "ask", ReviewEdits: true},
		fakebasalt.Turn{Reasoning: "Need to look at the file first.", Calls: []fakebasalt.Call{{Name: "glob", Args: `{"pattern":"*.go"}`}, {Name: "write", Args: `{"path":"a.go","content":"package a\n\nfunc A() int { return 1 }\n"}`}}},
		fakebasalt.Turn{Content: "Done. Created `a.go` with:\n\n```go\nfunc A() int { return 1 }\n```\n\n- returns **1**\n- no deps"})
	os.WriteFile(filepath.Join(h.ws, "main.go"), []byte("package main\n"), 0o644)
	h.typeText("add a function A")
	h.key(tea.KeyEnter, 0)
	t.Log("\n" + h.pump(func(s string) bool { return strings.Contains(s, "WRITE") }))
	h.typeText("y")
	t.Log("\n" + h.pump(func(s string) bool { return strings.Contains(s, "no deps") && strings.Contains(s, "✓  ") }))
}

func testPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{255, 0, 0, 255}
			if x >= w/2 {
				c = color.RGBA{0, 0, 255, 255}
			}
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	png.Encode(&buf, img)
	return buf.Bytes()
}

func TestTUIImagePastePreviewAndSend(t *testing.T) {
	h := newTUI(t, config.Permissions{}, fakebasalt.Turn{Content: "red and blue"})
	data := testPNG(80, 40)
	// terminal paste of a file path attaches the file
	os.WriteFile(filepath.Join(h.ws, "shot.png"), data, 0o644)
	h.send(tea.PasteMsg{Content: "file://" + filepath.Join(h.ws, "shot.png") + "\n"})
	if len(h.m.attachments) != 1 || h.m.in.Value() != "" {
		t.Fatalf("attachments %d input %q", len(h.m.attachments), h.m.in.Value())
	}
	h.send(clipImgMsg{atts: []agent.Attachment{{Name: "clipboard-1.png", MIME: "image/png", Data: data}}})
	raw := h.m.View().Content
	s := ansi.Strip(raw)
	if !strings.Contains(s, "attached") || !strings.Contains(s, "▀") || !strings.Contains(s, "80×40") ||
		!strings.Contains(raw, "38;2;255;0;0") || !strings.Contains(raw, "48;2;0;0;255") {
		t.Fatalf("no preview:\n%s", s)
	}
	// backspace on empty input drops the last one
	h.key(tea.KeyBackspace, 0)
	if len(h.m.attachments) != 1 {
		t.Fatalf("backspace: %d", len(h.m.attachments))
	}
	h.typeText("what colors?")
	h.key(tea.KeyEnter, 0)
	s = h.pump(func(s string) bool { return strings.Contains(s, "red and blue") })
	if !strings.Contains(s, "shot.png · 80×40") || len(h.m.attachments) != 0 {
		t.Fatalf("transcript preview missing:\n%s", s)
	}
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	rawReq, _ := json.Marshal(h.srv.LastRequest())
	if err := json.Unmarshal(rawReq, &req); err != nil {
		t.Fatal(err)
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role != "user" || !strings.Contains(string(last.Content), `"image_url"`) ||
		!strings.Contains(string(last.Content), "data:image/png;base64,") || !strings.Contains(string(last.Content), "inline") {
		t.Fatalf("request user message: %.300s", last.Content)
	}
}

func TestPastedTextStaysText(t *testing.T) {
	h := newTUI(t, config.Permissions{})
	h.send(tea.PasteMsg{Content: "hello\nworld"})
	if h.m.in.Value() != "hello\nworld" || len(h.m.attachments) != 0 {
		t.Fatalf("%q", h.m.in.Value())
	}
}

func TestTUIPinsKey(t *testing.T) {
	h := newTUI(t, config.Permissions{})
	h.key('p', tea.ModCtrl)
	if h.m.modal != modalPills {
		t.Fatal("ctrl+p did not open pinned files")
	}
}

func TestKittyPreview(t *testing.T) {
	h := newTUI(t, config.Permissions{}, fakebasalt.Turn{Content: "ok"})
	imageMode = imagesKitty
	t.Cleanup(func() { imageMode = imagesBlocks })
	kittyCleanup()
	takeKittyPending()
	thumbCache.Range(func(k, _ any) bool { thumbCache.Delete(k); return true })
	data := testPNG(800, 400)
	_, cmd := h.m.Update(clipImgMsg{atts: []agent.Attachment{{Name: "big.png", MIME: "image/png", Data: data}}})
	raw := h.m.View().Content
	if !strings.ContainsRune(raw, kitty.Placeholder) || !strings.Contains(ansi.Strip(raw), "big.png · 800×400") {
		t.Fatalf("no placeholders:\n%q", ansi.Strip(raw))
	}
	// the transmission rides on the returned command, before the frame
	var seq string
	var collect func(c tea.Cmd)
	collect = func(c tea.Cmd) {
		if c == nil {
			return
		}
		switch msg := c().(type) {
		case tea.BatchMsg:
			for _, x := range msg {
				collect(x)
			}
		case tea.RawMsg:
			seq += fmt.Sprint(msg.Msg)
		}
	}
	collect(cmd)
	if !strings.Contains(seq, "\x1b_Ga=t,f=100,t=d,i=") || !strings.Contains(seq, "a=p,U=1,") || !strings.Contains(seq, "c=40,r=10") {
		t.Fatalf("transmission %.200q", seq)
	}
	if takeKittyPending() != "" {
		t.Fatal("image sent twice")
	}
	// placeholder rows are exactly as wide as the placement
	for _, l := range strings.Split(raw, "\n") {
		if strings.ContainsRune(l, kitty.Placeholder) && strings.Count(l, string(kitty.Placeholder)) != 40 {
			t.Fatalf("row has %d cells", strings.Count(l, string(kitty.Placeholder)))
		}
	}
}

func TestFitCells(t *testing.T) {
	for _, c := range []struct{ iw, ih, mw, mh, cols, rows int }{
		{800, 400, 40, 10, 40, 10},
		{1920, 1080, 64, 16, 57, 16},
		{400, 1600, 40, 10, 5, 10},
		{64, 64, 40, 10, 8, 4},
	} {
		if cols, rows := fitCells(c.iw, c.ih, c.mw, c.mh); cols != c.cols || rows != c.rows {
			t.Errorf("%dx%d in %dx%d: got %dx%d want %dx%d", c.iw, c.ih, c.mw, c.mh, cols, rows, c.cols, c.rows)
		}
	}
}

func TestTUIAnswerNowFeedback(t *testing.T) {
	h := newTUI(t, config.Permissions{}, fakebasalt.Turn{Reasoning: strings.Repeat("hmm let me think ", 40), Content: "final", Delay: 15 * time.Millisecond})
	h.key('g', tea.ModCtrl)
	if !strings.Contains(h.screen(), "nothing is running") {
		t.Fatalf("idle ctrl+g:\n%s", h.screen())
	}
	h.typeText("q")
	h.key(tea.KeyEnter, 0)
	h.pump(func(s string) bool { return h.m.tr.thinking() })
	_, cmd := h.m.Update(tea.KeyPressMsg{Code: 'g', Mod: tea.ModCtrl})
	s := h.screen()
	if !strings.Contains(s, "asked the model to stop thinking") || !strings.Contains(s, "wrapping up") {
		t.Fatalf("no feedback:\n%s", s)
	}
	runCmd(t, h, cmd)
	if h.srv.AnswerNowCalls != 1 {
		t.Fatalf("answer_now calls %d", h.srv.AnswerNowCalls)
	}
	s = h.pump(func(s string) bool { return strings.Contains(s, "final") && !h.m.ag.Busy() })
	if strings.Contains(s, "wrapping up") {
		t.Fatalf("status stuck:\n%s", s)
	}
}

func TestYeetMode(t *testing.T) {
	h := newTUI(t, config.Permissions{Default: "ask"})
	h.pump(func(s string) bool { return strings.Contains(s, "build") })
	cycle := func() {
		if err := h.m.ag.SetRole(nextRole(h.m.ag)); err != nil { // what shift+tab runs
			t.Fatal(err)
		}
	}
	for _, want := range []string{"plan", "chat"} {
		cycle()
		h.pump(func(s string) bool { return strings.Contains(s, want+" · think") })
	}
	cycle()
	s := h.pump(func(s string) bool { return strings.Contains(s, "YEET · full access") })
	if !strings.Contains(s, "full access on") {
		t.Fatalf("no yeet notice:\n%s", s)
	}
	cycle() // back to build
	h.pump(func(s string) bool { return strings.Contains(s, "build · think") && !strings.Contains(s, "YEET ·") })
}
