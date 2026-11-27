// Package sessions provides persistent session indexing, fuzzy search, and
// deterministic transcript loading for /sessions (Ctrl+R) and --replay.
package sessions

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"lostra/internal/event"
	"lostra/internal/sessioncrypto"
	"lostra/internal/state"
)

// SessionSummary stores cached metadata for a persisted session NDJSON log.
type SessionSummary struct {
	SessionID       string    `json:"session_id"`
	EventsPath      string    `json:"events_path"`
	Title           string    `json:"title,omitempty"`
	TitleSource     string    `json:"title_source,omitempty"`
	Slug            string    `json:"slug,omitempty"`
	CWD             string    `json:"cwd,omitempty"`
	StartedAt       time.Time `json:"started_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	Role            string    `json:"role"`
	Provider        string    `json:"provider"`
	Model           string    `json:"model"`
	TurnCount       int       `json:"turn_count"`
	ToolCallCount   int       `json:"tool_call_count,omitempty"`
	CheckpointCount int       `json:"checkpoint_count,omitempty"`
	CompactionCount int       `json:"compaction_count,omitempty"`
	EventCount      int       `json:"event_count"`
	FirstPrompt     string    `json:"first_prompt,omitempty"`
	LastPrompt      string    `json:"last_prompt,omitempty"`
	PreviewLines    []string  `json:"preview_lines,omitempty"`
	FileSize        int64     `json:"file_size"`
	ModTimeUnix     int64     `json:"mod_time_unix"`
}

// Indexer scans and caches session summaries under sessionsRoot/index.json.
type Indexer struct {
	sessionsRoot string
	indexPath    string
	codec        *sessioncrypto.Codec
	mu           sync.RWMutex
	entries      []SessionSummary
}

// NewIndexer creates a persistent session Indexer rooted at sessionsRoot.
func NewIndexer(sessionsRoot string) *Indexer {
	return NewIndexerWithCodec(sessionsRoot, nil)
}

// NewIndexerWithCodec creates a persistent session Indexer that encrypts
// index.json and decrypts session logs using codec.
func NewIndexerWithCodec(sessionsRoot string, codec *sessioncrypto.Codec) *Indexer {
	return &Indexer{
		sessionsRoot: sessionsRoot,
		indexPath:    filepath.Join(sessionsRoot, "index.json"),
		codec:        codec,
	}
}

// Codec returns the session encryption codec configured on this Indexer, if any.
func (idx *Indexer) Codec() *sessioncrypto.Codec {
	if idx == nil {
		return nil
	}
	return idx.codec
}

// SessionsRoot returns the base directory scanned by this Indexer.
func (idx *Indexer) SessionsRoot() string {
	if idx == nil {
		return ""
	}
	return idx.sessionsRoot
}

// Delete removes sessionID from disk and refreshes the cached index.
func (idx *Indexer) Delete(sessionID string) error {
	if idx == nil {
		return errors.New("sessions: indexer is nil")
	}
	if err := DeleteSession(idx.sessionsRoot, sessionID); err != nil {
		return err
	}
	_, err := idx.Refresh()
	return err
}

// Refresh incrementally scans sessionsRoot/*/events.ndjson, reusing unchanged
// entries from index.json and updating the cache on disk.
func (idx *Indexer) Refresh() ([]SessionSummary, error) {
	if strings.TrimSpace(idx.sessionsRoot) == "" {
		return nil, nil
	}

	cached := make(map[string]SessionSummary)
	if raw, err := os.ReadFile(idx.indexPath); err == nil {
		if sessioncrypto.IsEncryptedBlob(raw) {
			if idx.codec != nil {
				if plain, _, dErr := idx.codec.OpenBlob(raw, sessioncrypto.AADIndex); dErr == nil {
					raw = plain
				} else {
					raw = nil
				}
			} else {
				raw = nil
			}
		}
		if len(raw) > 0 {
			var list []SessionSummary
			if json.Unmarshal(raw, &list) == nil {
				for _, item := range list {
					cached[item.EventsPath] = item
				}
			}
		}
	}

	dirEntries, err := os.ReadDir(idx.sessionsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	var updated []SessionSummary
	for _, de := range dirEntries {
		if !de.IsDir() {
			continue
		}
		sesDir := filepath.Join(idx.sessionsRoot, de.Name())
		evPath := filepath.Join(sesDir, "events.ndjson")
		info, sErr := os.Stat(evPath)
		if sErr != nil || info.IsDir() {
			continue
		}
		evModUnix := info.ModTime().UnixNano()
		modUnix := evModUnix
		metaModUnix := int64(0)
		if metaInfo, mErr := os.Stat(MetaPath(sesDir)); mErr == nil && !metaInfo.IsDir() {
			metaModUnix = metaInfo.ModTime().UnixNano()
			if metaModUnix > modUnix {
				modUnix = metaModUnix
			}
		}
		if prev, ok := cached[evPath]; ok && prev.FileSize == info.Size() && prev.ModTimeUnix == modUnix && (prev.TurnCount == 0 || prev.Title != "") {
			updated = append(updated, prev)
			continue
		}
		sum, pErr := summarizeSessionFile(de.Name(), sesDir, evPath, info.Size(), evModUnix, metaModUnix, modUnix, idx.codec)
		if pErr != nil {
			continue
		}
		updated = append(updated, sum)
	}

	sort.Slice(updated, func(i, j int) bool {
		if !updated[i].UpdatedAt.Equal(updated[j].UpdatedAt) {
			return updated[i].UpdatedAt.After(updated[j].UpdatedAt)
		}
		return updated[i].SessionID < updated[j].SessionID
	})

	idx.mu.Lock()
	idx.entries = updated
	idx.mu.Unlock()

	if data, mErr := json.MarshalIndent(updated, "", "  "); mErr == nil {
		if idx.codec != nil {
			if sealed, sErr := idx.codec.SealBlob(data, sessioncrypto.AADIndex); sErr == nil {
				_ = writeIndexAtomic(idx.indexPath, sealed, 0o700, 0o600)
			}
		} else {
			_ = writeIndexAtomic(idx.indexPath, data, 0o755, 0o644)
		}
	}

	out := make([]SessionSummary, len(updated))
	copy(out, updated)
	return out, nil
}

// Search filters indexed sessions by fuzzy/substring query across session ID,
// prompts, model, role, and preview lines.
func (idx *Indexer) Search(query string, limit int) []SessionSummary {
	if limit <= 0 {
		limit = 20
	}
	idx.mu.RLock()
	entries := append([]SessionSummary(nil), idx.entries...)
	idx.mu.RUnlock()

	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		if len(entries) > limit {
			entries = entries[:limit]
		}
		return entries
	}

	type scored struct {
		sum   SessionSummary
		score int
	}
	var matches []scored
	for _, e := range entries {
		hay := strings.ToLower(strings.Join([]string{
			e.Title, e.Slug, e.SessionID, e.FirstPrompt, e.LastPrompt, e.Model, e.Role, strings.Join(e.PreviewLines, " "),
		}, " "))
		if s, ok := scoreQuery(q, hay); ok {
			if strings.Contains(strings.ToLower(e.Title), q) || strings.Contains(strings.ToLower(e.Slug), q) {
				s += 50
			}
			matches = append(matches, scored{sum: e, score: s})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].sum.UpdatedAt.After(matches[j].sum.UpdatedAt)
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]SessionSummary, len(matches))
	for i, m := range matches {
		out[i] = m.sum
	}
	return out
}

// LoadTranscript deterministically replays an events.ndjson file into a
// SessionState and returns the ordered envelopes.
func LoadTranscript(eventsPath string) (*state.SessionState, []event.Envelope, error) {
	return LoadTranscriptWithCodec(eventsPath, nil)
}

// LoadTranscriptWithCodec deterministically replays an events.ndjson file
// (decrypting encrypted lines using codec) into a SessionState.
func LoadTranscriptWithCodec(eventsPath string, codec *sessioncrypto.Codec) (*state.SessionState, []event.Envelope, error) {
	f, err := os.Open(eventsPath)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	st := state.NewSessionState()
	var envs []event.Envelope
	if err := event.ReplayWithCodec(f, codec, func(env event.Envelope) error {
		envs = append(envs, env)
		return st.Apply(env)
	}); err != nil {
		return nil, nil, err
	}
	return st, envs, nil
}

func summarizeSessionFile(dirName, sesDir, evPath string, size, evModUnix, metaModUnix, modUnix int64, codec *sessioncrypto.Codec) (SessionSummary, error) {
	if metaModUnix >= evModUnix && metaModUnix > 0 {
		if meta, err := ReadMeta(sesDir, codec); err == nil && meta.SessionID != "" {
			return SessionSummary{
				SessionID:       meta.SessionID,
				EventsPath:      evPath,
				Title:           meta.Title,
				TitleSource:     meta.TitleSource,
				Slug:            meta.Slug,
				CWD:             meta.CWD,
				StartedAt:       meta.CreatedAt,
				UpdatedAt:       meta.UpdatedAt,
				Role:            meta.Role,
				Provider:        meta.Provider,
				Model:           meta.Model,
				TurnCount:       meta.TurnCount,
				ToolCallCount:   meta.ToolCallCount,
				CheckpointCount: meta.CheckpointCount,
				CompactionCount: meta.CompactionCount,
				FirstPrompt:     meta.FirstPrompt,
				LastPrompt:      meta.LastPrompt,
				PreviewLines:    meta.PreviewLines,
				FileSize:        size,
				ModTimeUnix:     modUnix,
			}, nil
		}
	}

	st, envs, err := LoadTranscriptWithCodec(evPath, codec)
	if err != nil {
		return SessionSummary{}, err
	}
	var createdAt, updatedAt time.Time
	if len(envs) > 0 {
		createdAt = envs[0].TS
		updatedAt = envs[len(envs)-1].TS
	}
	meta := BuildMetaFromState(st, createdAt, updatedAt)
	if meta.SessionID == "" {
		meta.SessionID = dirName
	}
	return SessionSummary{
		SessionID:       meta.SessionID,
		EventsPath:      evPath,
		Title:           meta.Title,
		TitleSource:     meta.TitleSource,
		Slug:            meta.Slug,
		CWD:             meta.CWD,
		StartedAt:       meta.CreatedAt,
		UpdatedAt:       meta.UpdatedAt,
		Role:            meta.Role,
		Provider:        meta.Provider,
		Model:           meta.Model,
		TurnCount:       meta.TurnCount,
		ToolCallCount:   meta.ToolCallCount,
		CheckpointCount: meta.CheckpointCount,
		CompactionCount: meta.CompactionCount,
		EventCount:      len(envs),
		FirstPrompt:     meta.FirstPrompt,
		LastPrompt:      meta.LastPrompt,
		PreviewLines:    meta.PreviewLines,
		FileSize:        size,
		ModTimeUnix:     modUnix,
	}, nil
}

func oneLine(s string, maxLen int) string {
	joined := strings.Join(strings.Fields(s), " ")
	if len(joined) <= maxLen {
		return joined
	}
	return joined[:maxLen-3] + "..."
}

func scoreQuery(q, hay string) (int, bool) {
	if strings.Contains(hay, q) {
		return 100 + len(q), true
	}
	// Subsequence fallback.
	qi := 0
	for i := 0; i < len(hay) && qi < len(q); i++ {
		if hay[i] == q[qi] {
			qi++
		}
	}
	if qi == len(q) {
		return len(q), true
	}
	return 0, false
}

func writeIndexAtomic(path string, data []byte, dirMode, fileMode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".lostra-idx-*")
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
	if err := tmp.Chmod(fileMode); err != nil {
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
