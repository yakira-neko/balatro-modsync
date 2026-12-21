package bundle

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPackDeterministicRestoreReadyZIP(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Mods")
	repetitive := strings.Repeat("joker-card-data-", 2000)
	writeTestFile(t, root, "smods/version.lua", `return "26.1002.0"`)
	writeTestFile(t, root, "MyMod/main.lua", repetitive)
	writeTestFile(t, root, "MyMod/lovely/patch.toml", `[[patches]]`)
	writeTestFile(t, root, "root-mod.lua", `print("root file")`)
	writeTestFile(t, root, "模组/说明.txt", "中文路径与内容")
	writeTestFile(t, root, "lovely/log/runtime.log", "must not be packed")
	writeTestFile(t, root, "MyMod/.git/config", "must not be packed")
	writeTestFile(t, root, "MyMod/cache.tmp", "must not be packed")

	outDir := t.TempDir()
	first := filepath.Join(outDir, "first.zip")
	result, err := Pack(root, first, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Files != 5 {
		t.Fatalf("packed files=%d want 5: %+v", result.Files, result.Mods)
	}
	if result.Size >= result.Bytes {
		t.Fatalf("expected compression: zip=%d raw=%d", result.Size, result.Bytes)
	}
	if len(result.SHA256) != 64 {
		t.Fatalf("bad hash %q", result.SHA256)
	}

	zr, err := zip.OpenReader(first)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	names := map[string]bool{}
	var manifest Manifest
	for _, f := range zr.File {
		names[f.Name] = true
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		if f.Name == "installed-manifest.json" {
			if err := json.NewDecoder(rc).Decode(&manifest); err != nil {
				t.Fatal(err)
			}
		}
		rc.Close()
	}
	for _, want := range []string{"README-恢复说明.txt", "installed-manifest.json", "Mods/smods/version.lua", "Mods/MyMod/main.lua", "Mods/MyMod/lovely/patch.toml", "Mods/root-mod.lua", "Mods/模组/说明.txt"} {
		if !names[want] {
			t.Errorf("archive missing %q; have %v", want, names)
		}
	}
	for _, bad := range []string{"Mods/lovely/log/runtime.log", "Mods/MyMod/.git/config", "Mods/MyMod/cache.tmp"} {
		if names[bad] {
			t.Errorf("archive unexpectedly includes excluded file %q", bad)
		}
	}
	if manifest.Format != Format || manifest.Totals.Files != result.Files || manifest.Totals.Bytes != result.Bytes || len(manifest.ContentID) != 64 {
		t.Fatalf("bad manifest: %+v", manifest)
	}
	foundNestedLovely := false
	for _, m := range result.Mods {
		if m.TreeSHA256 == "" || m.TreeSHA256 == strings.Repeat("0", 64) {
			t.Errorf("empty tree hash for %+v", m)
		}
		if m.Folder == "MyMod" && m.Files == 2 {
			foundNestedLovely = true
		}
	}
	if !foundNestedLovely {
		t.Fatalf("mod tree/hash metadata wrong: %+v", result.Mods)
	}

	sidecar := first + ".sha256"
	if err := WriteSidecar(first, result.Name, result.SHA256); err != nil {
		t.Fatal(err)
	}
	sc, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	if string(sc) != result.SHA256+"  first.zip\n" {
		t.Fatalf("bad sidecar %q", sc)
	}

	// Timestamps do not affect the archive: only names and contents do.
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(root, "smods", "version.lua"), old, old); err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(outDir, "second.zip")
	again, err := Pack(root, second, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if again.SHA256 != result.SHA256 {
		t.Fatalf("pack is not deterministic: %s != %s", again.SHA256, result.SHA256)
	}

	// A content change changes the content ID, sidecar and ZIP bytes.
	writeTestFile(t, root, "smods/version.lua", `return "changed"`)
	third := filepath.Join(outDir, "third.zip")
	changed, err := Pack(root, third, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if changed.SHA256 == result.SHA256 {
		t.Fatal("content change did not alter archive hash")
	}
	if changed.Files != result.Files {
		t.Fatal("content change should not change file count")
	}
}

func TestPackRejectsOutputInsideMods(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Mods")
	writeTestFile(t, root, "smods/a.txt", "x")
	_, err := Pack(root, filepath.Join(root, "backup.zip"), Options{})
	if err == nil || !strings.Contains(err.Error(), "不能放在") {
		t.Fatalf("expected output-inside-mods rejection, got %v", err)
	}
}

func TestPackSidecarAndHash(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Mods")
	writeTestFile(t, root, "a.txt", "abc")
	out := filepath.Join(t.TempDir(), "a.zip")
	res, err := Pack(root, out, Options{})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(out)
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != res.SHA256 || int64(len(data)) != res.Size {
		t.Fatalf("result hash/size mismatch")
	}
}
