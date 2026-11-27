package clipboard

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"lostra/internal/sessioncrypto"
)

func TestWriteAndReadEncryptedClipboardImage(t *testing.T) {
	dir := t.TempDir()
	key := bytes.Repeat([]byte{0x42}, 32)
	codec, err := sessioncrypto.NewCodec(key)
	if err != nil {
		t.Fatal(err)
	}
	wrongKey := bytes.Repeat([]byte{0x43}, 32)
	wrongCodec, _ := sessioncrypto.NewCodec(wrongKey)

	pngBytes := append([]byte("\x89PNG\r\n\x1a\n"), []byte("secret-clipboard-screenshot-pixels")...)
	savedPath, err := WriteImageBytes(dir, ".png", pngBytes, codec)
	if err != nil {
		t.Fatalf("WriteImageBytes: %v", err)
	}

	info, err := os.Stat(savedPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("clipboard image mode = %#o, want 0600", info.Mode().Perm())
	}

	raw, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !sessioncrypto.IsEncryptedBlob(raw) {
		t.Fatalf("expected encrypted blob header")
	}
	if bytes.Contains(raw, []byte("secret-clipboard-screenshot-pixels")) || bytes.HasPrefix(raw, []byte("\x89PNG")) {
		t.Fatalf("raw file contains unencrypted PNG data")
	}

	if _, err := ReadImageFile(savedPath, nil); err == nil {
		t.Fatal("expected error reading encrypted image without codec")
	}
	if _, err := ReadImageFile(savedPath, wrongCodec); err == nil {
		t.Fatal("expected error reading encrypted image with wrong codec")
	}

	decoded, err := ReadImageFile(savedPath, codec)
	if err != nil {
		t.Fatalf("ReadImageFile: %v", err)
	}
	if !bytes.Equal(decoded, pngBytes) {
		t.Fatalf("decrypted bytes mismatch")
	}

	// Plaintext workspace images must remain transparently readable even when codec is set.
	plainPath := filepath.Join(dir, "workspace.png")
	if err := os.WriteFile(plainPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	plainRead, err := ReadImageFile(plainPath, codec)
	if err != nil {
		t.Fatalf("ReadImageFile plaintext: %v", err)
	}
	if !bytes.Equal(plainRead, pngBytes) {
		t.Fatalf("plaintext image read mismatch")
	}
}

func TestWriteTextWaylandAndX11(t *testing.T) {
	t.Run("xclip X11 clipboard write", func(t *testing.T) {
		binDir := t.TempDir()
		outFile := filepath.Join(t.TempDir(), "xclip.out")
		script := filepath.Join(binDir, "xclip")
		body := "#!/bin/sh\n/bin/cat > \"" + outFile + "\"\n"
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		t.Setenv("WAYLAND_DISPLAY", "")

		want := "hello from lostra\nline 2"
		if err := WriteText(want); err != nil {
			t.Fatalf("WriteText xclip: %v", err)
		}
		got, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("xclip captured %q, want %q", string(got), want)
		}
	})

	t.Run("wl-copy Wayland clipboard write", func(t *testing.T) {
		binDir := t.TempDir()
		outFile := filepath.Join(t.TempDir(), "wl.out")
		script := filepath.Join(binDir, "wl-copy")
		body := "#!/bin/sh\n/bin/cat > \"" + outFile + "\"\n"
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		t.Setenv("WAYLAND_DISPLAY", "wayland-0")

		want := "wayland clipboard text"
		if err := WriteText(want); err != nil {
			t.Fatalf("WriteText wl-copy: %v", err)
		}
		got, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("wl-copy captured %q, want %q", string(got), want)
		}
	})

	t.Run("missing clipboard binary returns clear error", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		t.Setenv("WAYLAND_DISPLAY", "")
		if err := WriteText("test"); err == nil {
			t.Fatal("expected error when no clipboard writer exists")
		}
	})
}
