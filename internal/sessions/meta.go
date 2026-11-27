package sessions

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"lostra/internal/sessioncrypto"
	"lostra/internal/state"
)

const metaSchemaVersion = 1

// SessionMeta is the per-session sidecar stored at
// .lostra/sessions/<session_id>/meta.json (AES-256-GCM encrypted when a
// sessioncrypto.Codec is configured).
type SessionMeta struct {
	Version         int       `json:"version"`
	SessionID       string    `json:"session_id"`
	Title           string    `json:"title,omitempty"`
	TitleSource     string    `json:"title_source,omitempty"`
	Slug            string    `json:"slug,omitempty"`
	CWD             string    `json:"cwd,omitempty"`
	Role            string    `json:"role,omitempty"`
	Provider        string    `json:"provider,omitempty"`
	Model           string    `json:"model,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	TurnCount       int       `json:"turn_count"`
	ToolCallCount   int       `json:"tool_call_count,omitempty"`
	CheckpointCount int       `json:"checkpoint_count,omitempty"`
	CompactionCount int       `json:"compaction_count,omitempty"`
	FirstPrompt     string    `json:"first_prompt,omitempty"`
	LastPrompt      string    `json:"last_prompt,omitempty"`
	PreviewLines    []string  `json:"preview_lines,omitempty"`
}

// MetaPath returns the canonical sidecar metadata path inside a session directory.
func MetaPath(sessionDir string) string {
	return filepath.Join(sessionDir, "meta.json")
}

// WriteMeta atomically writes meta.json inside sessionDir, encrypting the JSON
// blob with sessioncrypto.AADMeta when codec is non-nil.
func WriteMeta(sessionDir string, meta SessionMeta, codec *sessioncrypto.Codec) error {
	if strings.TrimSpace(sessionDir) == "" {
		return errors.New("sessions: session directory is required")
	}
	meta.Version = metaSchemaVersion
	meta.Title = strings.TrimSpace(meta.Title)
	if meta.Title != "" && meta.Slug == "" {
		meta.Slug = SlugifyTitle(meta.Title)
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("sessions: marshal meta: %w", err)
	}
	path := MetaPath(sessionDir)
	if codec != nil {
		sealed, sErr := codec.SealBlob(data, sessioncrypto.AADMeta)
		if sErr != nil {
			return fmt.Errorf("sessions: encrypt meta: %w", sErr)
		}
		return writeIndexAtomic(path, sealed, 0o700, 0o600)
	}
	return writeIndexAtomic(path, data, 0o755, 0o644)
}

// ReadMeta loads and decodes meta.json from sessionDir, transparently
// decrypting LOSTRAENC1 blobs using codec when encrypted.
func ReadMeta(sessionDir string, codec *sessioncrypto.Codec) (SessionMeta, error) {
	path := MetaPath(sessionDir)
	raw, err := os.ReadFile(path)
	if err != nil {
		return SessionMeta{}, err
	}
	if sessioncrypto.IsEncryptedBlob(raw) {
		if codec == nil {
			return SessionMeta{}, errors.New("sessions: meta.json is encrypted; session key required")
		}
		plain, _, dErr := codec.OpenBlob(raw, sessioncrypto.AADMeta)
		if dErr != nil {
			return SessionMeta{}, fmt.Errorf("sessions: decrypt meta: %w", dErr)
		}
		raw = plain
	}
	var meta SessionMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return SessionMeta{}, fmt.Errorf("sessions: decode meta: %w", err)
	}
	return meta, nil
}

// BuildMetaFromState derives a complete SessionMeta snapshot from a replayed
// SessionState, automatically generating a smart multi-message title if none
// was explicitly recorded.
func BuildMetaFromState(st *state.SessionState, createdAt, updatedAt time.Time) SessionMeta {
	if st == nil {
		return SessionMeta{Version: metaSchemaVersion, CreatedAt: createdAt, UpdatedAt: updatedAt}
	}
	meta := SessionMeta{
		Version:         metaSchemaVersion,
		SessionID:       st.SessionID,
		Title:           strings.TrimSpace(st.Title),
		TitleSource:     st.TitleSource,
		CWD:             st.CWD,
		Role:            st.ActiveRole,
		Provider:        st.ActiveProvider,
		Model:           st.ActiveModel,
		CreatedAt:       createdAt,
		UpdatedAt:       updatedAt,
		TurnCount:       st.TurnCount,
		CheckpointCount: len(st.Checkpoints),
		CompactionCount: st.CompactionCount,
	}

	var titleInputs []TitleInput
	for _, item := range st.Items {
		switch item.Kind {
		case state.ItemUser:
			if meta.FirstPrompt == "" {
				meta.FirstPrompt = item.Text
			}
			meta.LastPrompt = item.Text
			if len(meta.PreviewLines) < 8 {
				meta.PreviewLines = append(meta.PreviewLines, "You: "+oneLine(item.Text, 80))
			}
			if len(titleInputs) < 4 {
				titleInputs = append(titleInputs, TitleInput{Role: "user", Text: item.Text})
			}
		case state.ItemAssistant:
			if strings.TrimSpace(item.Text) != "" {
				if len(meta.PreviewLines) < 8 {
					meta.PreviewLines = append(meta.PreviewLines, "AI: "+oneLine(item.Text, 80))
				}
				if len(titleInputs) < 5 {
					titleInputs = append(titleInputs, TitleInput{Role: "assistant", Text: item.Text})
				}
			}
		case state.ItemTool:
			meta.ToolCallCount++
		}
	}

	if meta.Title == "" && len(titleInputs) > 0 {
		meta.Title = GenerateTitle(titleInputs)
		if len(titleInputs) > 1 {
			meta.TitleSource = "refined"
		} else {
			meta.TitleSource = "auto"
		}
	}
	if meta.Title != "" {
		meta.Slug = SlugifyTitle(meta.Title)
	}
	return meta
}

// DeleteSession safely removes a persisted session directory under sessionsRoot.
func DeleteSession(sessionsRoot, sessionID string) error {
	if strings.TrimSpace(sessionsRoot) == "" {
		return errors.New("sessions: sessionsRoot is required")
	}
	id := strings.TrimSpace(sessionID)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return fmt.Errorf("sessions: invalid session id %q", sessionID)
	}
	target := filepath.Join(sessionsRoot, id)
	rel, err := filepath.Rel(sessionsRoot, target)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("sessions: invalid session target %q", sessionID)
	}
	return os.RemoveAll(target)
}
