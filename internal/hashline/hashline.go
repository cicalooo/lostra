// Package hashline implements deterministic 3-hex content anchors for
// line-oriented file reads and conflict-checked edits.
package hashline

import (
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
)

// Anchor identifies a specific line number and its expected 3-hex content hash.
type Anchor struct {
	Line int    `json:"line"`
	Hash string `json:"hash"`
}

// EditOpKind identifies a hash-anchored mutation operation.
type EditOpKind string

const (
	EditReplace     EditOpKind = "replace"
	EditInsertAfter EditOpKind = "insert_after"
	EditDelete      EditOpKind = "delete"
)

// EditOp describes a single hash-anchored line edit.
type EditOp struct {
	Kind    EditOpKind `json:"kind"`
	Start   Anchor     `json:"start"`
	End     *Anchor    `json:"end,omitempty"`
	NewText string     `json:"new_text,omitempty"`
}

// HashMismatchError is returned when an edit anchor does not match the current
// file contents on disk.
type HashMismatchError struct {
	Path         string `json:"path"`
	Line         int    `json:"line"`
	ExpectedHash string `json:"expected_hash"`
	ActualHash   string `json:"actual_hash"`
	Context      string `json:"context,omitempty"`
}

// Error implements the error interface with a crisp diagnostic message.
func (e *HashMismatchError) Error() string {
	return fmt.Sprintf("hashline mismatch at %s:%d: expected %s, got %s", e.Path, e.Line, e.ExpectedHash, e.ActualHash)
}

// HashLine computes the canonical 3-lowercase-hex-digit hash for a line after
// stripping any trailing \r\n or \n line ending.
func HashLine(line string) string {
	normalized := strings.TrimSuffix(line, "\n")
	normalized = strings.TrimSuffix(normalized, "\r")
	sum := sha256.Sum256([]byte(normalized))
	top12 := (uint16(sum[0]) << 4) | (uint16(sum[1]) >> 4)
	return fmt.Sprintf("%03x", top12)
}

// FormatLine formats a 1-indexed line with its anchor hash (e.g. "42:a3f| code").
func FormatLine(lineNo int, content string) string {
	normalized := strings.TrimSuffix(content, "\n")
	normalized = strings.TrimSuffix(normalized, "\r")
	return fmt.Sprintf("%d:%s| %s", lineNo, HashLine(normalized), normalized)
}

// FormatRange formats a contiguous slice of lines starting at startLine (1-indexed).
func FormatRange(lines []string, startLine int) string {
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(FormatLine(startLine+i, line))
	}
	return b.String()
}

// ParseAnchor parses a "<line>:<3hex>" anchor string (e.g. "42:a3f").
func ParseAnchor(s string) (Anchor, error) {
	trimmed := strings.TrimSpace(s)
	parts := strings.Split(trimmed, ":")
	if len(parts) != 2 {
		return Anchor{}, fmt.Errorf("hashline: invalid anchor %q (expected <line>:<hash>)", s)
	}
	lineNo, err := strconv.Atoi(parts[0])
	if err != nil || lineNo <= 0 {
		return Anchor{}, fmt.Errorf("hashline: invalid line number in anchor %q", s)
	}
	hash := strings.ToLower(parts[1])
	if len(hash) != 3 {
		return Anchor{}, fmt.Errorf("hashline: hash must be 3 hex characters in anchor %q", s)
	}
	for i := 0; i < len(hash); i++ {
		c := hash[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return Anchor{}, fmt.Errorf("hashline: non-hex hash in anchor %q", s)
		}
	}
	return Anchor{Line: lineNo, Hash: hash}, nil
}
