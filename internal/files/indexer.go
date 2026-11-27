// Package files provides .gitignore-aware workspace indexing and fuzzy path
// matching for @file prompt completion.
package files

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"
)

const maxIndexedFiles = 10000

// Match represents a scored @file completion candidate.
type Match struct {
	Path      string
	Score     int
	Positions []int
}

type ignoreRule struct {
	pattern  string
	negated  bool
	dirOnly  bool
	anchored bool
	hasSlash bool
}

// Indexer indexes workspace file paths while respecting .gitignore rules.
type Indexer struct {
	root  string
	mu    sync.RWMutex
	paths []string
}

// NewIndexer creates an Indexer rooted at root and performs an initial scan.
func NewIndexer(root string) (*Indexer, error) {
	idx := &Indexer{root: root}
	if err := idx.Refresh(); err != nil {
		return idx, err
	}
	return idx, nil
}

// Paths returns a snapshot of all indexed workspace-relative file paths.
func (idx *Indexer) Paths() []string {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	out := make([]string, len(idx.paths))
	copy(out, idx.paths)
	return out
}

// Refresh rescans the workspace directory tree and updates the indexed paths.
func (idx *Indexer) Refresh() error {
	if strings.TrimSpace(idx.root) == "" {
		return nil
	}
	rules := loadGitignoreRules(idx.root)

	var collected []string
	err := filepath.WalkDir(idx.root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, err := filepath.Rel(idx.root, path)
		if err != nil || rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		base := d.Name()

		if d.IsDir() {
			if base == ".git" || base == "node_modules" || rel == ".lostra/sessions" || rel == ".lostra/clipboard" {
				return filepath.SkipDir
			}
			if isIgnored(rel, true, rules) {
				return filepath.SkipDir
			}
			return nil
		}

		if isIgnored(rel, false, rules) {
			return nil
		}
		collected = append(collected, rel)
		if len(collected) >= maxIndexedFiles {
			return fs.SkipAll
		}
		return nil
	})
	sort.Strings(collected)

	idx.mu.Lock()
	idx.paths = collected
	idx.mu.Unlock()
	return err
}

// Match returns the top fuzzy matches for query against the indexed paths.
func (idx *Indexer) Match(query string, limit int) []Match {
	return FuzzyMatch(query, idx.Paths(), limit)
}

// FuzzyMatch ranks candidate paths against query using subsequence scoring
// with bonuses for basename matches, word/path boundaries, and consecutive runs.
func FuzzyMatch(query string, paths []string, limit int) []Match {
	if limit <= 0 {
		limit = 8
	}
	q := strings.TrimSpace(query)
	if q == "" {
		sorted := append([]string(nil), paths...)
		sort.Slice(sorted, func(i, j int) bool {
			di := strings.Count(sorted[i], "/")
			dj := strings.Count(sorted[j], "/")
			if di != dj {
				return di < dj
			}
			if len(sorted[i]) != len(sorted[j]) {
				return len(sorted[i]) < len(sorted[j])
			}
			return sorted[i] < sorted[j]
		})
		if len(sorted) > limit {
			sorted = sorted[:limit]
		}
		out := make([]Match, len(sorted))
		for i, p := range sorted {
			out[i] = Match{Path: p}
		}
		return out
	}

	qRunes := []rune(strings.ToLower(q))
	var matches []Match
	for _, p := range paths {
		if score, pos, ok := scoreSubsequence(qRunes, p); ok {
			matches = append(matches, Match{
				Path:      p,
				Score:     score,
				Positions: pos,
			})
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		if len(matches[i].Path) != len(matches[j].Path) {
			return len(matches[i].Path) < len(matches[j].Path)
		}
		return matches[i].Path < matches[j].Path
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches
}

func scoreSubsequence(qRunes []rune, path string) (int, []int, bool) {
	pRunes := []rune(path)
	lowerRunes := []rune(strings.ToLower(path))

	lastSlash := strings.LastIndex(path, "/")
	baseStart := 0
	if lastSlash >= 0 {
		baseStart = len([]rune(path[:lastSlash+1]))
	}

	pos := make([]int, 0, len(qRunes))
	qi := 0
	score := 0
	prevIdx := -2

	for pi, r := range lowerRunes {
		if qi < len(qRunes) && r == qRunes[qi] {
			pos = append(pos, pi)
			score += 10
			if pi == prevIdx+1 {
				score += 15
			}
			if pi >= baseStart {
				score += 12
			}
			if pi == 0 || isWordBoundary(pRunes, pi) {
				score += 12
			}
			prevIdx = pi
			qi++
		}
	}
	if qi != len(qRunes) {
		return 0, nil, false
	}

	// Prefer shorter paths when scores tie.
	score -= len(pRunes) / 4
	return score, pos, true
}

func isWordBoundary(runes []rune, idx int) bool {
	if idx == 0 {
		return true
	}
	prev := runes[idx-1]
	curr := runes[idx]
	if prev == '/' || prev == '_' || prev == '-' || prev == '.' {
		return true
	}
	return unicode.IsLower(prev) && unicode.IsUpper(curr)
}

func loadGitignoreRules(root string) []ignoreRule {
	data, err := os.ReadFile(filepath.Join(root, ".gitignore"))
	if err != nil {
		return nil
	}
	return parseGitignore(string(data))
}

func parseGitignore(content string) []ignoreRule {
	var rules []ignoreRule
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		var r ignoreRule
		if strings.HasPrefix(trimmed, "!") {
			r.negated = true
			trimmed = strings.TrimPrefix(trimmed, "!")
		}
		if strings.HasSuffix(trimmed, "/") {
			r.dirOnly = true
			trimmed = strings.TrimSuffix(trimmed, "/")
		}
		if strings.HasPrefix(trimmed, "/") {
			r.anchored = true
			trimmed = strings.TrimPrefix(trimmed, "/")
		}
		if strings.Contains(trimmed, "/") {
			r.hasSlash = true
		}
		r.pattern = filepath.ToSlash(trimmed)
		if r.pattern != "" {
			rules = append(rules, r)
		}
	}
	return rules
}

func isIgnored(rel string, isDir bool, rules []ignoreRule) bool {
	ignored := false
	for _, r := range rules {
		if r.dirOnly && !isDir {
			continue
		}
		if matchGitignoreRule(rel, r) {
			ignored = !r.negated
		}
	}
	return ignored
}

func matchGitignoreRule(rel string, r ignoreRule) bool {
	pat := r.pattern
	if strings.HasPrefix(pat, "**/") {
		sub := strings.TrimPrefix(pat, "**/")
		if matchGlob(sub, rel) || matchGlob(sub, filepath.Base(rel)) {
			return true
		}
		parts := strings.Split(rel, "/")
		for i := range parts {
			if matchGlob(sub, strings.Join(parts[i:], "/")) {
				return true
			}
		}
		return false
	}
	if !r.anchored && !r.hasSlash {
		return matchGlob(pat, filepath.Base(rel))
	}
	return matchGlob(pat, rel)
}

func matchGlob(pattern, target string) bool {
	if strings.Contains(pattern, "**") {
		prefix, suffix, ok := strings.Cut(pattern, "**")
		if ok {
			prefix = strings.TrimSuffix(prefix, "/")
			suffix = strings.TrimPrefix(suffix, "/")
			if prefix != "" && !strings.HasPrefix(target, prefix+"/") && target != prefix {
				return false
			}
			if suffix == "" {
				return true
			}
			return matchGlob(suffix, filepath.Base(target)) || strings.HasSuffix(target, suffix)
		}
	}
	ok, err := filepath.Match(pattern, target)
	return err == nil && ok
}
