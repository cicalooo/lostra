package event

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"lostra/internal/sessioncrypto"
)

// StoreOption configures an append-only NDJSON event Store.
type StoreOption func(*Store)

// WithSyncEveryWrite forces os.File.Sync after every appended event.
func WithSyncEveryWrite(sync bool) StoreOption {
	return func(s *Store) {
		s.syncOnWrite = sync
	}
}

// WithCodec attaches a sessioncrypto.Codec so events are encrypted line-by-line
// on disk and decrypted transparently on open/replay.
func WithCodec(codec *sessioncrypto.Codec) StoreOption {
	return func(s *Store) {
		s.codec = codec
	}
}

// Store persists session events to an append-only NDJSON file with strictly
// monotonic sequence numbers.
type Store struct {
	mu          sync.Mutex
	path        string
	file        *os.File
	nextSeq     uint64
	syncOnWrite bool
	codec       *sessioncrypto.Codec
	closed      bool
}

// OpenStore opens or creates an append-only NDJSON event store at path.
// If the file already contains events, the existing sequence high-water mark is
// scanned so subsequent appends continue monotonically.
func OpenStore(path string, opts ...StoreOption) (*Store, error) {
	if path == "" {
		return nil, errors.New("event: store path is required")
	}

	s := &Store{
		path: path,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	dirMode := os.FileMode(0o755)
	fileMode := os.FileMode(0o644)
	if s.codec != nil {
		dirMode = 0o700
		fileMode = 0o600
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("event: create store dir %s: %w", dir, err)
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, fileMode)
	if err != nil {
		return nil, fmt.Errorf("event: open store %s: %w", path, err)
	}
	if s.codec != nil {
		_ = os.Chmod(path, 0o600)
	}

	var maxSeq uint64
	if err := ReplayWithCodec(f, s.codec, func(env Envelope) error {
		if env.Seq > maxSeq {
			maxSeq = env.Seq
		}
		return nil
	}); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("event: scan existing store %s: %w", path, err)
	}

	s.file = f
	s.nextSeq = maxSeq + 1
	return s, nil
}

// Path returns the filesystem path of the backing NDJSON file.
func (s *Store) Path() string {
	return s.path
}

// Append assigns a monotonic Seq (and default Version, ID, TS if missing),
// validates the envelope, and writes it as a single NDJSON line.
func (s *Store) Append(env Envelope) (Envelope, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.file == nil {
		return Envelope{}, errors.New("event: store is closed")
	}

	if env.Version == 0 {
		env.Version = SchemaVersion
	}
	if env.ID == "" {
		env.ID = NewID("evt")
	}
	if env.TS.IsZero() {
		env.TS = time.Now().UTC()
	} else {
		env.TS = env.TS.UTC()
	}
	if len(env.Payload) == 0 {
		env.Payload = json.RawMessage(`{}`)
	}

	env.Seq = s.nextSeq
	if err := env.Validate(); err != nil {
		return Envelope{}, err
	}

	line, err := json.Marshal(env)
	if err != nil {
		return Envelope{}, fmt.Errorf("event: marshal envelope: %w", err)
	}
	if s.codec != nil {
		sealed, sErr := s.codec.SealLine(line, sessioncrypto.AADEvent)
		if sErr != nil {
			return Envelope{}, fmt.Errorf("event: encrypt envelope: %w", sErr)
		}
		line = sealed
	}
	line = append(line, '\n')

	if _, err := s.file.Write(line); err != nil {
		return Envelope{}, fmt.Errorf("event: write envelope: %w", err)
	}
	if s.syncOnWrite {
		if err := s.file.Sync(); err != nil {
			return Envelope{}, fmt.Errorf("event: sync store: %w", err)
		}
	}

	s.nextSeq++
	return env, nil
}

// Close flushes and closes the underlying file handle idempotently.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true
	if s.file != nil {
		err := s.file.Close()
		s.file = nil
		return err
	}
	return nil
}

// Replay streams an NDJSON reader line-by-line using bufio.Reader so large
// payloads (diffs or tool outputs > 64 KB) never hit bufio.Scanner limits.
func Replay(r io.Reader, fn func(Envelope) error) error {
	return ReplayWithCodec(r, nil, fn)
}

// ReplayWithCodec streams an NDJSON reader line-by-line, transparently
// decrypting encrypted lines using codec when present.
func ReplayWithCodec(r io.Reader, codec *sessioncrypto.Codec, fn func(Envelope) error) error {
	if r == nil {
		return errors.New("event: replay reader is nil")
	}
	if fn == nil {
		return errors.New("event: replay callback is nil")
	}

	br := bufio.NewReaderSize(r, 64*1024)
	lineNo := 0
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			lineNo++
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				if sessioncrypto.IsEncryptedLine(trimmed) {
					if codec == nil {
						return fmt.Errorf("event: NDJSON line %d is encrypted; load session encryption key to read", lineNo)
					}
					plain, _, dErr := codec.OpenLine(trimmed, sessioncrypto.AADEvent)
					if dErr != nil {
						return fmt.Errorf("event: decrypt NDJSON line %d: %w", lineNo, dErr)
					}
					trimmed = plain
				}
				var env Envelope
				if uErr := json.Unmarshal(trimmed, &env); uErr != nil {
					return fmt.Errorf("event: parse NDJSON line %d: %w", lineNo, uErr)
				}
				if vErr := env.Validate(); vErr != nil {
					return fmt.Errorf("event: invalid envelope at line %d: %w", lineNo, vErr)
				}
				if cbErr := fn(env); cbErr != nil {
					return cbErr
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("event: read NDJSON line %d: %w", lineNo+1, err)
		}
	}
}

// ReadAll reads and validates every Envelope from an NDJSON file path.
func ReadAll(path string) ([]Envelope, error) {
	return ReadAllWithCodec(path, nil)
}

// ReadAllWithCodec reads and validates every Envelope from an NDJSON file path,
// decrypting encrypted lines with codec.
func ReadAllWithCodec(path string, codec *sessioncrypto.Codec) ([]Envelope, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("event: open %s: %w", path, err)
	}
	defer f.Close()

	var out []Envelope
	if err := ReplayWithCodec(f, codec, func(env Envelope) error {
		out = append(out, env)
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}
