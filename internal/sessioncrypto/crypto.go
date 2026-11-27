// Package sessioncrypto provides transparent at-rest AES-256-GCM encryption
// for lostra session NDJSON logs, session index caches, and clipboard images.
package sessioncrypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// LinePrefix identifies encrypted NDJSON envelope lines.
	LinePrefix = "lostra:enc:v1:"

	// KeySize is the required AES-256 key length in bytes.
	KeySize = 32

	// Domain-separated AAD tags prevent cross-context ciphertext splicing.
	AADEvent     = "lostra:event:v1"
	AADIndex     = "lostra:index:v1"
	AADMeta      = "lostra:meta:v1"
	AADClipboard = "lostra:clipboard:v1"

	envKeyMaterial = "LOSTRA_SESSION_KEY"
	envKeyFile     = "LOSTRA_SESSION_KEY_FILE"
)

// BlobMagic identifies encrypted binary blobs (index cache, clipboard images).
var BlobMagic = []byte("LOSTRAENC1\x00\x01")

var (
	// ErrDecrypt is returned when ciphertext authentication or format validation fails.
	ErrDecrypt = errors.New("sessioncrypto: decryption failed (wrong key or corrupted data)")
	// ErrKeyNotFound is returned when an expected session key file is missing.
	ErrKeyNotFound = errors.New("sessioncrypto: encryption key not found")
)

// Codec seals and opens session lines and binary blobs with AES-256-GCM.
type Codec struct {
	aead cipher.AEAD
}

// NewCodec constructs an AES-256-GCM Codec from a 32-byte key.
func NewCodec(key []byte) (*Codec, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("sessioncrypto: invalid key length %d (want %d)", len(key), KeySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("sessioncrypto: init cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("sessioncrypto: init GCM: %w", err)
	}
	return &Codec{aead: aead}, nil
}

// DefaultKeyPath returns the standard per-user Linux session key path
// (~/.config/lostra/session.key).
func DefaultKeyPath() (string, error) {
	if cfgDir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(cfgDir) != "" {
		return filepath.Join(cfgDir, "lostra", "session.key"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errors.New("sessioncrypto: cannot determine user config or home directory")
	}
	return filepath.Join(home, ".config", "lostra", "session.key"), nil
}

// ResolveKeyPath resolves the key file path from LOSTRA_SESSION_KEY_FILE,
// cfgKeyFile, or DefaultKeyPath(), expanding a leading ~/.
func ResolveKeyPath(cfgKeyFile string) (string, error) {
	if envPath := strings.TrimSpace(os.Getenv(envKeyFile)); envPath != "" {
		return expandTilde(envPath)
	}
	if trimmed := strings.TrimSpace(cfgKeyFile); trimmed != "" {
		return expandTilde(trimmed)
	}
	return DefaultKeyPath()
}

// ParseKeyMaterial parses a key file payload into a 32-byte key.
// Supported formats: 64-char hex, standard/raw base64 encoding 32 bytes, or raw 32 bytes.
func ParseKeyMaterial(raw string) ([]byte, error) {
	if len(raw) == KeySize {
		// Exact 32 raw bytes when no trailing whitespace; check hex/base64 first only if longer.
		return []byte(raw), nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("sessioncrypto: empty key material")
	}
	if len(trimmed) == KeySize*2 {
		if decoded, err := hex.DecodeString(trimmed); err == nil && len(decoded) == KeySize {
			return decoded, nil
		}
	}
	if decoded, err := base64.StdEncoding.DecodeString(trimmed); err == nil && len(decoded) == KeySize {
		return decoded, nil
	}
	if decoded, err := base64.RawStdEncoding.DecodeString(trimmed); err == nil && len(decoded) == KeySize {
		return decoded, nil
	}
	if len(trimmed) == KeySize {
		return []byte(trimmed), nil
	}
	return nil, errors.New("sessioncrypto: invalid key file format (expected 32-byte hex, base64, or raw key)")
}

func parseEnvKeyMaterial(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("sessioncrypto: empty LOSTRA_SESSION_KEY")
	}
	if key, err := ParseKeyMaterial(raw); err == nil {
		return key, nil
	}
	sum := sha256.Sum256([]byte("lostra-session-key-v1:" + trimmed))
	return sum[:], nil
}

// LoadOrCreateCodec loads the session encryption key from LOSTRA_SESSION_KEY or
// the resolved key file, atomically creating a random 0600 key file if absent.
func LoadOrCreateCodec(cfgKeyFile string) (*Codec, string, error) {
	if envKey := os.Getenv(envKeyMaterial); strings.TrimSpace(envKey) != "" {
		key, err := parseEnvKeyMaterial(envKey)
		if err != nil {
			return nil, "", err
		}
		codec, err := NewCodec(key)
		if err != nil {
			return nil, "", err
		}
		return codec, "env:" + envKeyMaterial, nil
	}

	keyPath, err := ResolveKeyPath(cfgKeyFile)
	if err != nil {
		return nil, "", err
	}

	if data, rErr := os.ReadFile(keyPath); rErr == nil {
		key, pErr := ParseKeyMaterial(string(data))
		if pErr != nil {
			return nil, "", fmt.Errorf("sessioncrypto: read key %s: %w", keyPath, pErr)
		}
		_ = os.Chmod(keyPath, 0o600)
		codec, cErr := NewCodec(key)
		if cErr != nil {
			return nil, "", cErr
		}
		return codec, keyPath, nil
	} else if !errors.Is(rErr, os.ErrNotExist) {
		return nil, "", fmt.Errorf("sessioncrypto: read key %s: %w", keyPath, rErr)
	}

	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return nil, "", fmt.Errorf("sessioncrypto: create key dir: %w", err)
	}

	key := make([]byte, KeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, "", fmt.Errorf("sessioncrypto: generate random key: %w", err)
	}
	encoded := []byte(hex.EncodeToString(key) + "\n")

	f, err := os.OpenFile(keyPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			// Concurrent startup race: read the winner's key file.
			data, rErr := os.ReadFile(keyPath)
			if rErr != nil {
				return nil, "", fmt.Errorf("sessioncrypto: read key %s: %w", keyPath, rErr)
			}
			existingKey, pErr := ParseKeyMaterial(string(data))
			if pErr != nil {
				return nil, "", fmt.Errorf("sessioncrypto: read key %s: %w", keyPath, pErr)
			}
			codec, cErr := NewCodec(existingKey)
			if cErr != nil {
				return nil, "", cErr
			}
			return codec, keyPath, nil
		}
		return nil, "", fmt.Errorf("sessioncrypto: create key %s: %w", keyPath, err)
	}

	writeErr := func() error {
		if _, wErr := f.Write(encoded); wErr != nil {
			return wErr
		}
		if sErr := f.Sync(); sErr != nil {
			return sErr
		}
		return f.Close()
	}()
	if writeErr != nil {
		_ = f.Close()
		_ = os.Remove(keyPath)
		return nil, "", fmt.Errorf("sessioncrypto: write key %s: %w", keyPath, writeErr)
	}

	codec, err := NewCodec(key)
	if err != nil {
		return nil, "", err
	}
	return codec, keyPath, nil
}

// LoadCodecIfExists loads an existing session codec without creating a new key
// file on disk. If no key file exists and LOSTRA_SESSION_KEY is unset, it
// returns (nil, keyPath, nil).
func LoadCodecIfExists(cfgKeyFile string) (*Codec, string, error) {
	if envKey := os.Getenv(envKeyMaterial); strings.TrimSpace(envKey) != "" {
		key, err := parseEnvKeyMaterial(envKey)
		if err != nil {
			return nil, "", err
		}
		codec, err := NewCodec(key)
		if err != nil {
			return nil, "", err
		}
		return codec, "env:" + envKeyMaterial, nil
	}

	keyPath, err := ResolveKeyPath(cfgKeyFile)
	if err != nil {
		return nil, "", err
	}

	data, err := os.ReadFile(keyPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, keyPath, nil
		}
		return nil, "", fmt.Errorf("sessioncrypto: read key %s: %w", keyPath, err)
	}
	key, err := ParseKeyMaterial(string(data))
	if err != nil {
		return nil, "", fmt.Errorf("sessioncrypto: read key %s: %w", keyPath, err)
	}
	codec, err := NewCodec(key)
	if err != nil {
		return nil, "", err
	}
	return codec, keyPath, nil
}

// IsEncryptedLine reports whether an NDJSON line carries the lostra encryption prefix.
func IsEncryptedLine(line []byte) bool {
	return bytes.HasPrefix(bytes.TrimSpace(line), []byte(LinePrefix))
}

// SealLine encrypts plaintext and returns a single-line prefix+base64 record.
func (c *Codec) SealLine(plaintext []byte, aad string) ([]byte, error) {
	if c == nil || c.aead == nil {
		return nil, errors.New("sessioncrypto: nil codec")
	}
	sealed, err := c.sealRaw(plaintext, aad)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(LinePrefix)+base64.StdEncoding.EncodedLen(len(sealed)))
	copy(out, LinePrefix)
	base64.StdEncoding.Encode(out[len(LinePrefix):], sealed)
	return out, nil
}

// OpenLine decrypts an encrypted NDJSON line. If the line does not carry
// LinePrefix, it returns (nil, false, nil) without error.
func (c *Codec) OpenLine(line []byte, aad string) ([]byte, bool, error) {
	trimmed := bytes.TrimSpace(line)
	if !bytes.HasPrefix(trimmed, []byte(LinePrefix)) {
		return nil, false, nil
	}
	if c == nil || c.aead == nil {
		return nil, true, ErrKeyNotFound
	}
	encoded := trimmed[len(LinePrefix):]
	raw := make([]byte, base64.StdEncoding.DecodedLen(len(encoded)))
	n, err := base64.StdEncoding.Decode(raw, encoded)
	if err != nil {
		return nil, true, fmt.Errorf("%w: invalid base64", ErrDecrypt)
	}
	plain, err := c.openRaw(raw[:n], aad)
	if err != nil {
		return nil, true, err
	}
	return plain, true, nil
}

// IsEncryptedBlob reports whether data begins with the encrypted blob magic header.
func IsEncryptedBlob(data []byte) bool {
	return bytes.HasPrefix(data, BlobMagic)
}

// SealBlob encrypts arbitrary binary data with BlobMagic prefix.
func (c *Codec) SealBlob(plaintext []byte, aad string) ([]byte, error) {
	if c == nil || c.aead == nil {
		return nil, errors.New("sessioncrypto: nil codec")
	}
	sealed, err := c.sealRaw(plaintext, aad)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(BlobMagic)+len(sealed))
	copy(out, BlobMagic)
	copy(out[len(BlobMagic):], sealed)
	return out, nil
}

// OpenBlob decrypts a binary blob encrypted with SealBlob. If data does not
// start with BlobMagic, it returns (nil, false, nil).
func (c *Codec) OpenBlob(data []byte, aad string) ([]byte, bool, error) {
	if !IsEncryptedBlob(data) {
		return nil, false, nil
	}
	if c == nil || c.aead == nil {
		return nil, true, ErrKeyNotFound
	}
	plain, err := c.openRaw(data[len(BlobMagic):], aad)
	if err != nil {
		return nil, true, err
	}
	return plain, true, nil
}

func (c *Codec) sealRaw(plaintext []byte, aad string) ([]byte, error) {
	nonceSize := c.aead.NonceSize()
	out := make([]byte, nonceSize, nonceSize+len(plaintext)+c.aead.Overhead())
	if _, err := io.ReadFull(rand.Reader, out[:nonceSize]); err != nil {
		return nil, fmt.Errorf("sessioncrypto: read nonce: %w", err)
	}
	var aadBytes []byte
	if aad != "" {
		aadBytes = []byte(aad)
	}
	return c.aead.Seal(out, out[:nonceSize], plaintext, aadBytes), nil
}

func (c *Codec) openRaw(ciphertext []byte, aad string) ([]byte, error) {
	nonceSize := c.aead.NonceSize()
	if len(ciphertext) < nonceSize+c.aead.Overhead() {
		return nil, ErrDecrypt
	}
	nonce := ciphertext[:nonceSize]
	ct := ciphertext[nonceSize:]
	var aadBytes []byte
	if aad != "" {
		aadBytes = []byte(aad)
	}
	plain, err := c.aead.Open(nil, nonce, ct, aadBytes)
	if err != nil {
		return nil, ErrDecrypt
	}
	return plain, nil
}

func expandTilde(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", errors.New("sessioncrypto: cannot expand ~ without home directory")
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}
