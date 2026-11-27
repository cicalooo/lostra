// Package engine manages local model_store discovery, two-phase VRAM/RAM
// OOM handshakes, and the cleanroom UnbiasedStrata inference server lifecycle.
package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ModelBundle describes a self-contained local model bundle (.gguf shards,
// optional .ninfer artifact, native expert pack, MTP drafter, vision projector,
// and control vector).
type ModelBundle struct {
	Name          string
	RootDir       string
	Shard1        string
	Shard2        string
	NInferFile    string
	PackDir       string
	MTPDir        string
	DraftFile     string
	MMProj        string
	ControlVector string
	Shard1Bytes   int64
	Shard2Bytes   int64
}

// DiscoverModelBundle scans bundleDir (or accepts a single .gguf / .ninfer file)
// and resolves its GGUF shards, .ninfer artifact, native expert pack, MTP
// drafter, vision projector, and control vector.
func DiscoverModelBundle(bundleDir string) (ModelBundle, error) {
	if strings.TrimSpace(bundleDir) == "" {
		return ModelBundle{}, errors.New("engine: model_store bundle directory is required")
	}
	absDir, err := filepath.Abs(bundleDir)
	if err != nil {
		return ModelBundle{}, fmt.Errorf("engine: resolve bundle dir: %w", err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return ModelBundle{}, fmt.Errorf("engine: model bundle missing: %s", absDir)
	}
	if !info.IsDir() {
		low := strings.ToLower(absDir)
		b := ModelBundle{
			Name:    strings.TrimSuffix(filepath.Base(absDir), filepath.Ext(absDir)),
			RootDir: filepath.Dir(absDir),
		}
		switch {
		case strings.HasSuffix(low, ".ninfer"):
			b.NInferFile = absDir
			b.Shard1Bytes = info.Size()
			return b, nil
		case strings.HasSuffix(low, ".gguf"):
			b.Shard1 = absDir
			b.Shard1Bytes = info.Size()
			return b, nil
		default:
			return ModelBundle{}, fmt.Errorf("engine: unsupported model file %s", absDir)
		}
	}

	b := ModelBundle{
		Name:    filepath.Base(absDir),
		RootDir: absDir,
	}

	// Find shards (.gguf) and artifacts (.ninfer) under absDir.
	var ggufs []string
	var ninfers []string
	_ = filepath.WalkDir(absDir, func(path string, d os.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return nil
		}
		low := strings.ToLower(d.Name())
		if strings.HasSuffix(low, ".gguf") {
			ggufs = append(ggufs, path)
		} else if strings.HasSuffix(low, ".ninfer") {
			ninfers = append(ninfers, path)
		}
		return nil
	})
	sort.Strings(ggufs)
	sort.Strings(ninfers)
	if len(ninfers) > 0 {
		b.NInferFile = ninfers[0]
		if b.Shard1Bytes == 0 {
			if st, sErr := os.Stat(b.NInferFile); sErr == nil {
				b.Shard1Bytes = st.Size()
			}
		}
	}

	for _, p := range ggufs {
		base := strings.ToLower(filepath.Base(p))
		switch {
		case strings.Contains(base, "mmproj"):
			if b.MMProj == "" {
				b.MMProj = p
			}
		case strings.Contains(base, "refusal-direction") || strings.Contains(base, "cvec"):
			if b.ControlVector == "" {
				b.ControlVector = p
			}
		case strings.Contains(base, "00001-of-"):
			b.Shard1 = p
			if st, sErr := os.Stat(p); sErr == nil {
				b.Shard1Bytes = st.Size()
			}
		case strings.Contains(base, "00002-of-"):
			b.Shard2 = p
			if st, sErr := os.Stat(p); sErr == nil {
				b.Shard2Bytes = st.Size()
			}
		}
	}

	// Single-shard GGUF fallback.
	if b.Shard1 == "" {
		for _, p := range ggufs {
			if p != b.MMProj && p != b.ControlVector && p != b.Shard2 {
				b.Shard1 = p
				if st, sErr := os.Stat(p); sErr == nil {
					b.Shard1Bytes = st.Size()
				}
				break
			}
		}
	}
	if b.Shard1 == "" && b.NInferFile == "" {
		return ModelBundle{}, fmt.Errorf("engine: no primary GGUF or .ninfer artifact found in %s", absDir)
	}

	// Locate pack-* directory containing dense.bin.
	entries, err := os.ReadDir(absDir)
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			cand := filepath.Join(absDir, e.Name())
			if _, sErr := os.Stat(filepath.Join(cand, "dense.bin")); sErr == nil {
				b.PackDir = cand
				break
			}
		}
	}

	// Locate MTP directory inside mtp/mtp/* (prefer self-contained dir over stale symlinks).
	mtpParent := filepath.Join(absDir, "mtp", "mtp")
	if mtpEntries, mErr := os.ReadDir(mtpParent); mErr == nil {
		for _, e := range mtpEntries {
			if !e.IsDir() {
				continue
			}
			cand := filepath.Join(mtpParent, e.Name())
			if _, sErr := os.Stat(filepath.Join(cand, "mtp-manifest.json")); sErr == nil {
				b.MTPDir = cand
				break
			}
		}
	}
	if b.MTPDir == "" {
		rtLink := filepath.Join(absDir, "mtp-rt")
		if _, sErr := os.Stat(filepath.Join(rtLink, "mtp-manifest.json")); sErr == nil {
			b.MTPDir = rtLink
		}
	}

	// Locate standalone .safetensors drafter (e.g. mtp.safetensors).
	if entries != nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			low := strings.ToLower(e.Name())
			if strings.HasSuffix(low, ".safetensors") && (strings.Contains(low, "mtp") || strings.Contains(low, "draft")) {
				b.DraftFile = filepath.Join(absDir, e.Name())
				break
			}
		}
	}

	return b, nil
}

// RepairRelativeMTPLink ensures <bundleDir>/mtp-rt is a clean relative symlink
// pointing inside bundleDir rather than to any stale external path.
func RepairRelativeMTPLink(bundleDir string) error {
	absDir, err := filepath.Abs(bundleDir)
	if err != nil {
		return err
	}
	mtpParent := filepath.Join(absDir, "mtp", "mtp")
	entries, err := os.ReadDir(mtpParent)
	if err != nil {
		return nil // no mtp/mtp dir to link
	}
	var targetRel string
	for _, e := range entries {
		if e.IsDir() {
			if _, sErr := os.Stat(filepath.Join(mtpParent, e.Name(), "mtp-manifest.json")); sErr == nil {
				targetRel = filepath.ToSlash(filepath.Join("mtp", "mtp", e.Name()))
				break
			}
		}
	}
	if targetRel == "" {
		return nil
	}

	linkPath := filepath.Join(absDir, "mtp-rt")
	if curTarget, rErr := os.Readlink(linkPath); rErr == nil && curTarget == targetRel {
		return nil
	}
	_ = os.Remove(linkPath)
	return os.Symlink(targetRel, linkPath)
}
