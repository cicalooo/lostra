// Package clipboard provides Linux X11/Wayland clipboard reading for images
// and text using wl-paste or xclip.
package clipboard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"lostra/internal/sessioncrypto"
)

var imageMIMECandidates = []struct {
	mime string
	ext  string
}{
	{mime: "image/png", ext: ".png"},
	{mime: "image/jpeg", ext: ".jpg"},
	{mime: "image/webp", ext: ".webp"},
	{mime: "image/gif", ext: ".gif"},
	{mime: "image/bmp", ext: ".bmp"},
}

// HasImage reports whether the system clipboard currently holds an image MIME target.
func HasImage() bool {
	targets, err := listTargets()
	if err != nil {
		return false
	}
	for _, cand := range imageMIMECandidates {
		for _, t := range targets {
			if strings.EqualFold(strings.TrimSpace(t), cand.mime) {
				return true
			}
		}
	}
	return false
}

// ReadImage extracts an image from the system clipboard, writes it under saveDir,
// and returns the saved file path and MIME type.
func ReadImage(saveDir string) (savedPath, mimeType string, err error) {
	return ReadImageWithCodec(saveDir, nil)
}

// ReadImageWithCodec extracts an image from the system clipboard, encrypts it
// when codec is non-nil, writes it under saveDir, and returns the saved path and MIME type.
func ReadImageWithCodec(saveDir string, codec *sessioncrypto.Codec) (savedPath, mimeType string, err error) {
	targets, err := listTargets()
	if err != nil {
		return "", "", err
	}
	var chosenMime, chosenExt string
	for _, cand := range imageMIMECandidates {
		for _, t := range targets {
			if strings.EqualFold(strings.TrimSpace(t), cand.mime) {
				chosenMime = cand.mime
				chosenExt = cand.ext
				break
			}
		}
		if chosenMime != "" {
			break
		}
	}
	if chosenMime == "" {
		return "", "", errors.New("clipboard does not contain an image")
	}

	data, err := readTarget(chosenMime)
	if err != nil {
		return "", "", err
	}
	if len(data) == 0 {
		return "", "", errors.New("clipboard image payload is empty")
	}

	savedPath, err = WriteImageBytes(saveDir, chosenExt, data, codec)
	if err != nil {
		return "", "", err
	}
	return savedPath, chosenMime, nil
}

// WriteImageBytes writes clipboard image bytes under saveDir, encrypting with
// codec and tightening permissions to 0700/0600 when codec is non-nil.
func WriteImageBytes(saveDir, ext string, data []byte, codec *sessioncrypto.Codec) (string, error) {
	if strings.TrimSpace(saveDir) == "" {
		saveDir = os.TempDir()
	}
	dirMode := os.FileMode(0o755)
	fileMode := os.FileMode(0o644)
	payload := data
	if codec != nil {
		dirMode = 0o700
		fileMode = 0o600
		sealed, err := codec.SealBlob(data, sessioncrypto.AADClipboard)
		if err != nil {
			return "", fmt.Errorf("encrypt clipboard image: %w", err)
		}
		payload = sealed
	}
	if err := os.MkdirAll(saveDir, dirMode); err != nil {
		return "", fmt.Errorf("create clipboard dir: %w", err)
	}
	filename := fmt.Sprintf("clip-%d%s", time.Now().UnixNano(), ext)
	savedPath := filepath.Join(saveDir, filename)
	if err := os.WriteFile(savedPath, payload, fileMode); err != nil {
		return "", fmt.Errorf("write clipboard image: %w", err)
	}
	return savedPath, nil
}

// ReadImageFile reads an image file from disk, transparently decrypting it if
// it carries the lostra encrypted blob header.
func ReadImageFile(path string, codec *sessioncrypto.Codec) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !sessioncrypto.IsEncryptedBlob(raw) {
		return raw, nil
	}
	if codec == nil {
		return nil, errors.New("clipboard: image file is encrypted but no session key is loaded")
	}
	plain, _, err := codec.OpenBlob(raw, sessioncrypto.AADClipboard)
	if err != nil {
		return nil, fmt.Errorf("clipboard: decrypt image %s: %w", path, err)
	}
	return plain, nil
}

// ReadText reads plain UTF-8 text from the system clipboard.
func ReadText() (string, error) {
	data, err := readTarget("UTF8_STRING")
	if err != nil || len(data) == 0 {
		data, err = readTarget("text/plain")
	}
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// WriteText writes plain UTF-8 text to the Linux system clipboard using
// wl-copy (on Wayland), xclip, or xsel.
func WriteText(text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var attempted bool
	var lastErr error

	// Leave Stdout/Stderr nil because wl-copy and xclip fork a background
	// clipboard-owner process that inherits open pipes and would block Run().
	if strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) != "" {
		if wlCopyPath, err := exec.LookPath("wl-copy"); err == nil {
			attempted = true
			cmd := exec.CommandContext(ctx, wlCopyPath)
			cmd.Stdin = strings.NewReader(text)
			if err := cmd.Run(); err == nil {
				return nil
			} else {
				lastErr = fmt.Errorf("wl-copy: %w", err)
			}
		}
	}

	if xclipPath, err := exec.LookPath("xclip"); err == nil {
		attempted = true
		cmd := exec.CommandContext(ctx, xclipPath, "-selection", "clipboard", "-in")
		cmd.Stdin = strings.NewReader(text)
		if err := cmd.Run(); err == nil {
			return nil
		} else {
			lastErr = fmt.Errorf("xclip: %w", err)
		}
	}

	if xselPath, err := exec.LookPath("xsel"); err == nil {
		attempted = true
		cmd := exec.CommandContext(ctx, xselPath, "--clipboard", "--input")
		cmd.Stdin = strings.NewReader(text)
		if err := cmd.Run(); err == nil {
			return nil
		} else {
			lastErr = fmt.Errorf("xsel: %w", err)
		}
	}

	if attempted && lastErr != nil {
		return lastErr
	}
	return errors.New("no clipboard writer available (install xclip, xsel, or wl-copy)")
}

func useWayland() bool {
	if strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) == "" {
		return false
	}
	_, err := exec.LookPath("wl-paste")
	return err == nil
}

func listTargets() ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if useWayland() {
		out, err := exec.CommandContext(ctx, "wl-paste", "--list-types").Output()
		if err == nil {
			return splitNonEmptyLines(string(out)), nil
		}
	}

	if xclipPath, err := exec.LookPath("xclip"); err == nil {
		out, err := exec.CommandContext(ctx, xclipPath, "-selection", "clipboard", "-t", "TARGETS", "-o").Output()
		if err == nil {
			return splitNonEmptyLines(string(out)), nil
		}
		return nil, err
	}

	return nil, errors.New("no clipboard reader available (install xclip or wl-paste)")
}

func readTarget(mimeType string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if useWayland() {
		var stdout, stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, "wl-paste", "--no-newline", "--type", mimeType)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err == nil {
			return stdout.Bytes(), nil
		}
	}

	if xclipPath, err := exec.LookPath("xclip"); err == nil {
		var stdout, stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, xclipPath, "-selection", "clipboard", "-t", mimeType, "-o")
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				return nil, fmt.Errorf("xclip: %s: %w", msg, err)
			}
			return nil, err
		}
		return stdout.Bytes(), nil
	}

	return nil, errors.New("no clipboard reader available (install xclip or wl-paste)")
}

func splitNonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}
