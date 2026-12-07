// Package config loads lostra v2 configuration.
//
// Layers, later wins: built-in defaults → user (~/.config/lostra/v2/config.yaml)
// → project (<workspace>/.lostra/config.yaml) → environment → CLI flags.
// Each layer is a YAML document unmarshalled onto the previous result, so a
// layer only overrides the keys it names. Files directly under
// ~/.config/lostra (config.yaml, profiles/) use another format and are never read.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the merged configuration.
type Config struct {
	// Engine names the active engine profile (engines/<name>.yaml).
	Engine      string            `yaml:"engine"`
	Agent       Agent             `yaml:"agent"`
	UI          UI                `yaml:"ui"`
	Permissions Permissions       `yaml:"permissions"`
	Sessions    Sessions          `yaml:"sessions"`
	Roles       map[string]Role   `yaml:"roles"`
	MCP         MCP               `yaml:"mcp"`
	LSP         LSP               `yaml:"lsp"`
	Web         Web               `yaml:"web"`
	Env         map[string]string `yaml:"env"` // extra env for bash tool

	// Resolved at load time, not from YAML.
	Workspace string   `yaml:"-"`
	Sources   []string `yaml:"-"` // files that contributed, in order
}

// Agent tunes the turn loop.
type Agent struct {
	Role            string   `yaml:"role"`              // default role
	MaxSteps        int      `yaml:"max_steps"`         // tool round-trips per turn
	CompactAt       float64  `yaml:"compact_at"`        // fraction of context that triggers auto-compaction
	CompactTarget   float64  `yaml:"compact_target"`    // fraction to aim for after compaction
	KeepTurns       int      `yaml:"keep_turns"`        // recent user turns kept verbatim
	MaxTokens       int      `yaml:"max_tokens"`        // answer cap per request (0 = rest of context)
	BashTimeout     Duration `yaml:"bash_timeout"`      // default bash tool timeout
	ToolOutputLimit int      `yaml:"tool_output_limit"` // bytes of tool output sent back to the model
	// ThinkingBudget caps thinking tokens per request by effort (0 or absent
	// = no cap). A step that thinks past it is made to answer.
	ThinkingBudget   map[string]int `yaml:"thinking_budget"`
	Rules            []string       `yaml:"rules"` // extra rule files to load
	DisableRuleFiles bool           `yaml:"disable_rule_files"`
	// DisableSyntaxCheck turns off the parse check (node --check, gofmt -e,
	// python ast, bash -n, JSON/YAML) that follows every edit and write.
	DisableSyntaxCheck bool `yaml:"disable_syntax_check"`
}

// UI tunes the terminal client.
type UI struct {
	Theme         string `yaml:"theme"` // dark | light
	FPS           int    `yaml:"fps"`
	ShowReasoning bool   `yaml:"show_reasoning"`
	DiffStyle     string `yaml:"diff_style"` // unified | split
	Mouse         bool   `yaml:"mouse"`
	// Images selects how image previews are drawn: auto (Kitty graphics
	// when the terminal supports it, else blocks) | kitty | blocks | off.
	Images string `yaml:"images"`
}

// Permissions maps tool rules to actions. Patterns are "tool" or "tool(glob)".
type Permissions struct {
	Default string   `yaml:"default"` // ask | allow | deny for mutating tools
	Allow   []string `yaml:"allow"`
	Ask     []string `yaml:"ask"`
	Deny    []string `yaml:"deny"`
	// ReviewEdits shows an inline diff before edit/write apply.
	ReviewEdits bool `yaml:"review_edits"`
}

// Sessions controls storage.
type Sessions struct {
	Dir      string `yaml:"dir"`     // default $XDG_STATE_HOME/lostra
	Encrypt  bool   `yaml:"encrypt"` // AES-256-GCM at rest
	KeyFile  string `yaml:"key_file"`
	AutoName bool   `yaml:"auto_name"`
}

// Role is a preset: tool allowlist, reasoning effort, sampling, extra prompt.
type Role struct {
	Description string   `yaml:"description"`
	Tools       []string `yaml:"tools"` // empty = all
	ReadOnly    bool     `yaml:"read_only"`
	// FullAccess runs every tool call without asking: ask rules, the default
	// policy and edit review are skipped. Deny rules still apply.
	FullAccess  bool     `yaml:"full_access"`
	Effort      string   `yaml:"effort"`
	Temperature *float64 `yaml:"temperature"`
	TopP        *float64 `yaml:"top_p"`
	TopK        *int     `yaml:"top_k"`
	Prompt      string   `yaml:"prompt"`
}

// MCP lists Model Context Protocol servers.
type MCP struct {
	Servers map[string]MCPServer `yaml:"servers"`
}

// MCPServer is one stdio MCP server.
type MCPServer struct {
	Command string            `yaml:"command"`
	Args    []string          `yaml:"args"`
	Env     map[string]string `yaml:"env"`
	Enabled *bool             `yaml:"enabled"`
}

// On reports whether the server is enabled (default true).
func (s MCPServer) On() bool { return s.Enabled == nil || *s.Enabled }

// LSP maps file extensions to language servers.
type LSP struct {
	Enabled bool                 `yaml:"enabled"`
	Servers map[string]LSPServer `yaml:"servers"`
}

// LSPServer launches one language server.
type LSPServer struct {
	Command    string   `yaml:"command"`
	Args       []string `yaml:"args"`
	Extensions []string `yaml:"extensions"`
}

// Web configures the web reader tools.
type Web struct {
	Enabled      bool     `yaml:"enabled"`
	FirecrawlURL string   `yaml:"firecrawl_url"`
	SearchURL    string   `yaml:"search_url"` // SearXNG-compatible JSON endpoint
	Timeout      Duration `yaml:"timeout"`
	MaxBytes     int      `yaml:"max_bytes"`
}

// Duration is a time.Duration that unmarshals from "30s"-style strings.
type Duration time.Duration

// UnmarshalYAML parses a Go duration string.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

// MarshalYAML prints the duration as a string.
func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

// D returns the time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Defaults returns the built-in configuration.
func Defaults() Config {
	return Config{
		Agent: Agent{
			Role:            "build",
			MaxSteps:        64,
			CompactAt:       0.75,
			CompactTarget:   0.45,
			KeepTurns:       2,
			BashTimeout:     Duration(2 * time.Minute),
			ToolOutputLimit: 16 * 1024,
			ThinkingBudget:  map[string]int{"low": 2048, "medium": 8192, "high": 16384, "xhigh": 32768},
		},
		UI:          UI{Theme: "dark", FPS: 60, ShowReasoning: true, DiffStyle: "unified", Mouse: true, Images: "auto"},
		Permissions: Permissions{Default: "ask", ReviewEdits: true},
		Sessions:    Sessions{AutoName: true},
		Roles:       DefaultRoles(),
		Web:         Web{Timeout: Duration(20 * time.Second), MaxBytes: 256 * 1024},
	}
}

// DefaultRoles are the built-in role presets.
func DefaultRoles() map[string]Role {
	return map[string]Role{
		"build": {Description: "full agent: read, edit, run", Effort: "medium"},
		"plan": {Description: "read-only analysis and planning", ReadOnly: true, Effort: "high",
			Prompt: "You are in plan mode. Investigate and propose a plan; do not modify files."},
		"explore": {Description: "fast read-only search subagent", ReadOnly: true, Effort: "low",
			Tools: []string{"read", "glob", "grep", "ast_search"}},
		"chat": {Description: "conversation without tools", Effort: "none", Tools: []string{"-"}},
		"yeet": {Description: "full access: every tool call runs without asking (deny rules still apply)",
			Effort: "medium", FullAccess: true},
	}
}

// Dirs are lostra's filesystem locations.
type Dirs struct {
	Config string // ~/.config/lostra/v2
	State  string // ~/.local/state/lostra
}

// DefaultDirs resolves XDG locations (LOSTRA_CONFIG_DIR / LOSTRA_STATE_DIR override).
func DefaultDirs() Dirs {
	home, _ := os.UserHomeDir()
	cfg := os.Getenv("LOSTRA_CONFIG_DIR")
	if cfg == "" {
		base := os.Getenv("XDG_CONFIG_HOME")
		if base == "" {
			base = filepath.Join(home, ".config")
		}
		cfg = filepath.Join(base, "lostra", "v2")
	}
	st := os.Getenv("LOSTRA_STATE_DIR")
	if st == "" {
		base := os.Getenv("XDG_STATE_HOME")
		if base == "" {
			base = filepath.Join(home, ".local", "state")
		}
		st = filepath.Join(base, "lostra")
	}
	return Dirs{Config: cfg, State: st}
}

// Load merges defaults, user, project and env layers for workspace ws.
func Load(dirs Dirs, ws string) (Config, error) {
	c := Defaults()
	c.Workspace = ws
	for _, p := range []string{
		filepath.Join(dirs.Config, "config.yaml"),
		filepath.Join(ws, ".lostra", "config.yaml"),
	} {
		ok, err := overlayFile(&c, p)
		if err != nil {
			return c, err
		}
		if ok {
			c.Sources = append(c.Sources, p)
		}
	}
	if v := os.Getenv("LOSTRA_ENGINE"); v != "" {
		c.Engine = v
	}
	if v := os.Getenv("LOSTRA_ROLE"); v != "" {
		c.Agent.Role = v
	}
	if c.Sessions.Dir == "" {
		c.Sessions.Dir = dirs.State
	}
	if c.Sessions.KeyFile == "" {
		c.Sessions.KeyFile = filepath.Join(dirs.Config, "session.key")
	}
	return c, c.Validate()
}

func overlayFile(c *Config, path string) (bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := yaml.Unmarshal(data, c); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	return true, nil
}

// Validate checks value ranges.
func (c Config) Validate() error {
	var errs []error
	if c.Agent.CompactAt <= 0 || c.Agent.CompactAt > 1 {
		errs = append(errs, fmt.Errorf("agent.compact_at must be in (0,1], got %v", c.Agent.CompactAt))
	}
	if c.Agent.CompactTarget <= 0 || c.Agent.CompactTarget >= c.Agent.CompactAt {
		errs = append(errs, fmt.Errorf("agent.compact_target must be in (0, compact_at), got %v", c.Agent.CompactTarget))
	}
	switch c.Permissions.Default {
	case "ask", "allow", "deny":
	default:
		errs = append(errs, fmt.Errorf("permissions.default must be ask|allow|deny, got %q", c.Permissions.Default))
	}
	if _, ok := c.Roles[c.Agent.Role]; !ok {
		errs = append(errs, fmt.Errorf("agent.role %q is not a defined role", c.Agent.Role))
	}
	switch c.UI.DiffStyle {
	case "unified", "split":
	default:
		errs = append(errs, fmt.Errorf("ui.diff_style must be unified|split, got %q", c.UI.DiffStyle))
	}
	switch c.UI.Images {
	case "", "auto", "kitty", "blocks", "off":
	default:
		errs = append(errs, fmt.Errorf("ui.images must be auto|kitty|blocks|off, got %q", c.UI.Images))
	}
	return errors.Join(errs...)
}
