// Package crypto seals session data at rest with AES-256-GCM.
package crypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const linePrefix = "enc1:"

var filePrefix = []byte("LOSTRAENC1\n")

// Key seals and opens data. It implements event.Sealer.
type Key struct {
	aead cipher.AEAD
}

// LoadKey reads a 32-byte key (raw or hex) from path.
func LoadKey(path string) (*Key, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("session key %s is readable by others (chmod 600 it)", path)
	}
	raw := b
	if s := strings.TrimSpace(string(b)); len(s) == 64 {
		if d, err := hex.DecodeString(s); err == nil {
			raw = d
		}
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("session key must be 32 bytes (or 64 hex chars), got %d", len(raw))
	}
	return NewKey(raw)
}

// NewKey wraps a raw 32-byte key.
func NewKey(raw []byte) (*Key, error) {
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Key{aead: aead}, nil
}

// Generate writes a new random hex key to path (0600) and loads it.
func Generate(path string) (*Key, error) {
	if _, err := os.Stat(path); err == nil {
		return nil, fmt.Errorf("%s already exists", path)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(hex.EncodeToString(raw)+"\n"), 0o600); err != nil {
		return nil, err
	}
	return NewKey(raw)
}

func (k *Key) seal(plain []byte) []byte {
	nonce := make([]byte, k.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	return k.aead.Seal(nonce, nonce, plain, nil)
}

func (k *Key) open(sealed []byte) ([]byte, error) {
	n := k.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("sealed data too short")
	}
	return k.aead.Open(nil, sealed[:n], sealed[n:], nil)
}

// Seal encrypts one store line.
func (k *Key) Seal(plain []byte) ([]byte, error) {
	return []byte(linePrefix + base64.RawStdEncoding.EncodeToString(k.seal(plain))), nil
}

// Open decrypts one store line.
func (k *Key) Open(line []byte) ([]byte, error) {
	if !k.IsSealed(line) {
		return line, nil
	}
	raw, err := base64.RawStdEncoding.DecodeString(string(line[len(linePrefix):]))
	if err != nil {
		return nil, err
	}
	p, err := k.open(raw)
	if err != nil {
		return nil, errors.New("cannot decrypt session data (wrong session key?)")
	}
	return p, nil
}

// IsSealed reports whether a line is sealed.
func (k *Key) IsSealed(line []byte) bool { return bytes.HasPrefix(line, []byte(linePrefix)) }

// SealFile encrypts a whole blob (media, index).
func (k *Key) SealFile(plain []byte) []byte {
	return append(append([]byte{}, filePrefix...), k.seal(plain)...)
}

// OpenFile decrypts a blob; unsealed data passes through.
func (k *Key) OpenFile(data []byte) ([]byte, error) {
	if !bytes.HasPrefix(data, filePrefix) {
		return data, nil
	}
	return k.open(data[len(filePrefix):])
}

// IsSealedFile reports whether a blob is sealed.
func IsSealedFile(data []byte) bool { return bytes.HasPrefix(data, filePrefix) }
