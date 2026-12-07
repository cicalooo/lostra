package commands

import (
	"strings"
	"testing"
)

func TestRegistry(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range All() {
		for _, n := range append([]string{c.Name}, c.Aliases...) {
			if seen[n] {
				t.Errorf("duplicate command name %q", n)
			}
			seen[n] = true
		}
		if c.Help == "" || c.Run == nil {
			t.Errorf("/%s lacks help or run", c.Name)
		}
	}
	for _, alias := range []string{"q", "exit", "clear", "resume", "think", "?"} {
		if _, ok := Lookup(alias); !ok {
			t.Errorf("alias %q missing", alias)
		}
	}
	if !IsCommand("/undo") || !IsCommand("/effort high") || IsCommand("/nope") || IsCommand("undo") || IsCommand("/usr/bin/ls") {
		t.Fatal("IsCommand")
	}
	if cs := Complete("co"); len(cs) < 3 {
		t.Fatalf("complete co: %v", cs)
	}
}

func TestHelpHeadless(t *testing.T) {
	var out []string
	env := &Env{Say: func(_, text string) { out = append(out, text) }}
	if err := Run(env, "/help"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(out, "\n"), "/compact") {
		t.Fatalf("help: %v", out)
	}
	if err := Run(env, "/bogus"); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatal(err)
	}
}
