// Package prompt assembles the system prompt: base instructions, environment,
// role, workspace rules, the skill catalog and pinned files. Stable parts come
// first so Basalt's prefix cache can reuse them across requests.
package prompt

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"lostra/internal/hashline"
)

// RuleFiles are discovered in the workspace root, in this order.
var RuleFiles = []string{"AGENTS.md", "CLAUDE.md", ".lostra/RULES.md", ".cursorrules"}

const maxRuleBytes = 32 * 1024
const maxPillBytes = 64 * 1024

// Rule is one loaded rules file.
type Rule struct {
	Path    string
	Content string
}

// LoadRules reads workspace rule files plus extra paths and the user-global rules file.
func LoadRules(ws, userDir string, extra []string, disableWorkspace bool) []Rule {
	var paths []string
	if userDir != "" {
		paths = append(paths, filepath.Join(userDir, "RULES.md"))
	}
	if !disableWorkspace {
		for _, f := range RuleFiles {
			paths = append(paths, filepath.Join(ws, f))
		}
	}
	for _, p := range extra {
		if !filepath.IsAbs(p) {
			p = filepath.Join(ws, p)
		}
		paths = append(paths, p)
	}
	var out []Rule
	seen := map[string]bool{}
	for _, p := range paths {
		real, err := filepath.EvalSymlinks(p)
		if err != nil || seen[real] {
			continue
		}
		seen[real] = true
		b, err := os.ReadFile(p)
		if err != nil || len(strings.TrimSpace(string(b))) == 0 {
			continue
		}
		if len(b) > maxRuleBytes {
			b = append(b[:maxRuleBytes], []byte("\n… [truncated]")...)
		}
		out = append(out, Rule{Path: p, Content: string(b)})
	}
	return out
}

// Skill is a reusable instruction pack (SKILL.md with name/description frontmatter).
type Skill struct {
	Name        string
	Description string
	Path        string
}

// Body returns the skill's instructions without frontmatter.
func (s Skill) Body() (string, error) {
	b, err := os.ReadFile(s.Path)
	if err != nil {
		return "", err
	}
	_, body := frontmatter(string(b))
	return body, nil
}

// SkillDirs are searched for <name>/SKILL.md, later dirs override earlier ones.
func SkillDirs(ws, userDir string) []string {
	return []string{filepath.Join(userDir, "skills"), filepath.Join(ws, ".agents", "skills"), filepath.Join(ws, ".lostra", "skills")}
}

// LoadSkills discovers skills.
func LoadSkills(dirs []string) []Skill {
	by := map[string]Skill{}
	for _, d := range dirs {
		ents, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if !e.IsDir() {
				continue
			}
			p := filepath.Join(d, e.Name(), "SKILL.md")
			b, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			fm, body := frontmatter(string(b))
			s := Skill{Name: fm["name"], Description: fm["description"], Path: p}
			if s.Name == "" {
				s.Name = e.Name()
			}
			if s.Description == "" {
				s.Description = firstLine(body)
			}
			by[s.Name] = s
		}
	}
	out := make([]Skill, 0, len(by))
	for _, s := range by {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func frontmatter(s string) (map[string]string, string) {
	fm := map[string]string{}
	if !strings.HasPrefix(s, "---\n") {
		return fm, s
	}
	end := strings.Index(s[4:], "\n---")
	if end < 0 {
		return fm, s
	}
	sc := bufio.NewScanner(strings.NewReader(s[4 : 4+end]))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if ok {
			fm[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	body := s[4+end+4:]
	return fm, strings.TrimLeft(body, "\n")
}

func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(strings.TrimLeft(l, "# "))
		if l != "" {
			if len(l) > 120 {
				l = l[:120] + "…"
			}
			return l
		}
	}
	return ""
}

// Input is everything the system prompt is built from.
type Input struct {
	Workspace  string
	Model      string
	Role       string
	RolePrompt string
	Rules      []Rule
	Skills     []Skill
	Pills      []string // workspace-relative paths
	Tools      []string
	Media      []string // accepted input modalities
}

const base = `You are lostra, a coding agent running in the user's terminal on a local model.

How to work:
- Look before you change: read files, search with grep/glob, then edit. Several independent read-only tool calls can go in one step.
- Big files: get an outline first (grep for function, class or section headers), then read only the ranges you need. Reads come in pages; continue from the offset in the footer.
- Your context is limited. As it fills, old tool output, big contents of old tool calls and your earlier thinking are pruned into short placeholders (never copy one as content); your visible messages, the calls themselves and the todo list stay. Note key facts and decisions in a sentence or two as you go, and keep work in files rather than in your head.
- When a tool is denied, do not retry it unchanged; follow the user's feedback.
- Never invent file contents, command output or test results.`

// editing is added when the role can change files.
const editing = `
- Change files with ` + "`edit`" + `: N:hhh anchors from ` + "`read`" + `, or old_string/new_string for an exact unique snippet. If an edit fails, re-read the lines it shows and retry; do not switch to editing through the shell (sed -i, python, heredocs).
- Build big things in pieces. Write a large new file in parts: the first with ` + "`write`" + `, each next section with ` + "`write`" + ` and append: true, reading the reference code you need just before each section. Do not read everything first and write it all at the end, and do not build files with shell heredocs (write and edit check the syntax).
- Verify as you go: edit and write report a syntax check for common languages; after changing code, run the relevant build or tests with ` + "`bash`" + `.`

// planning is added when the todo tool is available.
const planning = `
- For a task with several steps, plan it with ` + "`todo`" + ` and update the list as items start and finish.`

const closing = `
- Keep going until the task is done or you need a decision from the user. Then answer briefly: what changed (files), how you verified it, what is left.
- Keep answers short and concrete; use Markdown. Reference code as path:line.`

// Build renders the system prompt.
func Build(in Input) string {
	var b strings.Builder
	b.WriteString(base)
	has := map[string]bool{}
	for _, t := range in.Tools {
		has[t] = true
	}
	if has["edit"] || has["write"] {
		b.WriteString(editing)
	}
	if has["todo"] {
		b.WriteString(planning)
	}
	if len(in.Tools) > 0 {
		b.WriteString(closing)
	}
	b.WriteString("\n\n# Environment\n")
	fmt.Fprintf(&b, "- Working directory: %s\n", in.Workspace)
	fmt.Fprintf(&b, "- Platform: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(&b, "- Date: %s\n", time.Now().Format("2006-01-02"))
	if br := gitBranch(in.Workspace); br != "" {
		fmt.Fprintf(&b, "- Git branch: %s\n", br)
	}
	if in.Model != "" {
		fmt.Fprintf(&b, "- Model: %s (local, Basalt)\n", in.Model)
	}
	if len(in.Media) > 0 {
		fmt.Fprintf(&b, "- You can see: %s. Media the user attaches is inline in their message: look at it directly, never search the filesystem for it.\n", strings.Join(in.Media, ", "))
	}
	if len(in.Tools) == 0 {
		b.WriteString("- No tools are available in this mode; answer from the conversation.\n")
	}
	if in.Role != "" {
		fmt.Fprintf(&b, "\n# Mode: %s\n", in.Role)
		if in.RolePrompt != "" {
			b.WriteString(in.RolePrompt + "\n")
		}
	}
	for _, r := range in.Rules {
		rel, err := filepath.Rel(in.Workspace, r.Path)
		if err != nil || strings.HasPrefix(rel, "..") {
			rel = r.Path
		}
		fmt.Fprintf(&b, "\n# Rules from %s\n%s\n", rel, strings.TrimSpace(r.Content))
	}
	if len(in.Skills) > 0 {
		b.WriteString("\n# Skills\nLoad a skill with the `skill` tool when the task matches its description.\n")
		for _, s := range in.Skills {
			fmt.Fprintf(&b, "- %s: %s\n", s.Name, s.Description)
		}
	}
	if len(in.Pills) > 0 {
		b.WriteString("\n# Pinned files (current contents, kept fresh every request)\n")
		total := 0
		for _, p := range in.Pills {
			abs := p
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(in.Workspace, p)
			}
			data, err := os.ReadFile(abs)
			if err != nil {
				fmt.Fprintf(&b, "\n## %s\n(unreadable: %v)\n", p, err)
				continue
			}
			if total+len(data) > maxPillBytes {
				fmt.Fprintf(&b, "\n## %s\n(omitted: pinned files exceed %d KiB; read it instead)\n", p, maxPillBytes/1024)
				continue
			}
			total += len(data)
			lines, _ := hashline.Split(string(data))
			fmt.Fprintf(&b, "\n## %s\n%s", p, hashline.Format(lines, 1, len(lines)))
		}
	}
	return b.String()
}

func gitBranch(ws string) string {
	cmd := exec.Command("git", "-C", ws, "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
