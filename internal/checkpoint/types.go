// Package checkpoint defines the shadow-checkpoint manifest and fork metadata
// schemas used for non-polluting workspace snapshots (/undo and /fork).
package checkpoint

import (
	"io/fs"
	"time"
)

// FileSnapshot records the pre-mutation state of a single workspace file.
type FileSnapshot struct {
	Path    string      `json:"path"`
	Existed bool        `json:"existed"`
	Mode    fs.FileMode `json:"mode,omitempty"`
	SHA256  string      `json:"sha256,omitempty"`
	Size    int64       `json:"size,omitempty"`
}

// Manifest links a shadow checkpoint to the session event log and file blobs.
type Manifest struct {
	CheckpointID       string         `json:"checkpoint_id"`
	ParentCheckpointID string         `json:"parent_checkpoint_id,omitempty"`
	SessionID          string         `json:"session_id"`
	EventSeq           uint64         `json:"event_seq"`
	TurnID             string         `json:"turn_id,omitempty"`
	BatchLabel         string         `json:"batch_label"`
	CreatedAt          time.Time      `json:"created_at"`
	Files              []FileSnapshot `json:"files"`
}

// RestoreResult summarizes files restored or removed during /undo.
type RestoreResult struct {
	CheckpointID  string   `json:"checkpoint_id"`
	RestoredFiles []string `json:"restored_files,omitempty"`
	RemovedFiles  []string `json:"removed_files,omitempty"`
}

// ForkMetadata records lineage when branching a conversation via /fork.
type ForkMetadata struct {
	NewSessionID    string    `json:"new_session_id"`
	ParentSessionID string    `json:"parent_session_id"`
	ForkedAtSeq     uint64    `json:"forked_at_seq"`
	CheckpointID    string    `json:"checkpoint_id,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}
