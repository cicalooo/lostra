package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lostra/internal/basalt"
	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/gate"
	"lostra/internal/history"
	"lostra/internal/session"
	"lostra/internal/testutil/fakebasalt"
	"lostra/internal/tools"
)

type harness struct {
	t   *testing.T
	srv *fakebasalt.Server
	ag  *Agent
	bus *bus.Bus
	sub *bus.Sub
	ws  string
}

func newHarness(t *testing.T, perms config.Permissions, turns ...fakebasalt.Turn) *harness {
	t.Helper()
	srv := fakebasalt.New(turns...)
	t.Cleanup(srv.Close)
	ws := t.TempDir()
	cfg := config.Defaults()
	cfg.Workspace = ws
	cfg.Sessions.AutoName = false
	if perms.Default == "" {
		perms.Default = "allow"
	}
	cfg.Permissions = perms
	dirs := config.Dirs{Config: t.TempDir(), State: t.TempDir()}
	g, err := gate.New(perms)
	if err != nil {
		t.Fatal(err)
	}
	client := basalt.New(srv.URL)
	model, err := client.FindModel(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	mgr := session.NewManager(dirs.State, ws, nil)
	sess, err := mgr.Create(event.SessionStartedP{})
	if err != nil {
		t.Fatal(err)
	}
	b := bus.New(sess.Store, sess.ID)
	reg := tools.NewRegistry()
	reg.Add(tools.Core()...)
	reg.Add(tools.Explore{})
	ag := New(Deps{Cfg: cfg, Dirs: dirs, Client: client, Model: model, Sessions: mgr, Registry: reg, Gate: g, Bus: b}, sess)
	t.Cleanup(ag.Close)
	return &harness{t: t, srv: srv, ag: ag, bus: b, sub: b.Subscribe(), ws: ws}
}

func (h *harness) run(prompt string) event.TurnDoneP {
	h.t.Helper()
	if err := h.ag.Submit(prompt, "", nil); err != nil {
		h.t.Fatal(err)
	}
	return h.waitDone()
}

// waitDone waits for the next turn to finish.
func (h *harness) waitDone() event.TurnDoneP {
	h.t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case <-h.sub.Ready():
			for _, e := range h.sub.Drain() {
				if p, ok := e.Typed().(event.TurnDoneP); ok {
					h.ag.WaitIdle()
					return p
				}
			}
		case <-deadline:
			h.t.Fatal("turn did not finish")
		}
	}
}

func (h *harness) events(t event.Type) []event.Envelope {
	var out []event.Envelope
	for _, e := range h.ag.Session().Store.Events() {
		if e.Type == t {
			out = append(out, e)
		}
	}
	return out
}

func TestSimpleTurn(t *testing.T) {
	h := newHarness(t, config.Permissions{}, fakebasalt.Turn{Reasoning: "hmm", Content: "Hello!"})
	done := h.run("hi")
	if done.Status != "ok" || done.Steps != 1 {
		t.Fatalf("%+v", done)
	}
	am := h.events(event.AssistantMessage)
	if len(am) != 1 || am[0].Typed().(event.AssistantMessageP).Text != "Hello!" {
		t.Fatalf("%+v", am)
	}
	req := h.srv.LastRequest()
	msgs := req["messages"].([]any)
	if msgs[0].(map[string]any)["role"] != "system" || req["session_id"] != h.ag.Session().ID {
		t.Fatalf("request %v", req)
	}
	// deltas are not persisted
	if len(h.events(event.Delta)) != 0 {
		t.Fatal("deltas persisted")
	}
}

func TestToolTurnCheckpointUndo(t *testing.T) {
	h := newHarness(t, config.Permissions{},
		fakebasalt.Turn{Calls: []fakebasalt.Call{
			{Name: "glob", Args: `{"pattern":"*.txt"}`},
			{Name: "write", Args: `{"path":"new.txt","content":"hello"}`},
			{Name: "bash", Args: `{"command":"echo bashfile > made-by-bash.txt"}`},
		}},
		fakebasalt.Turn{Content: "created"},
	)
	os.WriteFile(filepath.Join(h.ws, "orig.txt"), []byte("orig"), 0o644)
	done := h.run("make files")
	if done.Status != "ok" || done.Steps != 2 {
		t.Fatalf("%+v", done)
	}
	if _, err := os.Stat(filepath.Join(h.ws, "made-by-bash.txt")); err != nil {
		t.Fatal("bash did not run")
	}
	results := h.events(event.ToolResult)
	if len(results) != 3 {
		t.Fatalf("results %d", len(results))
	}
	if g := results[0].Typed().(event.ToolResultP); !strings.Contains(g.Output, "orig.txt") {
		t.Fatalf("glob result %q", g.Output)
	}
	if len(h.events(event.Checkpointed)) != 1 {
		t.Fatal("no checkpoint before mutation")
	}
	// the second request carries tool results in order
	msgs := h.srv.LastRequest()["messages"].([]any)
	if last := msgs[len(msgs)-1].(map[string]any); last["role"] != "tool" || last["tool_call_id"] != "call_2" {
		t.Fatalf("last msg %v", last)
	}

	res, err := h.ag.Undo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Prompt != "make files" || !res.HadFiles {
		t.Fatalf("%+v", res)
	}
	for _, f := range []string{"new.txt", "made-by-bash.txt"} {
		if _, err := os.Stat(filepath.Join(h.ws, f)); !os.IsNotExist(err) {
			t.Fatalf("%s survived undo", f)
		}
	}
	if _, err := os.Stat(filepath.Join(h.ws, "orig.txt")); err != nil {
		t.Fatal("undo removed a pre-existing file")
	}
	if msgs := history.Project(h.ag.Session().Store.Events(), history.Options{}); len(msgs) != 0 {
		t.Fatalf("history after undo: %+v", msgs)
	}
	if _, err := h.ag.Undo(context.Background()); err == nil {
		t.Fatal("second undo should have nothing to undo")
	}
}

func TestApprovalFlow(t *testing.T) {
	h := newHarness(t, config.Permissions{Default: "ask"},
		fakebasalt.Turn{Calls: []fakebasalt.Call{{Name: "bash", Args: `{"command":"touch denied.txt"}`}}},
		fakebasalt.Turn{Content: "ok"},
	)
	approvals := h.bus.Subscribe()
	go func() {
		for evs := approvals.Next(); evs != nil; evs = approvals.Next() {
			for _, e := range evs {
				if p, ok := e.Typed().(event.ApprovalRequestP); ok {
					h.ag.Resolve(p.ID, gate.Answer{Allow: false, Feedback: "use a different file name"})
				}
			}
		}
	}()
	defer h.bus.Unsubscribe(approvals)
	if err := h.ag.Submit("touch it", "", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	h.ag.WaitIdle()
	r := h.events(event.ToolResult)
	if len(r) != 1 || !strings.Contains(r[0].Typed().(event.ToolResultP).Output, "different file name") {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(h.ws, "denied.txt")); err == nil {
		t.Fatal("denied command ran")
	}
}

func TestOverflowCompactsAndRetries(t *testing.T) {
	h := newHarness(t, config.Permissions{},
		fakebasalt.Turn{Content: "first answer"},
		fakebasalt.Turn{Content: "second answer"},
		fakebasalt.Turn{Status: 400, Error: "request exceeds the context window: prompt (99999 tokens) leaves no room"},
		fakebasalt.Turn{Content: "## Goal\nsummary text"}, // the summarizer call
		fakebasalt.Turn{Content: "after compaction"},
	)
	h.run("one")
	h.run("two")
	done := h.run("three")
	if done.Status != "ok" {
		t.Fatalf("%+v", done)
	}
	c := h.events(event.Compacted)
	if len(c) != 1 {
		t.Fatalf("compactions %d", len(c))
	}
	p := c[0].Typed().(event.CompactedP)
	if p.Method != "llm" || !strings.Contains(p.Summary, "summary text") {
		t.Fatalf("%+v", p)
	}
	msgs := history.Project(h.ag.Session().Store.Events(), history.Options{})
	if !strings.Contains(msgs[0].Text, "<session_handoff>") {
		t.Fatalf("first message %+v", msgs[0])
	}
	for _, m := range msgs {
		if m.Text == "one" {
			t.Fatal("compacted turn still in history")
		}
	}
}

func TestCancel(t *testing.T) {
	h := newHarness(t, config.Permissions{}, fakebasalt.Turn{Hang: true})
	if err := h.ag.Submit("wait", "", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if !h.ag.Cancel() {
		t.Fatal("nothing to cancel")
	}
	h.ag.WaitIdle()
	d := h.events(event.TurnDone)
	if len(d) != 1 || d[0].Typed().(event.TurnDoneP).Status != "cancelled" {
		t.Fatalf("%+v", d)
	}
}

func TestLoopGuard(t *testing.T) {
	h := newHarness(t, config.Permissions{}, fakebasalt.Turn{Calls: []fakebasalt.Call{{Name: "glob", Args: `{"pattern":"*"}`}}})
	done := h.run("loop")
	if done.Status != "loop" || done.Steps != loopStopAt {
		t.Fatalf("%+v", done)
	}
	r := h.events(event.ToolResult)
	if !strings.Contains(r[loopWarnAt-1].Typed().(event.ToolResultP).Output, "identical call") {
		t.Fatal("no loop warning")
	}
}

func TestRoleRestrictsTools(t *testing.T) {
	h := newHarness(t, config.Permissions{},
		fakebasalt.Turn{Calls: []fakebasalt.Call{{Name: "write", Args: `{"path":"x","content":"y"}`}}},
		fakebasalt.Turn{Content: "ok"})
	if err := h.ag.SetRole("plan"); err != nil {
		t.Fatal(err)
	}
	h.run("try writing")
	r := h.events(event.ToolResult)
	if len(r) != 1 || !strings.Contains(r[0].Typed().(event.ToolResultP).Output, "not available") {
		t.Fatalf("%+v", r)
	}
	tools := h.srv.Requests[0]["tools"].([]any)
	for _, tl := range tools {
		if tl.(map[string]any)["function"].(map[string]any)["name"] == "write" {
			t.Fatal("plan role offered write")
		}
	}
	// role persists across resume
	s, err := h.ag.SwitchSession(h.ag.Session().ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = s
	if r, _ := h.ag.Role(); r != "plan" {
		t.Fatalf("role after resume %q", r)
	}
}

func TestRetryAfterFailureAndWakeHook(t *testing.T) {
	h := newHarness(t, config.Permissions{},
		fakebasalt.Turn{Status: 500, Error: "engine fell over"},
		fakebasalt.Turn{Content: "recovered answer"})
	calls := 0
	h.ag.d.BeforeRequest = func(context.Context) error { calls++; return nil }
	if d := h.run("do the thing"); d.Status != "error" {
		t.Fatalf("first turn %+v", d)
	}
	if !h.ag.LastTurnFailed() {
		t.Fatal("LastTurnFailed")
	}
	if err := h.ag.Retry(context.Background()); err != nil {
		t.Fatal(err)
	}
	d := h.waitDone()
	if d.Status != "ok" || calls != 2 {
		t.Fatalf("retry %+v, BeforeRequest calls %d", d, calls)
	}
	msgs := history.Project(h.ag.Session().Store.Events(), history.Options{})
	users := 0
	for _, m := range msgs {
		if m.Role == basalt.RoleUser {
			users++
		}
	}
	if users != 1 || msgs[len(msgs)-1].Text != "recovered answer" {
		t.Fatalf("history after retry: %+v", msgs)
	}
	if err := h.ag.Retry(context.Background()); err != ErrNothingToRetry {
		t.Fatalf("retry after success: %v", err)
	}
	// a failing wake hook fails the turn without calling the engine
	h.ag.d.BeforeRequest = func(context.Context) error { return errors.New("cannot wake") }
	n := len(h.srv.Requests)
	if d := h.run("again"); d.Status != "error" || !strings.Contains(d.Error, "cannot wake") || len(h.srv.Requests) != n {
		t.Fatalf("%+v", d)
	}
}

func TestNoRoomWaitsAndRetries(t *testing.T) {
	old := roomBackoff
	roomBackoff = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond}
	defer func() { roomBackoff = old }()
	noRoom := "engine reported the KV pool has no room for this prompt (the KV pool has no room and no running slot to preempt)"
	h := newHarness(t, config.Permissions{},
		fakebasalt.Turn{Status: 500, Error: noRoom},
		fakebasalt.Turn{Status: 500, Error: noRoom},
		fakebasalt.Turn{Content: "made it"})
	if d := h.run("big prompt"); d.Status != "ok" {
		t.Fatalf("%+v", d)
	}
	n := 0
	for _, e := range h.events(event.Notice) {
		if strings.Contains(e.Typed().(event.NoticeP).Text, "KV pool") {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("want 2 wait notices, got %d", n)
	}
}

func TestYeetRole(t *testing.T) {
	h := newHarness(t, config.Permissions{Default: "ask"},
		fakebasalt.Turn{Calls: []fakebasalt.Call{{Name: "bash", Args: `{"command":"echo yeeted > y.txt"}`}}},
		fakebasalt.Turn{Content: "done"})
	if err := h.ag.SetRole("yeet"); err != nil {
		t.Fatal(err)
	}
	if !h.ag.d.Gate.FullAccess() {
		t.Fatal("gate not in full access")
	}
	if d := h.run("write it"); d.Status != "ok" {
		t.Fatalf("%+v", d)
	}
	if b, err := os.ReadFile(filepath.Join(h.ag.d.Cfg.Workspace, "y.txt")); err != nil || strings.TrimSpace(string(b)) != "yeeted" {
		t.Fatalf("command did not run without approval: %q %v", b, err)
	}
	_ = h.ag.SetRole("build")
	if h.ag.d.Gate.FullAccess() {
		t.Fatal("full access stuck after leaving yeet")
	}
}

func TestTurnRepeatNoteAndThinkingBudget(t *testing.T) {
	g := func(p string) fakebasalt.Turn {
		return fakebasalt.Turn{Calls: []fakebasalt.Call{{Name: "glob", Args: `{"pattern":"` + p + `"}`}}}
	}
	h := newHarness(t, config.Permissions{}, g("*.go"), g("*.md"), g("*.go"), g("*.txt"), g("*.go"), fakebasalt.Turn{Content: "ok"})
	if d := h.run("look around"); d.Status != "ok" {
		t.Fatalf("%+v", d)
	}
	var notes []bool
	for _, e := range h.events(event.ToolResult) {
		notes = append(notes, strings.Contains(e.Typed().(event.ToolResultP).Output, "3rd time you made this exact call"))
	}
	if len(notes) != 5 || notes[0] || notes[2] || !notes[4] {
		t.Fatalf("repeat notes %v", notes)
	}
	b, _ := h.srv.Requests[0]["reasoning_budget_tokens"].(float64)
	if want := config.Defaults().Agent.ThinkingBudget["medium"]; int(b) != want { // build role: medium
		t.Fatalf("budget %v want %d", b, want)
	}
}

// bigStep is a step that reads 16 KB of output and reports promptN tokens in use.
func bigStep(i, promptN int) fakebasalt.Turn {
	return fakebasalt.Turn{Reasoning: "thinking about step " + strings.Repeat("r", 2000), PromptN: promptN,
		Calls: []fakebasalt.Call{{Name: "bash", Args: `{"command":"head -c 20000 /dev/zero | tr '\\0' 'x'; echo ` + string(rune('a'+i)) + `"}`}}}
}

func TestLongTurnPrunesBeforeCompacting(t *testing.T) {
	var turns []fakebasalt.Turn
	for i := 0; i < 7; i++ {
		// step 7 reports 21000 of 32768; with its 4k-token output the
		// next request passes compact_at (0.75) once, and pruning the three
		// oldest outputs brings it well under
		turns = append(turns, bigStep(i, 3000*(i+1)))
	}
	turns = append(turns, fakebasalt.Turn{Content: "done"})
	h := newHarness(t, config.Permissions{}, turns...)
	task := "build the thing exactly like this: " + strings.Repeat("spec ", 200)
	if d := h.run(task); d.Status != "ok" {
		t.Fatalf("%+v", d)
	}
	if n := len(h.events(event.Compacted)); n != 0 {
		t.Fatalf("compacted %d times; pruning should have been enough", n)
	}
	pr := h.events(event.Pruned)
	if len(pr) != 1 {
		t.Fatalf("pruned %d times", len(pr))
	}
	p := pr[0].Typed().(event.PrunedP)
	if p.Outputs < 3 || p.TokensAfter >= p.TokensBefore {
		t.Fatalf("%+v", p)
	}
	msgs := h.srv.LastRequest()["messages"].([]any)
	var tools, stubbed, reasoned int
	sawTask := false
	for _, m := range msgs {
		mm := m.(map[string]any)
		c, _ := mm["content"].(string)
		switch mm["role"] {
		case "user":
			sawTask = sawTask || c == task
		case "tool":
			tools++
			if strings.HasPrefix(c, "[output pruned") {
				stubbed++
			}
		case "assistant":
			if r, _ := mm["reasoning_content"].(string); r != "" {
				reasoned++
			}
		}
	}
	if !sawTask || tools != 7 || stubbed != 7-pruneKeepSteps || reasoned != pruneKeepSteps {
		t.Fatalf("task %v tools %d stubbed %d reasoned %d", sawTask, tools, stubbed, reasoned)
	}
}

func TestInTurnCompactionKeepsTaskVerbatim(t *testing.T) {
	small := func(i, n int) fakebasalt.Turn {
		return fakebasalt.Turn{PromptN: n, Calls: []fakebasalt.Call{{Name: "glob", Args: `{"pattern":"*.` + string(rune('a'+i)) + `"}`}}}
	}
	h := newHarness(t, config.Permissions{},
		small(0, 1000), small(1, 2000), small(2, 30000), // nothing big to prune: compact
		fakebasalt.Turn{Content: "## Goal\nsummary text"}, // the summarizer call
		fakebasalt.Turn{Content: "finished"})
	task := "port the parser to Go; keep the API identical"
	if d := h.run(task); d.Status != "ok" {
		t.Fatalf("%+v", d)
	}
	c := h.events(event.Compacted)
	if len(c) != 1 {
		t.Fatalf("compactions %d", len(c))
	}
	sum := c[0].Typed().(event.CompactedP).Summary
	if !strings.HasPrefix(sum, "## Task in progress") || !strings.Contains(sum, task) || !strings.Contains(sum, "summary text") {
		t.Fatalf("summary:\n%s", sum)
	}
	msgs := history.Project(h.ag.Session().Store.Events(), history.Options{})
	// handoff, then the newest steps verbatim (assistant → tool …)
	if !strings.Contains(msgs[0].Text, "<session_handoff>") || msgs[1].Role != basalt.RoleAssistant {
		t.Fatalf("projection %+v", msgs[:2])
	}
	steps := 0
	for _, m := range msgs {
		if m.Role == basalt.RoleAssistant && len(m.ToolCalls) > 0 {
			steps++
		}
	}
	if steps != compactKeepSteps {
		t.Fatalf("kept %d steps verbatim, want %d", steps, compactKeepSteps)
	}
}
