package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lostra/internal/bus"
	"lostra/internal/config"
	"lostra/internal/event"
	"lostra/internal/llm"
	"lostra/internal/state"
)

func TestYeetModeCompactUnstickAndPersistentSkill(t *testing.T) {
	ws := t.TempDir()
	note := filepath.Join(ws, "note.txt")
	_ = os.WriteFile(note, []byte("before\n"), 0o644)

	b := bus.New()
	defer b.Close()
	sub, err := b.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	ms := &mockStreamer{
		started: make(chan string, 4),
		release: make(chan struct{}),
	}
	rt := New(config.DefaultConfig(), b, ms, "ses_yeet", ws)
	defer rt.Close()

	// 1. CycleMode: build -> plan -> yeet -> build
	r1, err := rt.CycleMode(context.Background())
	if err != nil || r1 != config.RolePlan {
		t.Fatalf("CycleMode 1 = %s err=%v, want plan", r1, err)
	}
	r2, err := rt.CycleMode(context.Background())
	if err != nil || r2 != config.RoleYeet {
		t.Fatalf("CycleMode 2 = %s err=%v, want yeet", r2, err)
	}
	if !rt.isYeetMode() || rt.diffReviewer("t1") != nil {
		t.Fatal("expected YEET mode to bypass diff reviewer and auto-approve")
	}
	r3, err := rt.CycleMode(context.Background())
	if err != nil || r3 != config.RoleBuild {
		t.Fatalf("CycleMode 3 = %s err=%v, want build", r3, err)
	}

	// 2. Persistent @skill-creator activation across turns and compaction.
	if err := rt.SubmitPrompt(context.Background(), "first", []string{"skill-creator"}); err != nil {
		t.Fatal(err)
	}
	<-ms.started

	// While "first" is blocked/streaming, run Compact -> must cancel active stream,
	// emit TypeCompaction (clearing Streaming=false in SessionState), and not wedge!
	outcome, err := rt.Compact(context.Background(), 2)
	if err != nil || !strings.Contains(outcome.Summary, "<session_handoff>") {
		t.Fatalf("Compact during streaming failed: outcome=%+v err=%v", outcome, err)
	}

	// Subsequent prompt must still run without hanging.
	if err := rt.SubmitPrompt(context.Background(), "after-compact", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ms.started:
		if got != "after-compact" {
			t.Fatalf("expected after-compact turn to execute, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("chat remained stuck after compaction")
	}

	// Drain events and verify SessionState unsticks cleanly on compaction and preserves skill pill.
	st := state.NewSessionState()
	deadline := time.After(2 * time.Second)
	sawAfterReply := false
	for !sawAfterReply {
		select {
		case env := <-sub.Events():
			if err := st.Apply(env); err != nil {
				t.Fatalf("state.Apply(%s): %v", env.Type, err)
			}
			if env.Type == event.TypeTextDelta {
				p, _ := event.DecodePayload[event.TextDeltaPayload](env)
				if strings.Contains(p.Delta, "after-compact") {
					sawAfterReply = true
				}
			}
		case <-deadline:
			t.Fatal("timed out draining runtime events")
		}
	}

	var hasSkillPill bool
	for _, p := range st.ContextPills {
		if p.Kind == "skill" && p.Label == "skill-creator" {
			hasSkillPill = true
		}
	}
	if !hasSkillPill {
		t.Fatalf("expected persistent skill-creator pill in state, got %+v", st.ContextPills)
	}

	// Verify system message carries active skill after compaction.
	sys := rt.ctxMgr.BuildSystemMessage()
	if !strings.Contains(sys, "<active_skill name=\"skill-creator\"") || !strings.Contains(sys, "<session_handoff>") {
		t.Fatalf("expected active_skill and session_handoff in system message, got:\n%s", sys)
	}
	_ = llm.Message{}
}

func TestRuntimeApplyProfilePromptsAndLimits(t *testing.T) {
	ws := t.TempDir()
	pDir := filepath.Join(ws, ".lostra", "profiles")
	if err := os.MkdirAll(pDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pDir, "capped.yaml"), []byte(`
name: capped
engine:
  provider: local
  kind: unbiased_strata
  model: local-model
limits:
  vram_reserve_mib: 1126
  vram_min_free_floor_mib: 768
  vram_max_budget_gb: 22.9
  ram_reserve_mib: 14126
  systemd_memory_max_gib: 48.9
  max_context: 131072
  kv_resident: 32768
  kv_type: int8
  spec_window: 4
  pool_workers: 15
generation:
  default_mode: yeet
  effort: xhigh
prompts:
  mode: append
  system_prompt: "Profile system instruction."
  rules:
    - "Profile rule one."
  auto_skills:
    - "skill-creator"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	b := bus.New()
	defer b.Close()
	rt := New(config.DefaultConfig(), b, &mockStreamer{}, "ses_prof", ws)
	defer rt.Close()

	prof, err := rt.ApplyProfile(context.Background(), "capped", false)
	if err != nil {
		t.Fatalf("ApplyProfile: %v", err)
	}
	if prof.Name != "capped" {
		t.Fatalf("unexpected profile name %q", prof.Name)
	}
	role, rc := rt.ActiveRole()
	if role != config.RoleYeet || rc.Effort != config.EffortXHigh {
		t.Fatalf("expected RoleYeet + EffortXHigh, got role=%s effort=%s", role, rc.Effort)
	}
	if rt.Supervisor().Config().Limits.SystemdMemoryMaxArg() != "50074M" {
		t.Fatalf("expected supervisor SystemdMemoryMaxArg=50074M, got %q", rt.Supervisor().Config().Limits.SystemdMemoryMaxArg())
	}
	sys := rt.ctxMgr.BuildSystemMessage()
	if !strings.Contains(sys, "Profile system instruction.") || !strings.Contains(sys, "Profile rule one.") || !strings.Contains(sys, "skill-creator") {
		t.Fatalf("expected profile prompt, rules, and auto_skill in BuildSystemMessage, got:\n%s", sys)
	}
}
