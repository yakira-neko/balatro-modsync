package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"balatro-modsync/internal/davtest"
)

func execute(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(context.Background(), args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestCLIInitStatusSyncTestAndAuth(t *testing.T) {
	s := davtest.New()
	s.RequireBasicAuth("alice", "app-password")
	ts := httptest.NewServer(s)
	defer ts.Close()
	dir := t.TempDir()
	mods := filepath.Join(dir, "Mods")
	if err := os.MkdirAll(filepath.Join(mods, "smods"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mods, "smods", "version.lua"), []byte(`return "test"`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "config.json")
	state := filepath.Join(dir, "state")

	if code, out, _ := execute(t, "", "version"); code != 0 || !strings.Contains(out, "balatro-modsync") {
		t.Fatalf("version code=%d out=%q", code, out)
	}
	if code, out, _ := execute(t, "", "help"); code != 0 || !strings.Contains(out, "WebDAV") {
		t.Fatalf("help code=%d out=%q", code, out)
	}
	code, out, errOut := execute(t, "", "init", "--config", cfg, "--url", ts.URL, "--username", "alice", "--remote-dir", "BalatroMods", "--local-dir", mods, "--retries", "0")
	if code != 0 {
		t.Fatalf("init code=%d out=%s err=%s", code, out, errOut)
	}
	if strings.Contains(strings.ToLower(out), "app-password") {
		t.Fatal("init output leaked password")
	}
	rawCfg, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawCfg), "app-password") || strings.Contains(string(rawCfg), `"password"`) {
		t.Fatal("config persisted a password")
	}
	if code, _, _ := execute(t, "", "init", "--config", cfg, "--url", ts.URL, "--username", "alice"); code != 2 {
		t.Fatalf("overwriting config without --force should fail, code=%d", code)
	}

	t.Setenv("MODSYNC_PASSWORD", "app-password")
	if code, out, errOut := execute(t, "", "test", "--config", cfg); code != 0 || !strings.Contains(out, "尚不存在") {
		t.Fatalf("test before root creation code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = execute(t, "", "status", "--config", cfg, "--state-dir", state, "--verbose", "--json")
	if code != 0 {
		t.Fatalf("status code=%d out=%s err=%s", code, out, errOut)
	}
	if !strings.Contains(out, `"dry_run": true`) || !strings.Contains(out, `"uploaded": 1`) {
		t.Fatalf("unexpected status JSON: %s", out)
	}
	if len(s.FilePaths()) != 0 {
		t.Fatal("status mutated remote")
	}
	code, out, errOut = execute(t, "", "sync", "--config", cfg, "--state-dir", state, "--verbose")
	if code != 0 || !strings.Contains(out, "完成：上传 1") || !strings.Contains(out, "smods/version.lua") {
		t.Fatalf("sync code=%d out=%s err=%s", code, out, errOut)
	}
	if data, ok := s.Content("/BalatroMods/smods/version.lua"); !ok || string(data) != `return "test"` {
		t.Fatalf("remote content %q present=%v", data, ok)
	}
	if code, out, errOut := execute(t, "", "test", "--config", cfg); code != 0 || !strings.Contains(out, "连接成功") {
		t.Fatalf("test after sync code=%d out=%s err=%s", code, out, errOut)
	}
	if code, out, errOut := execute(t, "", "status", "--config", cfg, "--state-dir", state, "--verbose"); code != 0 || !strings.Contains(out, "上传 0，下载 0") {
		t.Fatalf("second status should be clean: code=%d out=%s err=%s", code, out, errOut)
	}

	// --password-stdin takes precedence over the environment.
	t.Setenv("MODSYNC_PASSWORD", "wrong")
	if code, _, _ := execute(t, "app-password\n", "test", "--config", cfg, "--password-stdin"); code != 0 {
		t.Fatalf("password-stdin should authenticate, code=%d", code)
	}
	if code, _, _ := execute(t, "still-wrong\n", "test", "--config", cfg, "--password-stdin"); code != 3 {
		t.Fatalf("wrong password should exit 3, code=%d", code)
	}
	if code, _, _ := execute(t, "", "test", "--config", cfg); code != 3 {
		t.Fatalf("wrong environment password should exit 3, code=%d", code)
	}
}

func TestCLIValidation(t *testing.T) {
	if code, _, _ := execute(t, "", "does-not-exist"); code != 2 {
		t.Fatalf("unknown command code=%d", code)
	}
	if code, _, _ := execute(t, "", "sync", "--not-a-flag"); code != 2 {
		t.Fatalf("bad flag code=%d", code)
	}
	if code, _, errOut := execute(t, "", "init", "--config", filepath.Join(t.TempDir(), "c.json"), "--url", "http://example.com/dav", "--username", "u"); code != 2 || !strings.Contains(errOut, "allow_insecure_http") {
		t.Fatalf("insecure remote HTTP should be rejected: code=%d err=%s", code, errOut)
	}
}

func TestCLIArchiveModePacksThenUploadsSingleZIP(t *testing.T) {
	s := davtest.New()
	ts := httptest.NewServer(s)
	defer ts.Close()
	dir := t.TempDir()
	mods := filepath.Join(dir, "Mods")
	for rel, content := range map[string]string{
		"smods/version.lua":      `return "26.1002.0"`,
		"AllInJest/data.bin":     strings.Repeat("compressible-mod-data-", 500),
		"lovely/log/runtime.log": "runtime garbage must never be uploaded",
	} {
		p := filepath.Join(mods, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := filepath.Join(dir, "config.json")
	state := filepath.Join(dir, "state")
	code, out, errOut := execute(t, "", "init", "--config", cfg, "--url", ts.URL, "--username", "alice", "--remote-dir", "ArchiveBundles", "--local-dir", mods, "--archive", "--archive-name", "mods.zip", "--retries", "0")
	if code != 0 || !strings.Contains(out, "压缩后上传") {
		t.Fatalf("archive init code=%d out=%s err=%s", code, out, errOut)
	}
	rawCfg, _ := os.ReadFile(cfg)
	if !strings.Contains(string(rawCfg), `"archive_mode": true`) || !strings.Contains(string(rawCfg), `"archive_name": "mods.zip"`) {
		t.Fatalf("archive settings missing from config: %s", rawCfg)
	}

	manual := filepath.Join(dir, "manual.zip")
	if code, out, errOut := execute(t, "", "pack", "--config", cfg, "--output", manual); code != 0 || !strings.Contains(out, "打包结果：2 个模组文件") {
		t.Fatalf("pack code=%d out=%s err=%s", code, out, errOut)
	}
	if _, err := os.Stat(manual + ".sha256"); err != nil {
		t.Fatalf("pack sidecar missing: %v", err)
	}

	t.Setenv("MODSYNC_PASSWORD", "pw")
	code, out, errOut = execute(t, "", "status", "--config", cfg, "--state-dir", state, "--json")
	if code != 0 {
		t.Fatalf("archive status code=%d out=%s err=%s", code, out, errOut)
	}
	var wrapper struct {
		Bundle struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
			Files  int    `json:"source_files"`
			Size   int64  `json:"zip_bytes"`
		} `json:"bundle"`
		Report struct {
			DryRun     bool `json:"dry_run"`
			Uploaded   int  `json:"uploaded"`
			Downloaded int  `json:"downloaded"`
			Errors     int  `json:"errors"`
		} `json:"report"`
	}
	if err := json.Unmarshal([]byte(out), &wrapper); err != nil {
		t.Fatalf("status JSON: %v\n%s", err, out)
	}
	if wrapper.Bundle.Files != 2 || wrapper.Bundle.Size <= 0 || len(wrapper.Bundle.SHA256) != 64 || !wrapper.Report.DryRun || wrapper.Report.Uploaded != 2 || wrapper.Report.Errors != 0 {
		t.Fatalf("unexpected archive status: %+v", wrapper)
	}
	if len(s.FilePaths()) != 0 {
		t.Fatal("archive status uploaded files")
	}
	archived, err := os.ReadFile(wrapper.Bundle.Path)
	if err != nil {
		t.Fatalf("archive-stage local archive missing: %v", err)
	}
	sum := sha256.Sum256(archived)
	if got := fmt.Sprintf("%x", sum[:]); got != wrapper.Bundle.SHA256 {
		t.Fatalf("bundle hash mismatch: %s != %s", got, wrapper.Bundle.SHA256)
	}

	code, out, errOut = execute(t, "", "sync", "--config", cfg, "--state-dir", state, "--verbose")
	if code != 0 || !strings.Contains(out, "完成：上传 2") || !strings.Contains(out, "mods.zip.sha256") {
		t.Fatalf("archive sync code=%d out=%s err=%s", code, out, errOut)
	}
	remoteZip, ok := s.Content("/ArchiveBundles/mods.zip")
	if !ok || len(remoteZip) != len(archived) {
		t.Fatalf("remote archive missing or wrong size: present=%v size=%d/%d", ok, len(remoteZip), len(archived))
	}
	remoteSum := sha256.Sum256(remoteZip)
	if fmt.Sprintf("%x", remoteSum[:]) != wrapper.Bundle.SHA256 {
		t.Fatal("remote archive differs from verified local bundle")
	}
	sidecar, ok := s.Content("/ArchiveBundles/mods.zip.sha256")
	if !ok || string(sidecar) != wrapper.Bundle.SHA256+"  mods.zip\n" {
		t.Fatalf("remote sidecar wrong: %q present=%v", sidecar, ok)
	}
	zr, err := zip.NewReader(bytes.NewReader(remoteZip), int64(len(remoteZip)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	if !names["Mods/smods/version.lua"] || !names["Mods/AllInJest/data.bin"] || !names["installed-manifest.json"] || names["Mods/lovely/log/runtime.log"] || len(zr.File) != 4 {
		t.Fatalf("remote ZIP entries unexpected: %v", names)
	}
	// Runtime output is excluded and never lands in the staged upload directory.
	stageEntries, _ := os.ReadDir(filepath.Join(state, "archive-stage"))
	if len(stageEntries) != 2 {
		t.Fatalf("archive-stage should hold exactly ZIP + sidecar, got %d entries", len(stageEntries))
	}

	code, out, errOut = execute(t, "", "sync", "--config", cfg, "--state-dir", state, "--verbose")
	if code != 0 || !strings.Contains(out, "完成：上传 0") {
		t.Fatalf("unchanged archive should be a zero-op sync: code=%d out=%s err=%s", code, out, errOut)
	}
	if code, _, errOut := execute(t, "", "pull", "--config", cfg, "--state-dir", state); code != 2 || !strings.Contains(errOut, "pull 不适用") {
		t.Fatalf("archive pull should be rejected: code=%d err=%s", code, errOut)
	}
}
