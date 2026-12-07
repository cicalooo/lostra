package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Todo keeps the model's plan for a multi-step task. The list lives in the
// conversation itself (the newest todo result is the current plan): pruning
// never stubs it and a compaction carries it over verbatim, so the plan
// outlasts the context it was made in.
type Todo struct{}

func (Todo) Name() string   { return "todo" }
func (Todo) ReadOnly() bool { return true }
func (Todo) Description() string {
	return "Write your plan for a task with several steps as a checklist, and send the whole list again whenever an item " +
		"starts or finishes (exactly one in_progress). The newest list survives context pruning and compaction, so it is " +
		"how you keep your place in a long task. Skip it for small tasks."
}
func (Todo) Schema() json.RawMessage {
	return schema(`"items":{"type":"array","items":{"type":"object","properties":{`+
		`"text":{"type":"string"},"status":{"type":"string","enum":["pending","in_progress","done"]}},"required":["text","status"]}}`, "items")
}

// TodoItem is one plan entry.
type TodoItem struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

func (Todo) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Items []TodoItem `json:"items"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	if len(a.Items) == 0 {
		return Errorf("items is required: the whole list, every time"), nil
	}
	return Result{Output: RenderTodo(a.Items)}, nil
}

// RenderTodo formats a plan as a checklist with a progress line.
func RenderTodo(items []TodoItem) string {
	var b strings.Builder
	done, active := 0, 0
	for _, it := range items {
		mark := "[ ]"
		switch it.Status {
		case "done":
			mark = "[x]"
			done++
		case "in_progress":
			mark = "[>]"
			active++
		}
		fmt.Fprintf(&b, "%s %s\n", mark, strings.TrimSpace(it.Text))
	}
	head := fmt.Sprintf("plan: %d/%d done", done, len(items))
	switch {
	case done == len(items):
		head += ". All done: verify the result, then give the user your summary."
	case active == 0:
		head += ". Mark the item you work on next in_progress."
	case active > 1:
		head += ". Keep one item in_progress at a time."
	}
	return head + "\n" + b.String()
}
