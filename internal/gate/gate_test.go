package gate

import (
	"context"
	"testing"

	"lostra/internal/config"
)

func TestRules(t *testing.T) {
	g, err := New(config.Permissions{Default: "ask",
		Allow: []string{"bash(go test *)", "edit(internal/**)"},
		Deny:  []string{"bash(rm -rf *)", "write(.env)"}})
	if err != nil {
		t.Fatal(err)
	}
	asked := 0
	g.SetPrompter(func(ctx context.Context, r Request, s string) (Answer, error) {
		asked++
		return Answer{Allow: true, Always: true}, nil
	})
	ctx := context.Background()
	cases := []struct {
		r     Request
		allow bool
		asks  int
	}{
		{Request{Tool: "bash", Target: "go test ./..."}, true, 0},
		{Request{Tool: "bash", Target: "go test"}, true, 0},
		{Request{Tool: "bash", Target: "rm -rf /"}, false, 0},
		{Request{Tool: "edit", Target: "internal/a/b.go"}, true, 0},
		{Request{Tool: "write", Target: ".env"}, false, 0},
		{Request{Tool: "read", Target: "x", ReadOnly: true}, true, 0},
		{Request{Tool: "bash", Target: "make build"}, true, 1},
		{Request{Tool: "bash", Target: "make build -j8"}, true, 0}, // covered by the session grant
	}
	for i, c := range cases {
		before := asked
		a, err := g.Check(ctx, c.r)
		if err != nil || a.Allow != c.allow || asked-before != c.asks {
			t.Errorf("case %d %+v: allow=%v asks=%d err=%v", i, c.r, a.Allow, asked-before, err)
		}
	}
	if got := g.Grants(); len(got) != 1 || got[0] != "bash(make build *)" {
		t.Fatalf("grants %v", got)
	}
}

func TestDiffReviewAlwaysPrompts(t *testing.T) {
	g, _ := New(config.Permissions{Default: "allow", ReviewEdits: true})
	asked := false
	g.SetPrompter(func(ctx context.Context, r Request, s string) (Answer, error) {
		asked = true
		return Answer{Allow: true, Hunks: map[int]bool{0: true}}, nil
	})
	a, _ := g.Check(context.Background(), Request{Tool: "edit", Target: "a.go", Diff: "--- a\n"})
	if !asked || !a.Allow || !a.Hunks[0] {
		t.Fatalf("asked=%v a=%+v", asked, a)
	}
	g.SetAuto(true)
	asked = false
	if a, _ := g.Check(context.Background(), Request{Tool: "edit", Target: "a.go", Diff: "--- a\n"}); asked || !a.Allow {
		t.Fatal("auto mode must not prompt")
	}
}
