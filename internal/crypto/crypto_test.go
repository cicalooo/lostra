package crypto

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeyLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.key")
	k, err := Generate(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	k2, err := LoadKey(path)
	if err != nil {
		t.Fatal(err)
	}
	line, _ := k.Seal([]byte(`{"x":1}`))
	if !k.IsSealed(line) || strings.Contains(string(line), `"x"`) {
		t.Fatalf("sealed %q", line)
	}
	if plain, err := k2.Open(line); err != nil || string(plain) != `{"x":1}` {
		t.Fatalf("%q %v", plain, err)
	}
	line[len(line)-3] ^= 1
	if _, err := k2.Open(line); err == nil {
		t.Fatal("tampered line opened")
	}
	f := k.SealFile([]byte("img"))
	if !IsSealedFile(f) {
		t.Fatal("file not marked")
	}
	if b, err := k2.OpenFile(f); err != nil || string(b) != "img" {
		t.Fatal(err)
	}
	os.Chmod(path, 0o644)
	if _, err := LoadKey(path); err == nil {
		t.Fatal("world-readable key accepted")
	}
	other, _ := Generate(filepath.Join(t.TempDir(), "k"))
	if _, err := other.OpenFile(f); err == nil {
		t.Fatal("wrong key opened file")
	}
}
