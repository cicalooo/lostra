// Package session manages session directories: event logs, metadata, media,
// listing, resume and fork. Sessions live in lostra's state dir, grouped per
// workspace, so nothing is written into the user's repository.
package session

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"lostra/internal/crypto"
	"lostra/internal/event"
)

// Meta is a session's summary, stored in meta.json.
type Meta struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Workspace string    `json:"workspace"`
	Created   time.Time `json:"created"`
	Updated   time.Time `json:"updated"`
	Turns     int       `json:"turns"`
	Parent    string    `json:"parent,omitempty"`
	Engine    string    `json:"engine,omitempty"`
	Model     string    `json:"model,omitempty"`
	Encrypted bool      `json:"encrypted,omitempty"`
	Preview   string    `json:"preview,omitempty"` // first prompt, truncated
}

// Manager owns the sessions of one workspace.
type Manager struct {
	Workspace string
	Root      string // <state>/workspaces/<slug>-<hash>
	Key       *crypto.Key
}

var slugRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// NewManager returns the manager for workspace ws under stateDir.
func NewManager(stateDir, ws string, key *crypto.Key) *Manager {
	sum := sha256.Sum256([]byte(ws))
	slug := slugRe.ReplaceAllString(filepath.Base(ws), "_")
	return &Manager{Workspace: ws, Root: filepath.Join(stateDir, "workspaces", slug+"-"+hex.EncodeToString(sum[:4])), Key: key}
}

// ShadowDir is the workspace's checkpoint repository.
func (m *Manager) ShadowDir() string { return filepath.Join(m.Root, "shadow.git") }

func (m *Manager) dir(id string) string { return filepath.Join(m.Root, "sessions", id) }

func (m *Manager) sealer() event.Sealer {
	if m.Key == nil {
		return nil
	}
	return m.Key
}

// NewID returns a time-sortable session id.
func NewID() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return "ses_" + time.Now().UTC().Format("20060102T150405") + "_" + hex.EncodeToString(b)
}

// Session is an open session.
type Session struct {
	ID    string
	Dir   string
	Store *event.Store
	mgr   *Manager
	meta  Meta
}

// Create starts a new session and writes its session_started event.
func (m *Manager) Create(start event.SessionStartedP) (*Session, error) {
	id := NewID()
	start.Workspace = m.Workspace
	start.Encrypted = m.Key != nil
	s, err := m.open(id)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	s.meta = Meta{ID: id, Workspace: m.Workspace, Created: now, Updated: now, Parent: start.ParentID,
		Engine: start.Engine, Model: start.Model, Encrypted: m.Key != nil}
	if _, err := s.Store.Append(event.New(id, "", event.SessionStarted, start)); err != nil {
		return nil, err
	}
	return s, s.saveMeta()
}

// Open opens an existing session.
func (m *Manager) Open(id string) (*Session, error) {
	if _, err := os.Stat(filepath.Join(m.dir(id), "events.ndjson")); err != nil {
		// allow unique prefixes
		metas, lerr := m.List()
		if lerr != nil {
			return nil, err
		}
		var hits []string
		for _, mt := range metas {
			if strings.HasPrefix(mt.ID, id) || strings.HasPrefix(strings.TrimPrefix(mt.ID, "ses_"), id) {
				hits = append(hits, mt.ID)
			}
		}
		if len(hits) != 1 {
			return nil, fmt.Errorf("session %q not found (%d matches)", id, len(hits))
		}
		id = hits[0]
	}
	s, err := m.open(id)
	if err != nil {
		return nil, err
	}
	if mt, err := m.readMeta(id); err == nil {
		s.meta = mt
	} else {
		s.meta = Meta{ID: id, Workspace: m.Workspace}
	}
	return s, nil
}

func (m *Manager) open(id string) (*Session, error) {
	dir := m.dir(id)
	if err := os.MkdirAll(filepath.Join(dir, "media"), 0o700); err != nil {
		return nil, err
	}
	st, err := event.Open(filepath.Join(dir, "events.ndjson"), m.sealer())
	if err != nil {
		return nil, err
	}
	return &Session{ID: id, Dir: dir, Store: st, mgr: m}, nil
}

// Latest returns the most recently updated session id.
func (m *Manager) Latest() (string, error) {
	metas, err := m.List()
	if err != nil {
		return "", err
	}
	if len(metas) == 0 {
		return "", errors.New("no sessions in this workspace")
	}
	return metas[0].ID, nil
}

// List returns all sessions, newest first.
func (m *Manager) List() ([]Meta, error) {
	ents, err := os.ReadDir(filepath.Join(m.Root, "sessions"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Meta
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		mt, err := m.readMeta(e.Name())
		if err != nil {
			mt = Meta{ID: e.Name(), Title: "(unreadable: " + err.Error() + ")"}
			if st, serr := os.Stat(filepath.Join(m.dir(e.Name()), "events.ndjson")); serr == nil {
				mt.Updated = st.ModTime()
			}
		}
		out = append(out, mt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	return out, nil
}

func (m *Manager) readMeta(id string) (Meta, error) {
	var mt Meta
	b, err := os.ReadFile(filepath.Join(m.dir(id), "meta.json"))
	if err != nil {
		return mt, err
	}
	if crypto.IsSealedFile(b) {
		if m.Key == nil {
			return Meta{ID: id, Title: "(encrypted)", Encrypted: true}, nil
		}
		if b, err = m.Key.OpenFile(b); err != nil {
			return mt, err
		}
	}
	return mt, json.Unmarshal(b, &mt)
}

// Delete removes a session directory.
func (m *Manager) Delete(id string) error {
	if id == "" || strings.ContainsAny(id, "/\\") {
		return fmt.Errorf("bad session id %q", id)
	}
	return os.RemoveAll(m.dir(id))
}

// Fork copies events up to atSeq (0 = all) into a new session.
func (m *Manager) Fork(src *Session, atSeq int64) (*Session, error) {
	evs := src.Store.Events()
	id := NewID()
	var out []event.Envelope
	var seq int64
	for _, e := range evs {
		if atSeq > 0 && e.Seq > atSeq {
			break
		}
		seq++
		e.Session, e.Seq = id, seq
		if e.Type == event.SessionStarted {
			var p event.SessionStartedP
			_ = e.Decode(&p)
			p.ParentID, p.ForkSeq = src.ID, atSeq
			e = event.New(id, "", event.SessionStarted, p)
			e.Seq = seq
		}
		out = append(out, e)
	}
	dir := m.dir(id)
	if err := event.WriteAll(filepath.Join(dir, "events.ndjson"), out, m.sealer()); err != nil {
		return nil, err
	}
	// media files are referenced by name: copy them
	if ents, err := os.ReadDir(filepath.Join(src.Dir, "media")); err == nil {
		_ = os.MkdirAll(filepath.Join(dir, "media"), 0o700)
		for _, e := range ents {
			if b, err := os.ReadFile(filepath.Join(src.Dir, "media", e.Name())); err == nil {
				_ = os.WriteFile(filepath.Join(dir, "media", e.Name()), b, 0o600)
			}
		}
	}
	s, err := m.Open(id)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	s.meta = src.meta
	s.meta.ID, s.meta.Parent, s.meta.Created, s.meta.Updated = id, src.ID, now, now
	if s.meta.Title != "" {
		s.meta.Title = "fork: " + s.meta.Title
	}
	return s, s.saveMeta()
}

// Meta returns the session's metadata.
func (s *Session) Meta() Meta { return s.meta }

// UpdateMeta mutates and saves metadata.
func (s *Session) UpdateMeta(fn func(*Meta)) error {
	fn(&s.meta)
	s.meta.Updated = time.Now().UTC()
	return s.saveMeta()
}

func (s *Session) saveMeta() error {
	b, err := json.MarshalIndent(s.meta, "", "  ")
	if err != nil {
		return err
	}
	if s.mgr.Key != nil {
		b = s.mgr.Key.SealFile(b)
	}
	tmp := filepath.Join(s.Dir, "meta.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.Dir, "meta.json"))
}

// SaveMedia stores an attachment (sealed when encryption is on).
func (s *Session) SaveMedia(name, mime string, data []byte) (event.Attachment, error) {
	sum := sha256.Sum256(data)
	ext := filepath.Ext(name)
	file := hex.EncodeToString(sum[:8]) + ext
	out := data
	if s.mgr.Key != nil {
		out = s.mgr.Key.SealFile(data)
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "media", file), out, 0o600); err != nil {
		return event.Attachment{}, err
	}
	kind := "image"
	if strings.HasPrefix(mime, "video/") {
		kind = "video"
	}
	return event.Attachment{Kind: kind, Name: name, MIME: mime, File: file}, nil
}

// LoadMedia reads an attachment back.
func (s *Session) LoadMedia(a event.Attachment) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(s.Dir, "media", filepath.Base(a.File)))
	if err != nil {
		return nil, err
	}
	if s.mgr.Key != nil {
		return s.mgr.Key.OpenFile(b)
	}
	if crypto.IsSealedFile(b) {
		return nil, errors.New("attachment is encrypted and no session key is loaded")
	}
	return b, nil
}

// Close closes the event store.
func (s *Session) Close() error { return s.Store.Close() }
