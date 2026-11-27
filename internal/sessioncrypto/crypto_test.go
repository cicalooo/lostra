package sessioncrypto

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOrCreateCodecAndReload(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "nested", "session.key")
	t.Setenv("LOSTRA_SESSION_KEY_FILE", keyPath)
	t.Setenv("LOSTRA_SESSION_KEY", "")

	c1, usedPath, err := LoadOrCreateCodec("")
	if err != nil {
		t.Fatalf("LoadOrCreateCodec: %v", err)
	}
	if usedPath != keyPath {
		t.Fatalf("usedPath = %q, want %q", usedPath, keyPath)
	}

	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat keyPath: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("key file permissions = %#o, want 0600", perm)
	}

	sealed, err := c1.SealLine([]byte(`{"secret":"top secret prompt"}`), AADEvent)
	if err != nil {
		t.Fatalf("SealLine: %v", err)
	}
	if !IsEncryptedLine(sealed) {
		t.Fatalf("expected encrypted line prefix, got %q", sealed)
	}
	if bytes.Contains(sealed, []byte("top secret")) {
		t.Fatalf("sealed line leaked plaintext: %q", sealed)
	}

	c2, usedPath2, err := LoadCodecIfExists("")
	if err != nil {
		t.Fatalf("LoadCodecIfExists: %v", err)
	}
	if usedPath2 != keyPath || c2 == nil {
		t.Fatalf("LoadCodecIfExists returned (%v, %q), want non-nil codec and %q", c2, usedPath2, keyPath)
	}

	plain, enc, err := c2.OpenLine(sealed, AADEvent)
	if err != nil || !enc {
		t.Fatalf("OpenLine: enc=%v err=%v", enc, err)
	}
	if string(plain) != `{"secret":"top secret prompt"}` {
		t.Fatalf("decrypted = %q", plain)
	}
}

func TestLoadCodecIfExistsMissing(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "missing.key")
	t.Setenv("LOSTRA_SESSION_KEY_FILE", keyPath)
	t.Setenv("LOSTRA_SESSION_KEY", "")

	c, path, err := LoadCodecIfExists("")
	if err != nil {
		t.Fatalf("LoadCodecIfExists: %v", err)
	}
	if c != nil {
		t.Fatalf("expected nil codec when key file missing, got %v", c)
	}
	if path != keyPath {
		t.Fatalf("path = %q, want %q", path, keyPath)
	}
	if _, statErr := os.Stat(keyPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("LoadCodecIfExists must not create key file, stat err = %v", statErr)
	}
}

func TestEnvPassphraseAndKeyFormats(t *testing.T) {
	t.Setenv("LOSTRA_SESSION_KEY_FILE", filepath.Join(t.TempDir(), "unused.key"))
	t.Setenv("LOSTRA_SESSION_KEY", "my-passphrase-for-linux-host")

	c1, src, err := LoadOrCreateCodec("")
	if err != nil {
		t.Fatalf("LoadOrCreateCodec env: %v", err)
	}
	if !strings.HasPrefix(src, "env:") {
		t.Fatalf("expected env source, got %q", src)
	}
	sealed, err := c1.SealBlob([]byte("hello binary payload"), AADClipboard)
	if err != nil {
		t.Fatalf("SealBlob: %v", err)
	}

	c2, _, err := LoadCodecIfExists("")
	if err != nil {
		t.Fatalf("LoadCodecIfExists env: %v", err)
	}
	plain, enc, err := c2.OpenBlob(sealed, AADClipboard)
	if err != nil || !enc || string(plain) != "hello binary payload" {
		t.Fatalf("OpenBlob failed: plain=%q enc=%v err=%v", plain, enc, err)
	}

	// Verify ParseKeyMaterial supports hex, base64, raw, and rejects garbage.
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	for _, encoded := range []string{
		hex.EncodeToString(raw[:]) + "\n",
		base64.StdEncoding.EncodeToString(raw[:]) + "\n",
		base64.RawStdEncoding.EncodeToString(raw[:]),
		string(raw[:]),
	} {
		parsed, pErr := ParseKeyMaterial(encoded)
		if pErr != nil || !bytes.Equal(parsed, raw[:]) {
			t.Fatalf("ParseKeyMaterial failed for format %q: err=%v", encoded, pErr)
		}
	}
	if _, err := ParseKeyMaterial("corrupted-short-key"); err == nil {
		t.Fatal("expected error for corrupted key file material")
	}
}

func TestWrongKeyTamperAndPlaintextPassthrough(t *testing.T) {
	k1 := make([]byte, 32)
	k2 := make([]byte, 32)
	k2[0] = 1
	c1, _ := NewCodec(k1)
	c2, _ := NewCodec(k2)

	line, _ := c1.SealLine([]byte(`{"a":1}`), AADEvent)
	if _, _, err := c2.OpenLine(line, AADEvent); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("expected ErrDecrypt for wrong key line, got %v", err)
	}
	if _, _, err := c1.OpenLine(line, AADIndex); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("expected ErrDecrypt for wrong AAD line, got %v", err)
	}
	tampered := append([]byte(nil), line...)
	tampered[len(tampered)-2] ^= 0xff
	if _, _, err := c1.OpenLine(tampered, AADEvent); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("expected ErrDecrypt for tampered line, got %v", err)
	}

	plain, enc, err := c1.OpenLine([]byte(`{"v":1}`), AADEvent)
	if err != nil || enc || plain != nil {
		t.Fatalf("plaintext line passthrough failed: plain=%v enc=%v err=%v", plain, enc, err)
	}

	blob, _ := c1.SealBlob([]byte("PNGDATA"), AADClipboard)
	if !IsEncryptedBlob(blob) {
		t.Fatal("expected BlobMagic header")
	}
	if _, _, err := c2.OpenBlob(blob, AADClipboard); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("expected ErrDecrypt for wrong key blob, got %v", err)
	}
	if _, _, err := c1.OpenBlob(blob, AADIndex); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("expected ErrDecrypt for wrong AAD blob, got %v", err)
	}
	plainBlob, encBlob, err := c1.OpenBlob([]byte("plain-png"), AADClipboard)
	if err != nil || encBlob || plainBlob != nil {
		t.Fatalf("plaintext blob passthrough failed: plain=%v enc=%v err=%v", plainBlob, encBlob, err)
	}
}
