package runtime

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"lostra/internal/llm"
)

type loopGuardAction int

const (
	loopContinue loopGuardAction = iota
	loopNudge
	loopAbort
)

const (
	maxConsecutiveIdenticalToolCalls = 5
	nudgeIdenticalToolCalls          = 3
	maxConsecutiveErrorToolSteps     = 8
	nudgeConsecutiveErrorToolSteps   = 4
	maxTwoStepOscillationCycles      = 3
	nudgeTwoStepOscillationCycles    = 2
)

// toolLoopGuard detects degenerate non-productive tool-call loops (identical
// repeated calls, consecutive tool errors, or A->B->A->B oscillation without
// forward state mutations) while permitting arbitrarily long productive runs.
type toolLoopGuard struct {
	lastSig               string
	consecutiveRepeats    int
	recentSigs            []string
	consecutiveErrorSteps int
}

func (g *toolLoopGuard) Record(calls []llm.ToolCall, anyMutatedOK, allFailed bool) (loopGuardAction, string) {
	if len(calls) == 0 {
		return loopContinue, ""
	}

	if allFailed {
		g.consecutiveErrorSteps++
	} else {
		g.consecutiveErrorSteps = 0
	}

	sig := canonicalToolBatchSig(calls)
	if sig == g.lastSig {
		g.consecutiveRepeats++
	} else {
		g.lastSig = sig
		g.consecutiveRepeats = 1
	}

	if anyMutatedOK {
		g.recentSigs = nil
	} else {
		g.recentSigs = append(g.recentSigs, sig)
		if len(g.recentSigs) > 8 {
			g.recentSigs = g.recentSigs[len(g.recentSigs)-8:]
		}
	}

	oscCycles := twoStepOscillationCycles(g.recentSigs)

	switch {
	case g.consecutiveRepeats >= maxConsecutiveIdenticalToolCalls:
		return loopAbort, fmt.Sprintf("repeated identical tool call %d times", g.consecutiveRepeats)
	case g.consecutiveErrorSteps >= maxConsecutiveErrorToolSteps:
		return loopAbort, fmt.Sprintf("%d consecutive failing tool steps", g.consecutiveErrorSteps)
	case oscCycles >= maxTwoStepOscillationCycles:
		return loopAbort, "repeated 2-step tool oscillation"
	case g.consecutiveRepeats >= nudgeIdenticalToolCalls:
		return loopNudge, "Repeated identical tool call detected. Change approach, inspect a different target, or summarize what is blocking progress."
	case g.consecutiveErrorSteps >= nudgeConsecutiveErrorToolSteps:
		return loopNudge, "Multiple consecutive tool calls failed. Re-check arguments/paths or explain the blocker instead of repeating failing calls."
	case oscCycles >= nudgeTwoStepOscillationCycles:
		return loopNudge, "Repeated alternating tool calls detected without progress. Change approach or provide your answer."
	default:
		return loopContinue, ""
	}
}

func twoStepOscillationCycles(sigs []string) int {
	n := len(sigs)
	if n < 4 {
		return 0
	}
	a := sigs[n-1]
	b := sigs[n-2]
	if a == b {
		return 0
	}
	if n >= 6 && sigs[n-3] == a && sigs[n-4] == b && sigs[n-5] == a && sigs[n-6] == b {
		return 3
	}
	if sigs[n-3] == a && sigs[n-4] == b {
		return 2
	}
	return 0
}

func canonicalToolBatchSig(calls []llm.ToolCall) string {
	var b strings.Builder
	for i, tc := range calls {
		if i > 0 {
			b.WriteByte('|')
		}
		b.WriteString(tc.Name)
		b.WriteByte(':')
		if len(tc.Arguments) > 0 {
			keys := make([]string, 0, len(tc.Arguments))
			for k := range tc.Arguments {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			b.WriteByte('{')
			for ki, k := range keys {
				if ki > 0 {
					b.WriteByte(',')
				}
				kb, _ := json.Marshal(k)
				vb, _ := json.Marshal(tc.Arguments[k])
				b.Write(kb)
				b.WriteByte(':')
				b.Write(vb)
			}
			b.WriteByte('}')
		} else if tc.RawArgs != "" {
			b.WriteString(strings.TrimSpace(tc.RawArgs))
		} else {
			b.WriteString("{}")
		}
	}
	return b.String()
}
