package syncer

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"balatro-modsync/internal/config"
	"balatro-modsync/internal/dav"
	"balatro-modsync/internal/davtest"
)

type testEnv struct {
	t        *testing.T
	server   *davtest.Server
	http     *httptest.Server
	local    string
	stateDir string
	cfg      *config.Config
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	s := davtest.New()
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	root := t.TempDir()
	local := filepath.Join(root, "Mods")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		URL: ts.URL + "/Mods/", Username: "alice", LocalDir: local,
		AllowInsecureHTTP: true, Concurrency: 3, TimeoutSeconds: 10, Retries: 0,
		ConflictPolicy: "skip",
	}
	return &testEnv{t: t, server: s, http: ts, local: local, stateDir: filepath.Join(root, "state"), cfg: cfg}
}

func (e *testEnv) opts() Options {
	return Options{Password: "pw", Mode: ModeTwoWay, ConflictPolicy: "skip", Concurrency: 3, StateDir: e.stateDir}
}

func (e *testEnv) write(rel, content string) {
	e.t.Helper()
	target := filepath.Join(e.local, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEnv) read(rel string) (string, error) {
	data, err := os.ReadFile(filepath.Join(e.local, filepath.FromSlash(rel)))
	return string(data), err
}

func (e *testEnv) run(opts Options) (*Report, error) {
	e.t.Helper()
	if opts.Password == "" {
		opts.Password = "pw"
	}
	if opts.StateDir == "" {
		opts.StateDir = e.stateDir
	}
	return Run(context.Background(), e.cfg, opts)
}

func requireCounts(t *testing.T, r *Report, up, down, dr, dl, conflicts int) {
	t.Helper()
	if r.Uploaded != up || r.Downloaded != down || r.DeletedRemote != dr || r.DeletedLocal != dl || r.Conflicts != conflicts {
		t.Fatalf("unexpected counts: got up=%d down=%d delR=%d delL=%d conflicts=%d, want %d,%d,%d,%d,%d; actions=%+v",
			r.Uploaded, r.Downloaded, r.DeletedRemote, r.DeletedLocal, r.Conflicts, up, down, dr, dl, conflicts, r.Actions)
	}
}

func TestFirstSyncIncrementalAndExclusions(t *testing.T) {
	e := newTestEnv(t)
	e.write("a.txt", "alpha")
	e.write("smods/sub/b.bin", "binary\x00payload")
	e.write("模组/说明.txt", "中文内容")
	e.write("lovely/log/runtime.log", "not a mod")
	e.write("cache.tmp", "temporary")
	e.write(".git/config", "internal")

	r, err := e.run(e.opts())
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 3, 0, 0, 0, 0)
	for rel, want := range map[string]string{"a.txt": "alpha", "smods/sub/b.bin": "binary\x00payload"} {
		if got, ok := e.server.Content("/Mods/" + rel); !ok || string(got) != want {
			t.Fatalf("remote %s = %q, present=%v; want %q", rel, got, ok, want)
		}
	}
	for _, rel := range []string{"lovely/log/runtime.log", "cache.tmp", ".git/config"} {
		if _, ok := e.server.Content("/Mods/" + rel); ok {
			t.Fatalf("excluded %s should not be uploaded", rel)
		}
	}

	r, err = e.run(Options{Password: "pw", DryRun: true, Mode: ModeTwoWay, ConflictPolicy: "skip", StateDir: e.stateDir})
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 0, 0, 0, 0, 0)

	// Local edit -> upload. New remote file -> download. Remote edit -> download.
	e.write("a.txt", "alpha-local-2")
	e.server.PutAt("/Mods/b.txt", []byte("bravo-remote-new"), time.Now())
	e.server.PutAt("/Mods/模组/说明.txt", []byte("中文远端更新"), time.Now())
	r, err = e.run(e.opts())
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 1, 2, 0, 0, 0)
	if got, _ := e.server.Content("/Mods/a.txt"); string(got) != "alpha-local-2" {
		t.Fatalf("a upload got %q", got)
	}
	if got, err := e.read("b.txt"); err != nil || got != "bravo-remote-new" {
		t.Fatalf("b download got %q, %v", got, err)
	}
	if got, err := e.read("模组/说明.txt"); err != nil || got != "中文远端更新" {
		t.Fatalf("unicode download got %q, %v", got, err)
	}
	r, err = e.run(e.opts())
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 0, 0, 0, 0, 0)
}

func TestDryRunDoesNotWriteOrCreateState(t *testing.T) {
	e := newTestEnv(t)
	e.write("a.txt", "alpha")
	r, err := e.run(Options{Password: "pw", DryRun: true, Mode: ModeTwoWay, ConflictPolicy: "skip", StateDir: e.stateDir})
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 1, 0, 0, 0, 0)
	if r.DryRun != true || len(r.Actions) != 1 || r.Actions[0].Status != "plan" {
		t.Fatalf("unexpected dry-run report: %+v", r)
	}
	if len(e.server.FilePaths()) != 0 {
		t.Fatalf("dry run wrote remote files: %v", e.server.FilePaths())
	}
	if entries, _ := os.ReadDir(e.stateDir); len(entries) != 0 {
		t.Fatalf("dry run created state: %v", entries)
	}
}

func TestDeletePropagationAndRestoration(t *testing.T) {
	e := newTestEnv(t)
	e.write("localdel.txt", "local-old")
	e.write("remotedel.txt", "remote-old")
	if _, err := e.run(e.opts()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(e.local, "localdel.txt")); err != nil {
		t.Fatal(err)
	}
	// Deletion propagation is off: a missing local file is restored, not deleted remotely.
	r, err := e.run(e.opts())
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 0, 1, 0, 0, 0)
	if got, _ := e.read("localdel.txt"); got != "local-old" {
		t.Fatalf("local deletion was not restored: %q", got)
	}
	if _, ok := e.server.Content("/Mods/localdel.txt"); !ok {
		t.Fatal("remote file disappeared with delete propagation disabled")
	}

	// With --delete, local deletion propagates and the old remote data is archived locally.
	if err := os.Remove(filepath.Join(e.local, "localdel.txt")); err != nil {
		t.Fatal(err)
	}
	opts := e.opts()
	opts.PropagateDeletes = true
	r, err = e.run(opts)
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 0, 0, 1, 0, 0)
	if _, ok := e.server.Content("/Mods/localdel.txt"); ok {
		t.Fatal("local deletion was not propagated")
	}
	if r.Backups != 1 || r.HistoryDir == "" {
		t.Fatalf("expected remote-deleted backup, got %+v", r)
	}
	if got, err := os.ReadFile(filepath.Join(r.HistoryDir, "remote-deleted", "localdel.txt")); err != nil || string(got) != "local-old" {
		t.Fatalf("remote backup content %q, %v", got, err)
	}

	// Remote deletion propagates locally and archives the removed local file.
	e.server.DeleteAt("/Mods/remotedel.txt")
	r, err = e.run(opts)
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 0, 0, 0, 1, 0)
	if _, err := os.Stat(filepath.Join(e.local, "remotedel.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remote deletion not propagated: %v", err)
	}
	if r.Backups != 1 || r.HistoryDir == "" {
		t.Fatalf("expected local-deleted backup, got %+v", r)
	}
	if got, err := os.ReadFile(filepath.Join(r.HistoryDir, "local-deleted", "remotedel.txt")); err != nil || string(got) != "remote-old" {
		t.Fatalf("local backup content %q, %v", got, err)
	}
}

func seedConflict(t *testing.T, policy string) (*testEnv, Options) {
	t.Helper()
	e := newTestEnv(t)
	e.write("shared.txt", "base")
	if _, err := e.run(e.opts()); err != nil {
		t.Fatal(err)
	}
	e.write("shared.txt", "local-conflict")
	e.server.PutAt("/Mods/shared.txt", []byte("remote-conflict"), time.Now())
	opts := e.opts()
	opts.ConflictPolicy = policy
	return e, opts
}

func TestConflictSkipKeepsBothVersions(t *testing.T) {
	e, opts := seedConflict(t, "skip")
	r, err := e.run(opts)
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 0, 0, 0, 0, 1)
	if got, _ := e.read("shared.txt"); got != "local-conflict" {
		t.Fatalf("skip changed local: %q", got)
	}
	if got, _ := e.server.Content("/Mods/shared.txt"); string(got) != "remote-conflict" {
		t.Fatalf("skip changed remote: %q", got)
	}
}

func TestConflictLocalWinsBacksUpRemote(t *testing.T) {
	e, opts := seedConflict(t, "local")
	r, err := e.run(opts)
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 1, 0, 0, 0, 0)
	if got, _ := e.server.Content("/Mods/shared.txt"); string(got) != "local-conflict" {
		t.Fatalf("remote not overwritten: %q", got)
	}
	if r.Backups != 1 || r.HistoryDir == "" {
		t.Fatalf("missing backup report: %+v", r)
	}
	if got, err := os.ReadFile(filepath.Join(r.HistoryDir, "remote-before-overwrite", "shared.txt")); err != nil || string(got) != "remote-conflict" {
		t.Fatalf("remote backup %q, %v", got, err)
	}
}

func TestConflictRemoteWinsBacksUpLocal(t *testing.T) {
	e, opts := seedConflict(t, "remote")
	r, err := e.run(opts)
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 0, 1, 0, 0, 0)
	if got, _ := e.read("shared.txt"); got != "remote-conflict" {
		t.Fatalf("local not overwritten: %q", got)
	}
	if r.Backups != 1 || r.HistoryDir == "" {
		t.Fatalf("missing backup report: %+v", r)
	}
	if got, err := os.ReadFile(filepath.Join(r.HistoryDir, "local-before-overwrite", "shared.txt")); err != nil || string(got) != "local-conflict" {
		t.Fatalf("local backup %q, %v", got, err)
	}
}

func TestNewerPolicyUsesModificationTimes(t *testing.T) {
	e, opts := seedConflict(t, "newer")
	remoteTime := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	e.server.PutAt("/Mods/shared.txt", []byte("remote-conflict"), remoteTime)
	localTime := time.Now().UTC().Truncate(time.Second)
	if err := os.Chtimes(filepath.Join(e.local, "shared.txt"), localTime, localTime); err != nil {
		t.Fatal(err)
	}
	r, err := e.run(opts)
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 1, 0, 0, 0, 0)
	if got, _ := e.server.Content("/Mods/shared.txt"); string(got) != "local-conflict" {
		t.Fatalf("newer local did not win: %q", got)
	}
}

func TestPushAndPullAreOneWayAndBackUpOverwrites(t *testing.T) {
	e := newTestEnv(t)
	e.write("local.txt", "local-v1")
	e.server.PutAt("/Mods/remote-only.txt", []byte("remote-only"), time.Now())
	r, err := e.run(Options{Password: "pw", Mode: ModePush, ConflictPolicy: "skip", Concurrency: 2, StateDir: e.stateDir})
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 1, 0, 0, 0, 0)
	if _, err := os.Stat(filepath.Join(e.local, "remote-only.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("push unexpectedly wrote local file")
	}
	if _, ok := e.server.Content("/Mods/remote-only.txt"); !ok {
		t.Fatal("push without delete removed remote-only file")
	}

	// Changing remote and pulling overwrites a differing local file but keeps a backup.
	e.server.PutAt("/Mods/local.txt", []byte("remote-v2"), time.Now())
	e.write("local.txt", "local-dirty")
	r, err = e.run(Options{Password: "pw", Mode: ModePull, ConflictPolicy: "skip", Concurrency: 2, StateDir: e.stateDir})
	if err != nil {
		t.Fatal(err)
	}
	if r.Downloaded < 1 || r.Backups < 1 || r.HistoryDir == "" {
		t.Fatalf("pull did not overwrite with backup: %+v", r)
	}
	if got, _ := e.read("local.txt"); got != "remote-v2" {
		t.Fatalf("pull local content %q", got)
	}
	if got, err := os.ReadFile(filepath.Join(r.HistoryDir, "local-before-overwrite", "local.txt")); err != nil || string(got) != "local-dirty" {
		t.Fatalf("pull backup %q, %v", got, err)
	}

	// Pull brought remote-only.txt down. Removing it locally and pushing with
	// delete archives and removes the remote copy.
	if err := os.Remove(filepath.Join(e.local, "remote-only.txt")); err != nil {
		t.Fatal(err)
	}
	opts := Options{Password: "pw", Mode: ModePush, PropagateDeletes: true, ConflictPolicy: "skip", Concurrency: 2, StateDir: e.stateDir}
	r, err = e.run(opts)
	if err != nil {
		t.Fatal(err)
	}
	if r.DeletedRemote != 1 || r.Backups != 1 || r.HistoryDir == "" {
		t.Fatalf("push delete expected backup: %+v", r)
	}
	if _, ok := e.server.Content("/Mods/remote-only.txt"); ok {
		t.Fatal("push delete left remote-only file")
	}
	if got, err := os.ReadFile(filepath.Join(r.HistoryDir, "remote-deleted", "remote-only.txt")); err != nil || string(got) != "remote-only" {
		t.Fatalf("push delete backup %q, %v", got, err)
	}
}

func TestAuthenticationFailureIsReportedAsAuth(t *testing.T) {
	e := newTestEnv(t)
	e.server.RequireBasicAuth("alice", "correct-password")
	e.write("a.txt", "alpha")
	opts := e.opts()
	opts.Password = "wrong-password"
	r, err := e.run(opts)
	if err == nil || r != nil || !dav.IsAuth(err) {
		t.Fatalf("want auth error, got report=%v err=%v", r, err)
	}
	opts.Password = "correct-password"
	r, err = e.run(opts)
	if err != nil {
		t.Fatalf("correct credentials failed: %v", err)
	}
	requireCounts(t, r, 1, 0, 0, 0, 0)
}

func TestDeleteVersusModifyConflicts(t *testing.T) {
	// Local deletion vs remote modification: default skips; remote-wins restores local.
	e := newTestEnv(t)
	e.write("x.txt", "base")
	if _, err := e.run(e.opts()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(e.local, "x.txt")); err != nil {
		t.Fatal(err)
	}
	e.server.PutAt("/Mods/x.txt", []byte("remote-edit"), time.Now())
	r, err := e.run(e.opts())
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 0, 0, 0, 0, 1)
	if _, ok := e.server.Content("/Mods/x.txt"); !ok {
		t.Fatal("skip should leave remote modification")
	}
	opts := e.opts()
	opts.ConflictPolicy = "remote"
	r, err = e.run(opts)
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 0, 1, 0, 0, 0)
}

func TestPathValidationAndExclusions(t *testing.T) {
	for _, bad := range []string{"../evil", "a/../../evil", "/absolute", `a\b`, "a//b", "./a", "", "a/./b"} {
		if _, err := safeJoin(t.TempDir(), bad); err == nil {
			t.Errorf("safeJoin accepted %q", bad)
		}
	}
	if runtime.GOOS == "windows" {
		for _, bad := range []string{"CON.txt", "dir/NUL", "bad:name.txt", "trailing.", "question?.txt"} {
			if err := validateForLocalOS(bad); err == nil {
				t.Errorf("validateForLocalOS accepted Windows-invalid %q", bad)
			}
		}
	}
	if !ShouldExclude("lovely", true, nil) {
		t.Error("top-level lovely runtime dir must be excluded")
	}
	if ShouldExclude("MyMod/lovely/patches.toml", false, nil) {
		t.Error("nested lovely patches belong to a mod and must be synced")
	}
	if !ShouldExclude("mod/.git/objects/ab", false, nil) {
		t.Error(".git content must be excluded")
	}
	if ShouldExclude("notes.txt", false, []string{"*.md"}) {
		t.Error("unrelated extension should not be excluded")
	}
	if !ShouldExclude("docs/readme.md", false, []string{"*.md"}) {
		t.Error("user exclude pattern did not apply")
	}
	if !ShouldExclude("cache/", true, []string{"cache/"}) {
		t.Error("user directory prefix did not apply")
	}
	if err := validateRelative("good/path.txt"); err != nil {
		t.Fatalf("valid relative rejected: %v", err)
	}
	if err := validateForLocalOS("MyMod/中文名.txt"); err != nil {
		t.Fatalf("unicode path rejected: %v", err)
	}
}

// TestRealInstalledMods is opt-in so normal unit tests stay hermetic. Set
// MODSYNC_TEST_REAL_MODS to a Balatro Mods directory to exercise a full first
// upload and a no-op follow-up against the installed, real multi-megabyte mods.
func TestRealInstalledMods(t *testing.T) {
	local := os.Getenv("MODSYNC_TEST_REAL_MODS")
	if local == "" {
		t.Skip("set MODSYNC_TEST_REAL_MODS to run against a real Mods directory")
	}
	e := newTestEnv(t)
	e.local = local
	e.cfg.LocalDir = local
	r, err := e.run(e.opts())
	if err != nil {
		t.Fatal(err)
	}
	if r.Errors != 0 || r.Uploaded == 0 || r.Uploaded != r.LocalFiles {
		t.Fatalf("real mods first upload mismatch: %+v", r)
	}
	t.Logf("real Mods round-trip: files=%d uploaded=%d remoteFiles=%d bytes=%d", r.LocalFiles, r.Uploaded, r.RemoteFiles, r.BytesUploaded)
	opts := e.opts()
	opts.DryRun = true
	r, err = e.run(opts)
	if err != nil {
		t.Fatal(err)
	}
	requireCounts(t, r, 0, 0, 0, 0, 0)
}
