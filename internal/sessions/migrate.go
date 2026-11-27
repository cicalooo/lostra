package sessions

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"lostra/internal/sessioncrypto"
)

// MigrationReport summarizes in-place encryption of existing session logs,
// index cache, and clipboard images without exposing any prompt content.
type MigrationReport struct {
	SessionsEncrypted         int
	SessionsAlreadyEncrypted  int
	MetaEncrypted             int
	MetaAlreadyEncrypted      int
	ClipboardEncrypted        int
	ClipboardAlreadyEncrypted int
	IndexEncrypted            bool
}

// MigrateLostraDir idempotently encrypts plaintext events.ndjson logs,
// index.json cache, and clipboard images under lostraDir using codec.
func MigrateLostraDir(lostraDir string, codec *sessioncrypto.Codec) (MigrationReport, error) {
	var report MigrationReport
	if codec == nil {
		return report, errors.New("sessions: encryption codec is required for migration")
	}
	if strings.TrimSpace(lostraDir) == "" {
		return report, errors.New("sessions: lostra directory path is required")
	}

	sessionsDir := filepath.Join(lostraDir, "sessions")
	if info, err := os.Stat(sessionsDir); err == nil && info.IsDir() {
		_ = os.Chmod(sessionsDir, 0o700)
		entries, err := os.ReadDir(sessionsDir)
		if err != nil {
			return report, fmt.Errorf("sessions: read %s: %w", sessionsDir, err)
		}
		for _, de := range entries {
			if !de.IsDir() {
				continue
			}
			sesDir := filepath.Join(sessionsDir, de.Name())
			_ = os.Chmod(sesDir, 0o700)
			evPath := filepath.Join(sesDir, "events.ndjson")
			evInfo, sErr := os.Stat(evPath)
			if sErr != nil {
				if errors.Is(sErr, os.ErrNotExist) {
					continue
				}
				return report, fmt.Errorf("sessions: stat %s: %w", evPath, sErr)
			}
			if evInfo.IsDir() {
				continue
			}

			changed, err := encryptEventsFileInPlace(evPath, codec)
			if err != nil {
				return report, err
			}
			if changed {
				report.SessionsEncrypted++
			} else {
				report.SessionsAlreadyEncrypted++
			}

			metaPath := MetaPath(sesDir)
			if mInfo, mErr := os.Stat(metaPath); mErr == nil && !mInfo.IsDir() {
				mChanged, mEncErr := encryptBlobFileInPlace(metaPath, sessioncrypto.AADMeta, codec)
				if mEncErr != nil {
					return report, mEncErr
				}
				if mChanged {
					report.MetaEncrypted++
				} else {
					report.MetaAlreadyEncrypted++
				}
			}
		}

		// Rebuild index.json encrypted (or convert existing plaintext index.json).
		idx := NewIndexerWithCodec(sessionsDir, codec)
		if _, err := idx.Refresh(); err != nil {
			return report, fmt.Errorf("sessions: rebuild encrypted index: %w", err)
		}
		if _, statErr := os.Stat(filepath.Join(sessionsDir, "index.json")); statErr == nil {
			report.IndexEncrypted = true
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, fmt.Errorf("sessions: stat %s: %w", sessionsDir, err)
	}

	clipDir := filepath.Join(lostraDir, "clipboard")
	if info, err := os.Stat(clipDir); err == nil && info.IsDir() {
		_ = os.Chmod(clipDir, 0o700)
		entries, err := os.ReadDir(clipDir)
		if err != nil {
			return report, fmt.Errorf("sessions: read %s: %w", clipDir, err)
		}
		for _, de := range entries {
			if de.IsDir() || strings.HasPrefix(de.Name(), ".lostra-") {
				continue
			}
			clipPath := filepath.Join(clipDir, de.Name())
			changed, err := encryptBlobFileInPlace(clipPath, sessioncrypto.AADClipboard, codec)
			if err != nil {
				return report, err
			}
			if changed {
				report.ClipboardEncrypted++
			} else {
				report.ClipboardAlreadyEncrypted++
			}
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, fmt.Errorf("sessions: stat %s: %w", clipDir, err)
	}

	return report, nil
}

func encryptEventsFileInPlace(evPath string, codec *sessioncrypto.Codec) (bool, error) {
	f, err := os.Open(evPath)
	if err != nil {
		return false, fmt.Errorf("sessions: open %s: %w", evPath, err)
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 64*1024)
	var outLines [][]byte
	needsRewrite := false
	lineNo := 0

	for {
		line, rErr := br.ReadBytes('\n')
		if len(line) > 0 {
			lineNo++
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				if sessioncrypto.IsEncryptedLine(trimmed) {
					if _, _, dErr := codec.OpenLine(trimmed, sessioncrypto.AADEvent); dErr != nil {
						return false, fmt.Errorf("sessions: verify encrypted line %d in %s: %w", lineNo, evPath, dErr)
					}
					cp := append([]byte(nil), trimmed...)
					outLines = append(outLines, cp)
				} else {
					if !json.Valid(trimmed) {
						return false, fmt.Errorf("sessions: invalid JSON at line %d in %s", lineNo, evPath)
					}
					sealed, sErr := codec.SealLine(trimmed, sessioncrypto.AADEvent)
					if sErr != nil {
						return false, fmt.Errorf("sessions: encrypt line %d in %s: %w", lineNo, evPath, sErr)
					}
					outLines = append(outLines, sealed)
					needsRewrite = true
				}
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			return false, fmt.Errorf("sessions: read %s: %w", evPath, rErr)
		}
	}

	if !needsRewrite {
		_ = os.Chmod(evPath, 0o600)
		return false, nil
	}

	dir := filepath.Dir(evPath)
	tmp, err := os.CreateTemp(dir, ".lostra-mig-*")
	if err != nil {
		return false, fmt.Errorf("sessions: create temp file for %s: %w", evPath, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return false, err
	}
	bw := bufio.NewWriterSize(tmp, 64*1024)
	for _, l := range outLines {
		if _, err := bw.Write(l); err != nil {
			_ = tmp.Close()
			return false, err
		}
		if err := bw.WriteByte('\n'); err != nil {
			_ = tmp.Close()
			return false, err
		}
	}
	if err := bw.Flush(); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmpName, evPath); err != nil {
		return false, fmt.Errorf("sessions: replace %s: %w", evPath, err)
	}
	cleanup = false
	return true, nil
}

func encryptBlobFileInPlace(path, aad string, codec *sessioncrypto.Codec) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, fmt.Errorf("sessions: read file %s: %w", path, err)
	}
	if sessioncrypto.IsEncryptedBlob(data) {
		if _, _, dErr := codec.OpenBlob(data, aad); dErr != nil {
			return false, fmt.Errorf("sessions: verify encrypted file %s: %w", path, dErr)
		}
		_ = os.Chmod(path, 0o600)
		return false, nil
	}
	sealed, err := codec.SealBlob(data, aad)
	if err != nil {
		return false, fmt.Errorf("sessions: encrypt file %s: %w", path, err)
	}
	if err := writeIndexAtomic(path, sealed, 0o700, 0o600); err != nil {
		return false, fmt.Errorf("sessions: replace file %s: %w", path, err)
	}
	return true, nil
}
