package engine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiscoverModelBundleAndRepairMTPLink(t *testing.T) {
	root := t.TempDir()
	iqDir := filepath.Join(root, "IQ3_XXS")
	packDir := filepath.Join(root, "pack-iq3-xxs")
	mtpDir := filepath.Join(root, "mtp", "mtp", "qwen3.8-flash-next-q2_0")
	for _, d := range []string{iqDir, packDir, mtpDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	files := map[string]string{
		filepath.Join(iqDir, "Model-00001-of-00002.gguf"):    "shard1",
		filepath.Join(iqDir, "Model-00002-of-00002.gguf"):    "shard2",
		filepath.Join(packDir, "dense.bin"):                  "pack",
		filepath.Join(mtpDir, "mtp-manifest.json"):           "{}",
		filepath.Join(root, "mmproj-Model-BF16.gguf"):        "mmproj",
		filepath.Join(root, "Model-refusal-direction.gguf"):  "cvec",
	}
	for p, body := range files {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Simulate stale external symlink
	staleLink := filepath.Join(root, "mtp-rt")
	if err := os.Symlink("/nonexistent/legacy/missing-mtp", staleLink); err != nil {
		t.Fatal(err)
	}

	if err := RepairRelativeMTPLink(root); err != nil {
		t.Fatalf("RepairRelativeMTPLink: %v", err)
	}
	target, err := os.Readlink(staleLink)
	if err != nil {
		t.Fatalf("Readlink: %v", err)
	}
	if target != "mtp/mtp/qwen3.8-flash-next-q2_0" {
		t.Fatalf("expected repaired relative symlink, got %q", target)
	}

	bundle, err := DiscoverModelBundle(root)
	if err != nil {
		t.Fatalf("DiscoverModelBundle: %v", err)
	}
	if filepath.Base(bundle.Shard1) != "Model-00001-of-00002.gguf" {
		t.Fatalf("unexpected Shard1: %s", bundle.Shard1)
	}
	if filepath.Base(bundle.Shard2) != "Model-00002-of-00002.gguf" {
		t.Fatalf("unexpected Shard2: %s", bundle.Shard2)
	}
	if bundle.PackDir != packDir {
		t.Fatalf("unexpected PackDir: %s", bundle.PackDir)
	}
	if bundle.MTPDir != mtpDir {
		t.Fatalf("unexpected MTPDir: %s", bundle.MTPDir)
	}
	if filepath.Base(bundle.MMProj) != "mmproj-Model-BF16.gguf" {
		t.Fatalf("unexpected MMProj: %s", bundle.MMProj)
	}
	if filepath.Base(bundle.ControlVector) != "Model-refusal-direction.gguf" {
		t.Fatalf("unexpected ControlVector: %s", bundle.ControlVector)
	}
}

func TestDiscoverInklingModelBundleWithDraftFile(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		filepath.Join(root, "Inkling-2-Mini-abliterated-UD-Q4_K_XL.gguf"): "weights",
		filepath.Join(root, "mmproj-Inkling-2-Mini-BF16.gguf"):            "mmproj",
		filepath.Join(root, "mtp.safetensors"):                            "drafter",
	}
	for p, body := range files {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	bundle, err := DiscoverModelBundle(root)
	if err != nil {
		t.Fatalf("DiscoverModelBundle: %v", err)
	}
	if filepath.Base(bundle.Shard1) != "Inkling-2-Mini-abliterated-UD-Q4_K_XL.gguf" {
		t.Fatalf("unexpected Shard1: %s", bundle.Shard1)
	}
	if filepath.Base(bundle.MMProj) != "mmproj-Inkling-2-Mini-BF16.gguf" {
		t.Fatalf("unexpected MMProj: %s", bundle.MMProj)
	}
	if filepath.Base(bundle.DraftFile) != "mtp.safetensors" {
		t.Fatalf("unexpected DraftFile: %q", bundle.DraftFile)
	}
}
