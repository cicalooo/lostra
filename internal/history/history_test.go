package history

import (
	"encoding/json"
	"strings"
	"testing"

	"lostra/internal/basalt"
	"lostra/internal/event"
)

type log struct{ evs []event.Envelope }

func (l *log) add(p any) int64 {
	var t event.Type
	switch p.(type) {
	case event.UserMessageP:
		t = event.UserMessage
	case event.AssistantMessageP:
		t = event.AssistantMessage
	case event.ToolResultP:
		t = event.ToolResult
	case event.CompactedP:
		t = event.Compacted
	case event.UndoneP:
		t = event.Undone
	}
	e := event.New("s", "t", t, p)
	e.Seq = int64(len(l.evs) + 1)
	l.evs = append(l.evs, e)
	return e.Seq
}

func call(id, name string) basalt.ToolCall {
	return basalt.ToolCall{ID: id, Type: "function", Function: basalt.FunctionCall{Name: name, Arguments: `{}`}}
}

func roles(ms []basalt.Message) string {
	var r []string
	for _, m := range ms {
		r = append(r, string(m.Role))
	}
	return strings.Join(r, ",")
}

func TestToolRoundTripAndDangling(t *testing.T) {
	var l log
	l.add(event.UserMessageP{Text: "go"})
	l.add(event.AssistantMessageP{Reasoning: "plan", ToolCalls: []basalt.ToolCall{call("a", "read"), call("b", "bash")}})
	l.add(event.ToolResultP{CallID: "a", Name: "read", Output: "file"})
	// b never returned (crash): projection must answer it
	ms := Project(l.evs, Options{KeepReasoning: true})
	if roles(ms) != "user,assistant,tool,tool" || ms[3].ToolCallID != "b" || !strings.Contains(ms[3].Text, "interrupted") {
		t.Fatalf("%s %+v", roles(ms), ms)
	}
	if ms[1].ReasoningContent != "plan" {
		t.Fatal("in-flight reasoning dropped")
	}
	l.add(event.UserMessageP{Text: "next"})
	ms = Project(l.evs, Options{KeepReasoning: true})
	if ms[1].ReasoningContent != "" {
		t.Fatal("reasoning of finished turns must be dropped")
	}
}

func TestOrphanResultIgnored(t *testing.T) {
	var l log
	l.add(event.UserMessageP{Text: "x"})
	l.add(event.ToolResultP{CallID: "zz", Name: "read"})
	if ms := Project(l.evs, Options{}); roles(ms) != "user" {
		t.Fatal(roles(ms))
	}
}

func TestCompactionAndUndo(t *testing.T) {
	var l log
	l.add(event.UserMessageP{Text: "one"})
	through := l.add(event.AssistantMessageP{Text: "a1"})
	l.add(event.UserMessageP{Text: "two"})
	l.add(event.AssistantMessageP{Text: "a2"})
	l.add(event.CompactedP{Summary: "did one", ThroughSeq: through})
	ms := Project(l.evs, Options{})
	if roles(ms) != "user,user,assistant" || !strings.Contains(ms[0].Text, "<"+HandoffTag+">") || ms[1].Text != "two" {
		t.Fatalf("%s %+v", roles(ms), ms)
	}
	before := l.add(event.UserMessageP{Text: "three"})
	l.add(event.AssistantMessageP{Text: "a3"})
	l.add(event.UndoneP{ToSeq: before - 1})
	ms = Project(l.evs, Options{})
	if roles(ms) != "user,user,assistant" {
		t.Fatalf("undo: %s", roles(ms))
	}
}

func TestMediaParts(t *testing.T) {
	var l log
	l.add(event.UserMessageP{Text: "", Attachments: []event.Attachment{{Kind: "image", Name: "x.png", MIME: "image/png", File: "f"}}})
	ms := Project(l.evs, Options{Media: func(event.Attachment) ([]byte, error) { return []byte{1, 2}, nil }})
	p := ms[0].Parts
	if len(p) != 2 || !strings.Contains(p[0].Text, "x.png") || p[1].ImageURL == nil || !strings.HasPrefix(p[1].ImageURL.URL, "data:image/png;base64,") {
		t.Fatalf("%+v", p)
	}
	// without a loader the text still goes through
	if ms := Project(l.evs, Options{}); ms[0].Parts != nil {
		t.Fatal("no loader: plain text")
	}
}

func TestPruneStubsBulkKeepsShape(t *testing.T) {
	big := strings.Repeat("line of code\n", 200)
	args, _ := json.Marshal(map[string]any{"path": "a.js", "content": big})
	edit, _ := json.Marshal(map[string]any{"path": "a.js", "ops": []any{map[string]any{"op": "replace", "start": "1:abc", "content": big}}})
	m := Prune(basalt.Message{Role: basalt.RoleAssistant, ReasoningContent: "long thought",
		ToolCalls: []basalt.ToolCall{{ID: "1", Function: basalt.FunctionCall{Name: "write", Arguments: string(args)}},
			{ID: "2", Function: basalt.FunctionCall{Name: "edit", Arguments: string(edit)}},
			{ID: "3", Function: basalt.FunctionCall{Name: "read", Arguments: `{"path":"a.js"}`}}}})
	if m.ReasoningContent != "" {
		t.Fatal("reasoning kept")
	}
	for _, tc := range m.ToolCalls[:2] {
		var v map[string]any
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &v); err != nil || len(tc.Function.Arguments) > 300 || v["path"] != "a.js" {
			t.Fatalf("%s args %q (%v)", tc.Function.Name, tc.Function.Arguments, err)
		}
	}
	if m.ToolCalls[2].Function.Arguments != `{"path":"a.js"}` {
		t.Fatal("small args changed")
	}
	out := Prune(basalt.Message{Role: basalt.RoleTool, Name: "read", Text: big})
	if !strings.HasPrefix(out.Text, "[output pruned") || !strings.Contains(out.Text, "201 lines") {
		t.Fatalf("%q", out.Text)
	}
	if p := Prune(out); p.Text != out.Text {
		t.Fatal("pruning a stub changed it")
	}
	if todo := Prune(basalt.Message{Role: basalt.RoleTool, Name: "todo", Text: big}); todo.Text != big {
		t.Fatal("todo pruned")
	}
}

func TestPlaceholdersAreRecognised(t *testing.T) {
	big := strings.Repeat("x = 1\n", 500)
	args, _ := json.Marshal(map[string]any{"path": "a.py", "content": big})
	cmd, _ := json.Marshal(map[string]any{"command": "cat > a.py <<'EOF'\n" + big + "EOF"})
	m := Prune(basalt.Message{Role: basalt.RoleAssistant, ToolCalls: []basalt.ToolCall{
		{Function: basalt.FunctionCall{Name: "write", Arguments: string(args)}},
		{Function: basalt.FunctionCall{Name: "bash", Arguments: string(cmd)}}}})
	var w, b map[string]string
	json.Unmarshal([]byte(m.ToolCalls[0].Function.Arguments), &w)
	json.Unmarshal([]byte(m.ToolCalls[1].Function.Arguments), &b)
	if !IsPlaceholder(w["content"]) || !IsPlaceholder(b["command"]) {
		t.Fatalf("stubs not recognised: %q / %q", w["content"], b["command"])
	}
	// real content that merely talks about placeholders is not one
	for _, s := range []string{big, "const contentStub = \"[placeholder: %d lines (%s) pruned from history to save context; the file has them. Never send a placeholder as content]\"\n",
		"x\n" + w["content"]} {
		if IsPlaceholder(s) {
			t.Fatalf("false positive: %.80q", s)
		}
	}
}
