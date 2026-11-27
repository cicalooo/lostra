// Package skills discovers, parses, and embeds reusable agent skills
// activated persistently per session via @<skill-name>.
package skills

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Skill describes a discovered or embedded skill definition.
type Skill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Content     string `json:"content"`
	Dir         string `json:"dir,omitempty"`
	Source      string `json:"source"` // embedded | user | workspace
}

const embeddedSkillCreatorContent = `---
name: skill-creator
description: Create, structure, and validate reusable lostra skills stored in .lostra/skills/<name>/SKILL.md or ~/.config/lostra/skills/<name>/SKILL.md, activated persistently per session with @<skill-name>.
---

# Lostra Skill Creator

Use this skill when the user asks to create, update, or organize a reusable skill for **lostra**.

## Where Skills Live

1. **Workspace-local skills** (shared with a project):
   - ` + "`<workspace>/.lostra/skills/<skill-name>/SKILL.md`" + `
   - (Also discovered from ` + "`<workspace>/.agents/skills/<skill-name>/SKILL.md`" + ` and ` + "`<workspace>/skills/<skill-name>/SKILL.md`" + `)
2. **User-global skills** (available in all projects):
   - ` + "`~/.config/lostra/skills/<skill-name>/SKILL.md`" + `
   - (Also discovered from ` + "`~/.lostra/skills/<skill-name>/SKILL.md`" + ` and ` + "`~/.config/opencode/skills/<skill-name>/SKILL.md`" + `)

## Required Format (` + "`SKILL.md`" + `)

Every skill directory contains a ` + "`SKILL.md`" + ` with YAML frontmatter followed by clear, actionable instructions:

` + "```markdown" + `
---
name: my-skill
description: Concise summary of what this skill does and when to activate it.
---

# My Skill

## When to Use
- Bullet list of triggers or workflows.

## Instructions
1. Step-by-step instructions, commands, invariants, and checks.
2. Reference companion files inside this skill's directory (e.g., scripts/, references/).

## Verification
- Exact commands or criteria to verify the work succeeded.
` + "```" + `

## Optional Companion Folders

Keep ` + "`SKILL.md`" + ` focused and place heavy helpers in subdirectories inside ` + "`<skill-name>/`" + `:
- ` + "`scripts/`" + ` — deterministic helper scripts the agent can execute
- ` + "`references/`" + ` — long reference docs or schemas loaded on demand
- ` + "`assets/`" + ` — templates or static files

## Session Activation & Persistence

- Users activate any skill by typing ` + "`@<skill-name>`" + ` in the prompt (fuzzy-completed in the ` + "`@`" + ` picker).
- Activated skills stay **persistently active** as a context pill (` + "`★ @<skill-name>`" + `) for the entire session, surviving turns and ` + "`/compact`" + ` until explicitly dropped with ` + "`Ctrl+P`" + ` → ` + "`d`" + `.
- Run ` + "`/skills`" + ` in lostra to list all discovered skills and check active status.

## Creation Workflow

1. Choose lowercase kebab-case ` + "`<skill-name>`" + ` (e.g. ` + "`go-bench`" + `, ` + "`nas-deploy`" + `).
2. Decide scope: workspace (` + "`.lostra/skills/<skill-name>/SKILL.md`" + `) or user (` + "`~/.config/lostra/skills/<skill-name>/SKILL.md`" + `).
3. Write ` + "`SKILL.md`" + ` with valid YAML frontmatter (` + "`name`" + ` and ` + "`description`" + `) and concise, high-signal instructions.
4. Create any companion ` + "`scripts/`" + ` or ` + "`references/`" + ` files if needed and make scripts executable (` + "`chmod +x`" + `).
5. Verify the skill is discoverable via ` + "`/skills`" + ` and test activating it with ` + "`@<skill-name>`" + `.
`

func embeddedSkills() []Skill {
	return []Skill{
		parseSkillDocument("skill-creator", "", "embedded", embeddedSkillCreatorContent),
	}
}

// Discover collects all available skills across embedded, user, and workspace
// directories in precedence order (workspace > user > opencode > embedded).
func Discover(workspaceRoot string) []Skill {
	byName := make(map[string]Skill)

	for _, sk := range embeddedSkills() {
		byName[strings.ToLower(sk.Name)] = sk
	}

	homeDir, _ := os.UserHomeDir()
	cfgDir, _ := os.UserConfigDir()

	type searchLoc struct {
		dir    string
		source string
	}
	var locs []searchLoc
	if cfgDir != "" {
		locs = append(locs,
			searchLoc{dir: filepath.Join(cfgDir, "opencode", "skills"), source: "user"},
			searchLoc{dir: filepath.Join(cfgDir, "lostra", "skills"), source: "user"},
		)
	}
	if homeDir != "" {
		locs = append(locs, searchLoc{dir: filepath.Join(homeDir, ".lostra", "skills"), source: "user"})
	}
	if strings.TrimSpace(workspaceRoot) != "" {
		absWS, err := filepath.Abs(workspaceRoot)
		if err == nil {
			locs = append(locs,
				searchLoc{dir: filepath.Join(absWS, "skills"), source: "workspace"},
				searchLoc{dir: filepath.Join(absWS, ".agents", "skills"), source: "workspace"},
				searchLoc{dir: filepath.Join(absWS, ".lostra", "skills"), source: "workspace"},
			)
		}
	}

	for _, loc := range locs {
		for _, sk := range scanSkillsDir(loc.dir, loc.source) {
			byName[strings.ToLower(sk.Name)] = sk
		}
	}

	out := make([]Skill, 0, len(byName))
	for _, sk := range byName {
		out = append(out, sk)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

// Find resolves a skill by exact name (or alias such as create-skill).
func Find(workspaceRoot, name string) (Skill, bool) {
	q := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(name, "@")))
	q = strings.TrimPrefix(q, "skill:")
	if q == "" {
		return Skill{}, false
	}
	if q == "create-skill" || q == "skill_creator" {
		q = "skill-creator"
	}
	for _, sk := range Discover(workspaceRoot) {
		if strings.ToLower(sk.Name) == q {
			return sk, true
		}
	}
	return Skill{}, false
}

// Match returns skills matching query for @skill autocomplete.
func Match(workspaceRoot, query string, limit int) []Skill {
	if limit <= 0 {
		limit = 6
	}
	q := strings.ToLower(strings.TrimSpace(query))
	all := Discover(workspaceRoot)
	if q == "" {
		if len(all) > limit {
			return all[:limit]
		}
		return all
	}
	var prefixMatches, subMatches []Skill
	for _, sk := range all {
		nameL := strings.ToLower(sk.Name)
		descL := strings.ToLower(sk.Description)
		if strings.HasPrefix(nameL, q) {
			prefixMatches = append(prefixMatches, sk)
		} else if strings.Contains(nameL, q) || strings.Contains(descL, q) {
			subMatches = append(subMatches, sk)
		}
	}
	out := append(prefixMatches, subMatches...)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func scanSkillsDir(rootDir, source string) []Skill {
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		return nil
	}
	var out []Skill
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		skillDir := filepath.Join(rootDir, entry.Name())
		skillMD := filepath.Join(skillDir, "SKILL.md")
		data, err := os.ReadFile(skillMD)
		if err != nil {
			continue
		}
		sk := parseSkillDocument(entry.Name(), skillDir, source, string(data))
		if sk.Name != "" {
			out = append(out, sk)
		}
	}
	return out
}

func parseSkillDocument(fallbackName, dir, source, raw string) Skill {
	sk := Skill{
		Name:    strings.TrimSpace(fallbackName),
		Content: strings.TrimSpace(raw),
		Dir:     dir,
		Source:  source,
	}

	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if strings.HasPrefix(norm, "---\n") {
		if end := strings.Index(norm[4:], "\n---"); end >= 0 {
			fmText := norm[4 : 4+end]
			var fm struct {
				Name        string `yaml:"name"`
				Description string `yaml:"description"`
			}
			if err := yaml.Unmarshal([]byte(fmText), &fm); err == nil {
				if strings.TrimSpace(fm.Name) != "" {
					sk.Name = strings.TrimSpace(fm.Name)
				}
				sk.Description = strings.TrimSpace(fm.Description)
			}
		}
	}
	return sk
}
