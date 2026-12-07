// Package gate decides whether a tool call may run: static allow/ask/deny
// rules, session grants from "always allow" answers, and an interactive
// prompter for everything else.
package gate

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"lostra/internal/config"
)

// Request describes a tool call awaiting permission.
type Request struct {
	Tool     string
	Target   string // file path (workspace-relative) or shell command
	Summary  string
	Diff     string
	Hunks    []string
	ReadOnly bool
}

// Answer is the user's (or a rule's) decision.
type Answer struct {
	Allow    bool
	Always   bool         // grant Pattern for the rest of the session
	Hunks    map[int]bool // for diffs: accepted hunk indexes (nil = all)
	Feedback string       // reason given on denial, passed to the model
	ByRule   string       // rule that decided, if any
}

// Prompter asks the user. It must return when ctx ends.
type Prompter func(ctx context.Context, r Request, suggested string) (Answer, error)

// ErrDenied is returned for denied calls.
var ErrDenied = errors.New("denied")

// Gate holds rules and session grants.
type Gate struct {
	mu       sync.Mutex
	def      string
	allow    []rule
	ask      []rule
	deny     []rule
	session  []rule
	review   bool
	prompter Prompter
	auto     bool // approve everything not denied (headless --yes)
	full     bool // full access (yeet): like auto, and ask rules are skipped too
}

type rule struct {
	src  string
	tool string
	re   *regexp.Regexp // nil = any target
}

// New builds a gate from config.
func New(p config.Permissions) (*Gate, error) {
	g := &Gate{def: p.Default, review: p.ReviewEdits}
	var err error
	if g.allow, err = parseRules(p.Allow); err != nil {
		return nil, err
	}
	if g.ask, err = parseRules(p.Ask); err != nil {
		return nil, err
	}
	if g.deny, err = parseRules(p.Deny); err != nil {
		return nil, err
	}
	return g, nil
}

// SetPrompter installs the interactive prompter.
func (g *Gate) SetPrompter(p Prompter) { g.mu.Lock(); g.prompter = p; g.mu.Unlock() }

// SetAuto approves every call not denied by a rule (headless --yes).
func (g *Gate) SetAuto(v bool) { g.mu.Lock(); g.auto = v; g.mu.Unlock() }

// SetFullAccess turns full access (the yeet role) on or off: every call not
// denied by a rule runs without asking, ask rules and edit review included.
func (g *Gate) SetFullAccess(v bool) { g.mu.Lock(); g.full = v; g.mu.Unlock() }

// FullAccess reports whether full access is on.
func (g *Gate) FullAccess() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.full }

// ReviewEdits reports whether edits should show a diff for approval.
func (g *Gate) ReviewEdits() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.review && !g.auto && !g.full
}

// Grant adds a session rule (e.g. from "always allow").
func (g *Gate) Grant(pattern string) error {
	rs, err := parseRules([]string{pattern})
	if err != nil {
		return err
	}
	g.mu.Lock()
	g.session = append(g.session, rs...)
	g.mu.Unlock()
	return nil
}

// Grants lists session rules.
func (g *Gate) Grants() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, r := range g.session {
		out = append(out, r.src)
	}
	return out
}

// Check decides r. With a diff to review, the prompter is asked even when a
// rule allows the call, unless the call is fully auto-approved.
func (g *Gate) Check(ctx context.Context, r Request) (Answer, error) {
	g.mu.Lock()
	deny, ask, allow, session := match(g.deny, r), match(g.ask, r), match(g.allow, r), match(g.session, r)
	def, prompter, auto, review, full := g.def, g.prompter, g.auto, g.review, g.full
	g.mu.Unlock()

	if deny != "" {
		return Answer{Allow: false, ByRule: deny, Feedback: "denied by rule " + deny}, nil
	}
	if full {
		return Answer{Allow: true, ByRule: "yeet"}, nil
	}
	needDiff := review && r.Diff != "" && !auto
	if ask == "" && !needDiff {
		switch {
		case allow != "":
			return Answer{Allow: true, ByRule: allow}, nil
		case session != "":
			return Answer{Allow: true, ByRule: session}, nil
		case r.ReadOnly:
			return Answer{Allow: true, ByRule: "read-only"}, nil
		case auto:
			return Answer{Allow: true, ByRule: "auto"}, nil
		case def == "allow":
			return Answer{Allow: true, ByRule: "default"}, nil
		case def == "deny":
			return Answer{Allow: false, ByRule: "default", Feedback: "denied by default policy"}, nil
		}
	}
	if auto && ask == "" {
		return Answer{Allow: true, ByRule: "auto"}, nil
	}
	if prompter == nil {
		return Answer{Allow: false, Feedback: "no interactive approval available"}, nil
	}
	a, err := prompter(ctx, r, Suggest(r))
	if err != nil {
		return Answer{}, err
	}
	if a.Allow && a.Always {
		_ = g.Grant(Suggest(r))
	}
	return a, nil
}

// Suggest proposes an "always allow" pattern for r: the command's first word
// for bash, the file's directory for path tools.
func Suggest(r Request) string {
	if r.Tool == "bash" {
		fields := strings.Fields(r.Target)
		if len(fields) == 0 {
			return "bash"
		}
		prefix := fields[0]
		if len(fields) > 1 && (prefix == "go" || prefix == "git" || prefix == "npm" || prefix == "cargo" || prefix == "make") {
			prefix += " " + fields[1]
		}
		return "bash(" + prefix + " *)"
	}
	if r.Target == "" {
		return r.Tool
	}
	dir := filepath.Dir(r.Target)
	if dir == "." {
		return r.Tool + "(*)"
	}
	return r.Tool + "(" + dir + "/**)"
}

func match(rules []rule, r Request) string {
	for _, x := range rules {
		if x.tool != r.Tool && x.tool != "*" {
			continue
		}
		if x.re == nil || x.re.MatchString(r.Target) {
			return x.src
		}
	}
	return ""
}

func parseRules(src []string) ([]rule, error) {
	var out []rule
	for _, s := range src {
		s = strings.TrimSpace(s)
		tool, pat, has := strings.Cut(s, "(")
		r := rule{src: s, tool: strings.TrimSpace(tool)}
		if has {
			pat = strings.TrimSuffix(pat, ")")
			re, err := globRegexp(pat, r.tool == "bash")
			if err != nil {
				return nil, err
			}
			r.re = re
		}
		out = append(out, r)
	}
	return out, nil
}

// globRegexp converts a glob to a regexp. For paths, * stops at / and **
// crosses directories; for commands, * matches anything.
func globRegexp(p string, command bool) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '*' && i+1 < len(p) && p[i+1] == '*':
			b.WriteString(".*")
			i++
			if i+1 < len(p) && p[i+1] == '/' {
				i++
				b.WriteString("/?")
			}
		case c == '*':
			if command {
				b.WriteString(".*")
			} else {
				b.WriteString("[^/]*")
			}
		case c == '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	if command {
		// "git status *" also matches bare "git status"
		s := b.String()
		if strings.HasSuffix(s, " .*") {
			s = strings.TrimSuffix(s, " .*") + "( .*)?"
		}
		return regexp.Compile(s + "$")
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
