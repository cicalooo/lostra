package checkpoint

import (
	"os"
	"path/filepath"
	"testing"

	"lostra/internal/event"
	"lostra/internal/state"
)

func TestShadowCheckpointsUndoAndGitCleanliness(t *testing.T) {
	ws := t.TempDir()
	chkDir := filepath.Join(t.TempDir(), "checkpoints")

	// Create a fake .git directory to ensure shadow checkpoints never touch it.
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(ws, "app.txt")
	if err := os.WriteFile(target, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(ws, chkDir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Batch 1: snapshot existing app.txt and non-existent newfile.txt.
	_, err = mgr.Create("ses_1", "trn_1", 5, "batch 1", []string{"app.txt", "newfile.txt"})
	if err != nil {
		t.Fatalf("Create batch 1: %v", err)
	}
	_ = os.WriteFile(target, []byte("v2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "newfile.txt"), []byte("created\n"), 0o644)

	// Batch 2: snapshot v2.
	_, err = mgr.Create("ses_1", "trn_2", 9, "batch 2", []string{"app.txt"})
	if err != nil {
		t.Fatalf("Create batch 2: %v", err)
	}
	_ = os.WriteFile(target, []byte("v3\n"), 0o644)

	// Undo batch 2 -> app.txt returns to v2.
	res2, err := mgr.UndoLatest()
	if err != nil {
		t.Fatalf("UndoLatest 2: %v", err)
	}
	if len(res2.RestoredFiles) != 1 || res2.RestoredFiles[0] != "app.txt" {
		t.Fatalf("unexpected res2: %+v", res2)
	}
	got2, _ := os.ReadFile(target)
	if string(got2) != "v2\n" {
		t.Fatalf("after undo 2, app.txt = %q, want v2", got2)
	}

	// Undo batch 1 -> app.txt returns to v1 and newfile.txt is removed.
	res1, err := mgr.UndoLatest()
	if err != nil {
		t.Fatalf("UndoLatest 1: %v", err)
	}
	if len(res1.RemovedFiles) != 1 || res1.RemovedFiles[0] != "newfile.txt" {
		t.Fatalf("unexpected res1: %+v", res1)
	}
	got1, _ := os.ReadFile(target)
	if string(got1) != "v1\n" {
		t.Fatalf("after undo 1, app.txt = %q, want v1", got1)
	}
	if _, err := os.Stat(filepath.Join(ws, "newfile.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected newfile.txt to be removed on undo, stat err=%v", err)
	}

	// Verify .git was never modified.
	gitEntries, _ := os.ReadDir(filepath.Join(ws, ".git"))
	if len(gitEntries) != 1 || gitEntries[0].Name() != "HEAD" {
		t.Fatalf(".git directory polluted: %+v", gitEntries)
	}
}

func TestForkSessionStateAndWorkspaceRestoration(t *testing.T) {
	ws := t.TempDir()
	sessionsRoot := t.TempDir()
	srcSessionDir := filepath.Join(sessionsRoot, "ses_src")
	dstSessionDir := filepath.Join(sessionsRoot, "ses_forked")
	srcEvents := filepath.Join(srcSessionDir, "events.ndjson")
	srcChkDir := filepath.Join(srcSessionDir, "checkpoints")

	store, err := event.OpenStore(srcEvents)
	if err != nil {
		t.Fatal(err)
	}

	filePath := filepath.Join(ws, "code.go")
	_ = os.WriteFile(filePath, []byte("package main\n// v1\n"), 0o644)

	mgr, err := NewManager(ws, srcChkDir)
	if err != nil {
		t.Fatal(err)
	}

	// Seq 1: session_started, Seq 2: user_msg (turn 1).
	e1, _ := event.NewEnvelope("ses_src", "", event.TypeSessionStarted, event.SessionStartedPayload{CWD: ws, Role: "build"})
	c1, _ := store.Append(e1)
	e2, _ := event.NewEnvelope("ses_src", "trn_1", event.TypeUserMsg, event.UserMsgPayload{Text: "turn 1", Role: "build"})
	c2, _ := store.Append(e2)

	// Checkpoint at seq 2 before mutating to v2.
	man1, err := mgr.Create("ses_src", "trn_1", c2.Seq, "to v2", []string{"code.go"})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filePath, []byte("package main\n// v2\n"), 0o644)

	// Seq 3: turn 2 user_msg (after fork point).
	e3, _ := event.NewEnvelope("ses_src", "trn_2", event.TypeUserMsg, event.UserMsgPayload{Text: "turn 2", Role: "build"})
	_, _ = store.Append(e3)
	_ = store.Close()

	// Fork at seq 2 (man1.CheckpointID) -> workspace reverts to v1 and turn 2 is excluded.
	meta, err := ForkSession(srcEvents, srcChkDir, dstSessionDir, "ses_forked", "ses_src", c1.Seq+1, man1.CheckpointID, ws)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if meta.ForkedAtSeq != 2 {
		t.Fatalf("ForkedAtSeq = %d, want 2", meta.ForkedAtSeq)
	}

	gotBytes, _ := os.ReadFile(filePath)
	if string(gotBytes) != "package main\n// v1\n" {
		t.Fatalf("workspace after fork = %q, want v1", gotBytes)
	}

	// Replay forked session log and verify state matches fork point + ParentSessionID.
	f, err := os.Open(filepath.Join(dstSessionDir, "events.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	st := state.NewSessionState()
	if err := event.Replay(f, st.Apply); err != nil {
		t.Fatalf("Replay forked: %v", err)
	}
	if st.TurnCount != 1 || st.ParentSessionID != "ses_src" || st.SessionID != "ses_forked" {
		t.Fatalf("unexpected forked SessionState: turns=%d parent=%s sid=%s", st.TurnCount, st.ParentSessionID, st.SessionID)
	}
}
