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
)

// Sealer encrypts and decrypts store lines (see internal/crypto).
type Sealer interface {
	Seal(plain []byte) ([]byte, error)
	Open(sealed []byte) ([]byte, error)
	// IsSealed reports whether a stored line is sealed.
	IsSealed(line []byte) bool
}

// Store is an append-only NDJSON event log for one session.
type Store struct {
	mu     sync.Mutex
	path   string
	f      *os.File
	seq    int64
	sealer Sealer
	events []Envelope // in-memory copy of persisted events
}

// Open opens or creates the log at path, loading existing events.
func Open(path string, sealer Sealer) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	s := &Store{path: path, sealer: sealer}
	evs, err := ReadFile(path, sealer)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	s.events = evs
	if n := len(evs); n > 0 {
		s.seq = evs[n-1].Seq
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	s.f = f
	return s, nil
}

// Path returns the log path.
func (s *Store) Path() string { return s.path }

// Append assigns the next seq to e, writes it, and returns it.
func (s *Store) Append(e Envelope) (Envelope, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return e, errors.New("event store closed")
	}
	s.seq++
	e.Seq = s.seq
	line, err := json.Marshal(e)
	if err != nil {
		s.seq--
		return e, err
	}
	if s.sealer != nil {
		if line, err = s.sealer.Seal(line); err != nil {
			s.seq--
			return e, err
		}
	}
	line = append(line, '\n')
	if _, err := s.f.Write(line); err != nil {
		s.seq--
		return e, err
	}
	s.events = append(s.events, e)
	return e, nil
}

// Events returns a copy of all persisted events.
func (s *Store) Events() []Envelope {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Envelope(nil), s.events...)
}

// LastSeq returns the newest seq.
func (s *Store) LastSeq() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seq
}

// Sync flushes to disk.
func (s *Store) Sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return nil
	}
	return s.f.Sync()
}

// Close closes the file.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return nil
	}
	err := s.f.Close()
	s.f = nil
	return err
}

// ReadFile loads every event of a log. A torn final line (crash mid-write) is ignored.
func ReadFile(path string, sealer Sealer) ([]Envelope, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return Read(f, sealer)
}

// Read decodes events from r.
func Read(r io.Reader, sealer Sealer) ([]Envelope, error) {
	rd := bufio.NewReaderSize(r, 1<<20)
	var out []Envelope
	lineNo := 0
	for {
		line, err := rd.ReadBytes('\n')
		complete := err == nil
		if err != nil && err != io.EOF {
			return out, err
		}
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			lineNo++
			plain := line
			if sealer != nil && sealer.IsSealed(line) {
				p, oerr := sealer.Open(line)
				if oerr != nil {
					return out, fmt.Errorf("line %d: %w", lineNo, oerr)
				}
				plain = p
			} else if sealer == nil && len(line) > 0 && line[0] != '{' {
				return out, fmt.Errorf("line %d: sealed event but no session key loaded", lineNo)
			}
			var e Envelope
			if uerr := json.Unmarshal(plain, &e); uerr != nil {
				if !complete {
					break // torn tail
				}
				return out, fmt.Errorf("line %d: %w", lineNo, uerr)
			}
			out = append(out, e)
		}
		if !complete {
			break
		}
	}
	return out, nil
}

// WriteAll writes events to a new log file (used by fork and re-encryption).
func WriteAll(path string, evs []Envelope, sealer Sealer) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for _, e := range evs {
		line, err := json.Marshal(e)
		if err != nil {
			f.Close()
			return err
		}
		if sealer != nil {
			if line, err = sealer.Seal(line); err != nil {
				f.Close()
				return err
			}
		}
		w.Write(line)
		w.WriteByte('\n')
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
