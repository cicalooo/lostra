package checkpoint

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"lostra/internal/event"
	"lostra/internal/sessioncrypto"
)

// Manager stores lightweight content-addressed workspace snapshots completely
// outside .git (under checkpointDir) for /undo and /fork.
type Manager struct {
	mu            sync.Mutex
	workspaceRoot string
	checkpointDir string
	blobsDir      string
	manifests     []Manifest
}

// NewManager initializes a shadow checkpoint Manager rooted at workspaceRoot
// storing blobs and manifests in checkpointDir.
func NewManager(workspaceRoot, checkpointDir string) (*Manager, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, errors.New("checkpoint: workspaceRoot is required")
	}
	if strings.TrimSpace(checkpointDir) == "" {
		return nil, errors.New("checkpoint: checkpointDir is required")
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("checkpoint: resolve workspaceRoot: %w", err)
	}
	blobsDir := filepath.Join(checkpointDir, "blobs")
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		return nil, fmt.Errorf("checkpoint: create blobs dir: %w", err)
	}

	m := &Manager{
		workspaceRoot: absRoot,
		checkpointDir: checkpointDir,
		blobsDir:      blobsDir,
	}
	if err := m.loadExisting(); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Manager) loadExisting() error {
	entries, err := os.ReadDir(m.checkpointDir)
	if err != nil {
		return fmt.Errorf("checkpoint: read dir %s: %w", m.checkpointDir, err)
	}
	var loaded []Manifest
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(m.checkpointDir, entry.Name()))
		if err != nil {
			return fmt.Errorf("checkpoint: read manifest %s: %w", entry.Name(), err)
		}
		var man Manifest
		if err := json.Unmarshal(data, &man); err != nil {
			return fmt.Errorf("checkpoint: parse manifest %s: %w", entry.Name(), err)
		}
		loaded = append(loaded, man)
	}
	sort.Slice(loaded, func(i, j int) bool {
		if loaded[i].EventSeq != loaded[j].EventSeq {
			return loaded[i].EventSeq < loaded[j].EventSeq
		}
		return loaded[i].CreatedAt.Before(loaded[j].CreatedAt)
	})
	m.manifests = loaded
	return nil
}

// Create snapshots the pre-mutation state of relPaths before a mutating tool batch.
func (m *Manager) Create(sessionID, turnID string, eventSeq uint64, batchLabel string, relPaths []string) (Manifest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var parentID string
	if len(m.manifests) > 0 {
		parentID = m.manifests[len(m.manifests)-1].CheckpointID
	}

	man := Manifest{
		CheckpointID:       event.NewID("chk"),
		ParentCheckpointID: parentID,
		SessionID:          sessionID,
		EventSeq:           eventSeq,
		TurnID:             turnID,
		BatchLabel:         batchLabel,
		CreatedAt:          time.Now().UTC(),
	}

	seen := make(map[string]struct{}, len(relPaths))
	for _, rawRel := range relPaths {
		cleanRel := filepath.ToSlash(filepath.Clean(rawRel))
		if cleanRel == "." || cleanRel == "" {
			continue
		}
		if _, ok := seen[cleanRel]; ok {
			continue
		}
		seen[cleanRel] = struct{}{}

		fullPath, err := m.resolveInsideWorkspace(cleanRel)
		if err != nil {
			return Manifest{}, err
		}

		info, err := os.Stat(fullPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				man.Files = append(man.Files, FileSnapshot{
					Path:    cleanRel,
					Existed: false,
				})
				continue
			}
			return Manifest{}, fmt.Errorf("checkpoint: stat %s: %w", cleanRel, err)
		}
		if info.IsDir() {
			continue
		}

		data, err := os.ReadFile(fullPath)
		if err != nil {
			return Manifest{}, fmt.Errorf("checkpoint: read %s: %w", cleanRel, err)
		}
		sum := sha256.Sum256(data)
		hashHex := hex.EncodeToString(sum[:])

		blobPath := filepath.Join(m.blobsDir, hashHex)
		if _, err := os.Stat(blobPath); errors.Is(err, os.ErrNotExist) {
			if err := writeAtomic(blobPath, data, 0o644); err != nil {
				return Manifest{}, fmt.Errorf("checkpoint: write blob %s: %w", hashHex, err)
			}
		}

		man.Files = append(man.Files, FileSnapshot{
			Path:    cleanRel,
			Existed: true,
			Mode:    info.Mode().Perm(),
			SHA256:  hashHex,
			Size:    info.Size(),
		})
	}

	manBytes, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return Manifest{}, fmt.Errorf("checkpoint: marshal manifest: %w", err)
	}
	manPath := filepath.Join(m.checkpointDir, man.CheckpointID+".json")
	if err := writeAtomic(manPath, manBytes, 0o644); err != nil {
		return Manifest{}, fmt.Errorf("checkpoint: write manifest: %w", err)
	}

	m.manifests = append(m.manifests, man)
	return man, nil
}

// List returns a copy of all recorded checkpoints in chronological order.
func (m *Manager) List() []Manifest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Manifest, len(m.manifests))
	copy(out, m.manifests)
	return out
}

// Latest returns the most recent active checkpoint, if any.
func (m *Manager) Latest() (Manifest, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.manifests) == 0 {
		return Manifest{}, false
	}
	return m.manifests[len(m.manifests)-1], true
}

// UndoLatest restores the most recent checkpoint and removes it from the active
// undo stack so subsequent /undo commands step back through earlier batches.
func (m *Manager) UndoLatest() (RestoreResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(m.manifests) == 0 {
		return RestoreResult{}, errors.New("checkpoint: nothing to undo")
	}
	man := m.manifests[len(m.manifests)-1]
	res, err := m.restoreManifestLocked(man)
	if err != nil {
		return RestoreResult{}, err
	}
	m.manifests = m.manifests[:len(m.manifests)-1]
	_ = os.Remove(filepath.Join(m.checkpointDir, man.CheckpointID+".json"))
	return res, nil
}

// Restore restores workspace files to the snapshot recorded in checkpointID.
func (m *Manager) Restore(checkpointID string) (RestoreResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, man := range m.manifests {
		if man.CheckpointID == checkpointID {
			return m.restoreManifestLocked(man)
		}
	}
	return RestoreResult{}, fmt.Errorf("checkpoint: unknown id %q", checkpointID)
}

func (m *Manager) restoreManifestLocked(man Manifest) (RestoreResult, error) {
	res := RestoreResult{CheckpointID: man.CheckpointID}
	for _, snap := range man.Files {
		fullPath, err := m.resolveInsideWorkspace(snap.Path)
		if err != nil {
			return res, err
		}
		if !snap.Existed {
			if err := os.Remove(fullPath); err == nil {
				res.RemovedFiles = append(res.RemovedFiles, snap.Path)
			} else if !errors.Is(err, os.ErrNotExist) {
				return res, fmt.Errorf("checkpoint: remove %s: %w", snap.Path, err)
			}
			continue
		}

		blobPath := filepath.Join(m.blobsDir, snap.SHA256)
		data, err := os.ReadFile(blobPath)
		if err != nil {
			return res, fmt.Errorf("checkpoint: read blob %s for %s: %w", snap.SHA256, snap.Path, err)
		}
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			return res, fmt.Errorf("checkpoint: mkdir for %s: %w", snap.Path, err)
		}
		mode := snap.Mode
		if mode == 0 {
			mode = 0o644
		}
		if err := writeAtomic(fullPath, data, mode); err != nil {
			return res, fmt.Errorf("checkpoint: restore %s: %w", snap.Path, err)
		}
		res.RestoredFiles = append(res.RestoredFiles, snap.Path)
	}
	return res, nil
}

func (m *Manager) resolveInsideWorkspace(rel string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("checkpoint: path %q escapes workspace", rel)
	}
	full := filepath.Join(m.workspaceRoot, cleaned)
	if full != m.workspaceRoot && !strings.HasPrefix(full, m.workspaceRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("checkpoint: path %q escapes workspace", rel)
	}
	return full, nil
}

// ForkSession branches a session at targetSeq into dstSessionDir, copying all
// events up to targetSeq, copying corresponding shadow checkpoints, optionally
// restoring checkpointID, and appending a session_forked event.
func ForkSession(srcEventsPath, srcCheckpointsDir, dstSessionDir, newSessionID, parentSessionID string, targetSeq uint64, checkpointID, workspaceRoot string) (ForkMetadata, error) {
	return ForkSessionWithCodec(srcEventsPath, srcCheckpointsDir, dstSessionDir, newSessionID, parentSessionID, targetSeq, checkpointID, workspaceRoot, nil)
}

// ForkSessionWithCodec branches a session using codec to decrypt source events
// and encrypt the forked session's events.ndjson.
func ForkSessionWithCodec(srcEventsPath, srcCheckpointsDir, dstSessionDir, newSessionID, parentSessionID string, targetSeq uint64, checkpointID, workspaceRoot string, codec *sessioncrypto.Codec) (ForkMetadata, error) {
	if strings.TrimSpace(srcEventsPath) == "" || strings.TrimSpace(dstSessionDir) == "" || strings.TrimSpace(newSessionID) == "" {
		return ForkMetadata{}, errors.New("checkpoint: invalid fork arguments")
	}
	dirMode := os.FileMode(0o755)
	if codec != nil {
		dirMode = 0o700
	}
	if err := os.MkdirAll(dstSessionDir, dirMode); err != nil {
		return ForkMetadata{}, fmt.Errorf("checkpoint: create fork session dir: %w", err)
	}

	dstEventsPath := filepath.Join(dstSessionDir, "events.ndjson")
	dstStore, err := event.OpenStore(dstEventsPath, event.WithCodec(codec))
	if err != nil {
		return ForkMetadata{}, err
	}
	defer dstStore.Close()

	srcFile, err := os.Open(srcEventsPath)
	if err != nil {
		return ForkMetadata{}, fmt.Errorf("checkpoint: open source events: %w", err)
	}
	defer srcFile.Close()

	var forkedAt uint64
	if err := event.ReplayWithCodec(srcFile, codec, func(env event.Envelope) error {
		if targetSeq > 0 && env.Seq > targetSeq {
			return nil
		}
		env.SessionID = newSessionID
		committed, err := dstStore.Append(env)
		if err != nil {
			return err
		}
		forkedAt = committed.Seq
		return nil
	}); err != nil {
		return ForkMetadata{}, err
	}

	forkEnv, err := event.NewEnvelope(newSessionID, "", event.TypeSessionForked, event.SessionForkedPayload{
		ParentSessionID: parentSessionID,
		ForkedAtSeq:     forkedAt,
		CheckpointID:    checkpointID,
	})
	if err != nil {
		return ForkMetadata{}, err
	}
	if _, err := dstStore.Append(forkEnv); err != nil {
		return ForkMetadata{}, err
	}

	dstCheckpointsDir := filepath.Join(dstSessionDir, "checkpoints")
	if srcCheckpointsDir != "" {
		if err := copyCheckpointsUpTo(srcCheckpointsDir, dstCheckpointsDir, targetSeq); err != nil {
			return ForkMetadata{}, err
		}
	}

	if checkpointID != "" && workspaceRoot != "" {
		mgr, err := NewManager(workspaceRoot, dstCheckpointsDir)
		if err != nil {
			return ForkMetadata{}, err
		}
		if _, err := mgr.Restore(checkpointID); err != nil {
			return ForkMetadata{}, err
		}
	}

	return ForkMetadata{
		NewSessionID:    newSessionID,
		ParentSessionID: parentSessionID,
		ForkedAtSeq:     forkedAt,
		CheckpointID:    checkpointID,
		CreatedAt:       time.Now().UTC(),
	}, nil
}

func copyCheckpointsUpTo(srcDir, dstDir string, maxSeq uint64) error {
	dstBlobs := filepath.Join(dstDir, "blobs")
	if err := os.MkdirAll(dstBlobs, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(srcDir, entry.Name()))
		if err != nil {
			return err
		}
		var man Manifest
		if err := json.Unmarshal(data, &man); err != nil {
			return err
		}
		if maxSeq > 0 && man.EventSeq > maxSeq {
			continue
		}
		if err := writeAtomic(filepath.Join(dstDir, entry.Name()), data, 0o644); err != nil {
			return err
		}
		for _, f := range man.Files {
			if !f.Existed || f.SHA256 == "" {
				continue
			}
			srcBlob := filepath.Join(srcDir, "blobs", f.SHA256)
			dstBlob := filepath.Join(dstBlobs, f.SHA256)
			if _, err := os.Stat(dstBlob); errors.Is(err, os.ErrNotExist) {
				if err := copyFile(srcBlob, dstBlob); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	data, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	return writeAtomic(dst, data, 0o644)
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".lostra-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
