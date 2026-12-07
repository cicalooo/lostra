// Package checkpoint snapshots the workspace into a shadow git repository
// (separate git dir in lostra's state, the workspace as work tree), so /undo
// can restore files changed by any tool, including bash. The user's own .git
// is never touched; their .gitignore is honored.
package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Shadow is a shadow repository for one workspace.
type Shadow struct {
	GitDir   string
	WorkTree string
	Session  string // refs/lostra/<session>, and the index file name
}

// ErrUnavailable means checkpoints are off (no git, or unsafe workspace).
var ErrUnavailable = errors.New("checkpoints unavailable")

// Open initialises (if needed) the shadow repo.
func Open(ctx context.Context, gitDir, workTree, session string) (*Shadow, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return nil, fmt.Errorf("%w: git not installed", ErrUnavailable)
	}
	home, _ := os.UserHomeDir()
	wt := filepath.Clean(workTree)
	if wt == "/" || wt == filepath.Clean(home) {
		return nil, fmt.Errorf("%w: refusing to snapshot %s", ErrUnavailable, wt)
	}
	s := &Shadow{GitDir: gitDir, WorkTree: wt, Session: session}
	if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil {
		if err := os.MkdirAll(gitDir, 0o700); err != nil {
			return nil, err
		}
		if _, err := s.git(ctx, "init", "--quiet"); err != nil {
			return nil, err
		}
		// never snapshot lostra's own state or other VCS dirs
		excl := filepath.Join(gitDir, "info", "exclude")
		_ = os.MkdirAll(filepath.Dir(excl), 0o700)
		_ = os.WriteFile(excl, []byte(".git/\n.hg/\n.svn/\nnode_modules/\n"), 0o600)
		_, _ = s.git(ctx, "config", "core.autocrlf", "false")
		_, _ = s.git(ctx, "config", "gc.auto", "0")
	}
	return s, nil
}

func (s *Shadow) ref() string { return "refs/lostra/" + s.Session }

func (s *Shadow) git(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir=" + s.GitDir, "--work-tree=" + s.WorkTree}, args...)...)
	cmd.Dir = s.WorkTree
	cmd.Env = append(os.Environ(),
		"GIT_INDEX_FILE="+filepath.Join(s.GitDir, "index-"+s.Session),
		"GIT_AUTHOR_NAME=lostra", "GIT_AUTHOR_EMAIL=lostra@localhost",
		"GIT_COMMITTER_NAME=lostra", "GIT_COMMITTER_EMAIL=lostra@localhost",
		"GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// Snapshot records the current workspace and returns the commit id.
func (s *Shadow) Snapshot(ctx context.Context, msg string) (string, error) {
	if _, err := s.git(ctx, "add", "-A", "--ignore-errors", "."); err != nil {
		return "", err
	}
	tree, err := s.git(ctx, "write-tree")
	if err != nil {
		return "", err
	}
	args := []string{"commit-tree", tree, "-m", msg}
	if parent, err := s.git(ctx, "rev-parse", "--verify", "--quiet", s.ref()); err == nil && parent != "" {
		// skip a commit identical to the parent
		if ptree, err := s.git(ctx, "rev-parse", parent+"^{tree}"); err == nil && ptree == tree {
			return parent, nil
		}
		args = append(args, "-p", parent)
	}
	commit, err := s.git(ctx, args...)
	if err != nil {
		return "", err
	}
	if _, err := s.git(ctx, "update-ref", s.ref(), commit); err != nil {
		return "", err
	}
	return commit, nil
}

// Restore makes the workspace match ref: changed files are rewritten, files
// created since ref are deleted. Ignored files are left alone.
func (s *Shadow) Restore(ctx context.Context, ref string) (changed []string, err error) {
	cur, err := s.Snapshot(ctx, "before restore")
	if err != nil {
		return nil, err
	}
	diff, err := s.git(ctx, "diff", "--name-status", "--no-renames", ref, cur)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(diff, "\n") {
		st, path, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		changed = append(changed, path)
		if st == "A" {
			if err := os.Remove(filepath.Join(s.WorkTree, path)); err != nil && !os.IsNotExist(err) {
				return changed, err
			}
		}
	}
	if _, err := s.git(ctx, "read-tree", ref); err != nil {
		return changed, err
	}
	if _, err := s.git(ctx, "checkout-index", "-a", "-f"); err != nil {
		return changed, err
	}
	// record the restored state as the new head so the next undo diffs from here
	_, err = s.Snapshot(ctx, "restored "+ref)
	return changed, err
}

// Fork copies this session's ref to another session.
func (s *Shadow) Fork(ctx context.Context, ref, newSession string) error {
	n := &Shadow{GitDir: s.GitDir, WorkTree: s.WorkTree, Session: newSession}
	if ref == "" {
		var err error
		if ref, err = s.git(ctx, "rev-parse", "--verify", "--quiet", s.ref()); err != nil || ref == "" {
			return nil
		}
	}
	_, err := n.git(ctx, "update-ref", n.ref(), ref)
	return err
}

// ForSession returns a handle on the same shadow repo for another session.
func (s *Shadow) ForSession(session string) *Shadow {
	return &Shadow{GitDir: s.GitDir, WorkTree: s.WorkTree, Session: session}
}

// Files lists paths changed between two refs.
func (s *Shadow) Files(ctx context.Context, from, to string) ([]string, error) {
	out, err := s.git(ctx, "diff", "--name-only", from, to)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(out, "\n"), nil
}
