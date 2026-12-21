package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"balatro-modsync/internal/config"
	"balatro-modsync/internal/dav"
)

const (
	ModeTwoWay = "two-way"
	ModePush   = "push"
	ModePull   = "pull"
)

type Options struct {
	Password         string
	DryRun           bool
	Mode             string
	PropagateDeletes bool
	ConflictPolicy   string
	Concurrency      int
	Excludes         []string
	StateDir         string
}

type Action struct {
	Type   string `json:"type"`
	Path   string `json:"path"`
	Detail string `json:"detail,omitempty"`
	Status string `json:"status"`
}

type Report struct {
	DryRun          bool     `json:"dry_run"`
	Mode            string   `json:"mode"`
	LocalFiles      int      `json:"local_files"`
	RemoteFiles     int      `json:"remote_files"`
	Uploaded        int      `json:"uploaded"`
	Downloaded      int      `json:"downloaded"`
	DeletedRemote   int      `json:"deleted_remote"`
	DeletedLocal    int      `json:"deleted_local"`
	Conflicts       int      `json:"conflicts"`
	Backups         int      `json:"backups"`
	Errors          int      `json:"errors"`
	BytesUploaded   int64    `json:"bytes_uploaded"`
	BytesDownloaded int64    `json:"bytes_downloaded"`
	HistoryDir      string   `json:"history_dir,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
	Actions         []Action `json:"actions,omitempty"`
}

type remoteFile struct {
	entry dav.Entry
	hash  string
	size  int64
	data  []byte
}

type taskKind int

const (
	tkUpload taskKind = iota
	tkDownload
	tkDeleteRemote
	tkDeleteLocal
)

type task struct {
	kind          taskKind
	path          string
	reason        string
	hash          string
	size          int64
	remoteExists  bool
	remoteETag    string
	remoteModTime time.Time
	backupRemote  bool
	backupLocal   bool
	removeBase    bool
}

type Engine struct {
	cfg        *config.Config
	opts       Options
	client     *dav.Client
	localRoot  string
	baseURL    string
	statePath  string
	stateID    string
	stateDir   string
	runStamp   string
	state      *State
	local      map[string]LocalFile
	remote     map[string]remoteFile
	mu         sync.Mutex
	report     Report
	errs       []error
	historyDir string
}

func Run(ctx context.Context, cfg *config.Config, opts Options) (*Report, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	if opts.Mode == "" {
		opts.Mode = ModeTwoWay
	}
	switch opts.Mode {
	case ModeTwoWay, ModePush, ModePull:
	default:
		return nil, fmt.Errorf("未知同步模式 %q", opts.Mode)
	}
	if opts.Concurrency == 0 {
		opts.Concurrency = cfg.Concurrency
	}
	if opts.Concurrency < 1 || opts.Concurrency > 16 {
		return nil, errors.New("并发数必须在 1 到 16 之间")
	}
	if opts.ConflictPolicy == "" {
		opts.ConflictPolicy = cfg.ConflictPolicy
	}
	switch opts.ConflictPolicy {
	case "skip", "local", "remote", "newer":
	default:
		return nil, fmt.Errorf("未知冲突策略 %q", opts.ConflictPolicy)
	}
	if opts.Password == "" {
		return nil, config.ErrPasswordMissing
	}
	baseURL, err := cfg.BaseURL()
	if err != nil {
		return nil, err
	}
	stateDir := opts.StateDir
	if stateDir == "" {
		stateDir, err = config.DefaultStateDir()
		if err != nil {
			return nil, err
		}
	}
	id, err := StateID(cfg.LocalDir, baseURL)
	if err != nil {
		return nil, err
	}
	statePath := filepath.Join(stateDir, "state-"+id+".json")
	state, err := LoadState(statePath)
	if err != nil {
		return nil, err
	}
	if state == nil {
		state = NewState(baseURL, cfg.LocalDir)
	}
	client, err := dav.New(baseURL, cfg.Username, opts.Password, time.Duration(cfg.TimeoutSeconds)*time.Second, cfg.Retries)
	if err != nil {
		return nil, err
	}
	localAbs, err := filepath.Abs(cfg.LocalDir)
	if err != nil {
		return nil, err
	}
	e := &Engine{
		cfg: cfg, opts: opts, client: client, localRoot: filepath.Clean(localAbs), baseURL: baseURL,
		statePath: statePath, stateID: id, stateDir: stateDir, runStamp: time.Now().Format("20060102-150405"),
		state: state, report: Report{DryRun: opts.DryRun, Mode: opts.Mode, HistoryDir: ""},
	}
	local, warnings, err := ScanLocal(cfg.LocalDir, opts.Excludes)
	if err != nil {
		return nil, err
	}
	e.local = local
	e.report.Warnings = append(e.report.Warnings, warnings...)
	e.report.LocalFiles = len(local)
	if err := e.readRemote(ctx); err != nil {
		return nil, err
	}
	e.report.RemoteFiles = len(e.remote)
	if err := e.checkCaseCollisions(); err != nil {
		return nil, err
	}
	var tasks []*task
	switch opts.Mode {
	case ModeTwoWay:
		tasks = e.planTwoWay()
	case ModePush:
		tasks = e.planPush()
	case ModePull:
		tasks = e.planPull()
	}
	if opts.DryRun {
		e.recordPlanned(tasks)
	} else {
		e.execute(ctx, tasks)
	}
	if err := ctx.Err(); err != nil {
		e.addError(err)
	}
	if !opts.DryRun {
		e.mu.Lock()
		e.report.HistoryDir = e.historyDir
		e.report.Errors = len(e.errs)
		e.mu.Unlock()
		if err := SaveState(statePath, e.state); err != nil {
			return &e.report, errors.Join(append(e.errs, fmt.Errorf("保存同步状态: %w", err))...)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.report.Errors = len(e.errs)
	return &e.report, errors.Join(e.errs...)
}

// Windows filesystems are case-insensitive. Two remote names differing only
// by case (or a remote name that collides with a differently-cased local name)
// would make downloads overwrite each other, so stop before changing anything.
func (e *Engine) checkCaseCollisions() error {
	if runtime.GOOS != "windows" {
		return nil
	}
	seenRemote := map[string]string{}
	for rel := range e.remote {
		lower := strings.ToLower(rel)
		if other, ok := seenRemote[lower]; ok && other != rel {
			return fmt.Errorf("远端存在仅大小写不同的文件 %q 与 %q；Windows 无法安全同步，请先在远端改名", other, rel)
		}
		seenRemote[lower] = rel
	}
	seenLocal := map[string]string{}
	for rel := range e.local {
		lower := strings.ToLower(rel)
		if other, ok := seenLocal[lower]; ok && other != rel {
			return fmt.Errorf("本地存在仅大小写不同的文件 %q 与 %q；Windows 无法安全同步", other, rel)
		}
		seenLocal[lower] = rel
		if remoteRel, ok := seenRemote[lower]; ok && remoteRel != rel {
			return fmt.Errorf("远端路径 %q 与本地路径 %q 仅大小写不同；Windows 无法安全同步，请先在远端或本地统一大小写", remoteRel, rel)
		}
	}
	return nil
}

func (e *Engine) addError(err error) {
	if err == nil {
		return
	}
	e.mu.Lock()
	e.errs = append(e.errs, err)
	e.report.Errors = len(e.errs)
	e.mu.Unlock()
}

func (e *Engine) addAction(a Action) {
	e.report.Actions = append(e.report.Actions, a)
}

func (e *Engine) readRemote(ctx context.Context) error {
	entries, err := e.client.List(ctx)
	if err != nil {
		if dav.IsNotFound(err) {
			entries = nil
		} else {
			return err
		}
	}
	e.remote = map[string]remoteFile{}
	for _, entry := range entries {
		if entry.Collection || entry.Path == "" {
			continue
		}
		if ShouldExclude(entry.Path, false, e.opts.Excludes) {
			e.report.Warnings = append(e.report.Warnings, "忽略远端非模组文件: "+entry.Path)
			continue
		}
		rf := remoteFile{entry: entry, size: entry.Size}
		base, haveBase := e.state.Entries[entry.Path]
		trusted := haveBase && base.RemoteETag != "" && base.RemoteETag == entry.ETag && base.Size == entry.Size
		if trusted {
			rf.hash = base.Hash
			rf.size = base.Size
		} else {
			data, meta, err := e.client.GetBytes(ctx, entry.Path)
			if err != nil {
				return fmt.Errorf("读取远端 %s: %w", entry.Path, err)
			}
			sum := sha256.Sum256(data)
			rf.hash = hex.EncodeToString(sum[:])
			rf.size = int64(len(data))
			rf.data = data
			if entry.ETag == "" {
				entry.ETag = meta.ETag
				rf.entry = entry
			}
		}
		e.remote[entry.Path] = rf
	}
	return nil
}

func unionKeys(maps ...map[string]bool) []string {
	set := map[string]bool{}
	for _, m := range maps {
		for k := range m {
			set[k] = true
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (e *Engine) setBaseIfLive(rel string, be BaseEntry) {
	if e.opts.DryRun {
		return
	}
	e.state.Entries[rel] = be
}

func (e *Engine) removeBaseIfLive(rel string) {
	if !e.opts.DryRun {
		delete(e.state.Entries, rel)
	}
}

func (e *Engine) conflict(rel, detail string) {
	e.report.Conflicts++
	e.addAction(Action{Type: "conflict", Path: rel, Detail: detail, Status: "conflict"})
}

func (e *Engine) baseEntry(rel string, hash string, size int64, etag string) BaseEntry {
	return BaseEntry{Hash: hash, Size: size, RemoteETag: etag}
}

func (e *Engine) planTwoWay() []*task {
	var tasks []*task
	localSet, remoteSet, baseSet := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for k := range e.local {
		localSet[k] = true
	}
	for k := range e.remote {
		remoteSet[k] = true
	}
	for k := range e.state.Entries {
		baseSet[k] = true
	}
	for _, rel := range unionKeys(localSet, remoteSet, baseSet) {
		l, lok := e.local[rel]
		r, rok := e.remote[rel]
		b, bok := e.state.Entries[rel]
		if !lok && !rok {
			e.removeBaseIfLive(rel)
			continue
		}
		if !bok {
			if lok && !rok {
				tasks = append(tasks, &task{kind: tkUpload, path: rel, hash: l.Hash, size: l.Size, reason: "本地新增"})
				continue
			}
			if !lok && rok {
				tasks = append(tasks, &task{kind: tkDownload, path: rel, hash: r.hash, size: r.size, remoteETag: r.entry.ETag, reason: "远端新增"})
				continue
			}
			if l.Hash == r.hash {
				e.setBaseIfLive(rel, BaseEntry{Hash: r.hash, Size: r.size, RemoteETag: r.entry.ETag})
				continue
			}
			winner := e.conflictWinner(rel, lok, rok, l, r)
			if winner == "skip" {
				e.conflict(rel, "两边都新增了同名但内容不同的文件")
				continue
			}
			t := e.conflictTask(rel, winner, lok, rok, l, r, b)
			if t != nil {
				tasks = append(tasks, t)
			}
			continue
		}
		if lok && rok && l.Hash == r.hash {
			e.setBaseIfLive(rel, BaseEntry{Hash: r.hash, Size: r.size, RemoteETag: r.entry.ETag})
			continue
		}
		localChanged := !lok || l.Hash != b.Hash
		remoteChanged := !rok || r.hash != b.Hash
		if !localChanged && !remoteChanged {
			// Metadata-only difference, content hashes already agree.
			e.setBaseIfLive(rel, BaseEntry{Hash: r.hash, Size: r.size, RemoteETag: r.entry.ETag})
			continue
		}
		if localChanged && !remoteChanged {
			if lok {
				t := &task{kind: tkUpload, path: rel, hash: l.Hash, size: l.Size, remoteExists: true, remoteETag: r.entry.ETag, reason: "本地已更新"}
				tasks = append(tasks, t)
			} else if e.opts.PropagateDeletes {
				tasks = append(tasks, &task{kind: tkDeleteRemote, path: rel, hash: r.hash, size: r.size, remoteExists: true, remoteETag: r.entry.ETag, backupRemote: true, removeBase: true, reason: "本地已删除，传播到远端"})
			} else {
				tasks = append(tasks, &task{kind: tkDownload, path: rel, hash: r.hash, size: r.size, remoteETag: r.entry.ETag, reason: "本地缺失，从远端恢复（未开启删除传播）"})
			}
			continue
		}
		if !localChanged && remoteChanged {
			if rok {
				t := &task{kind: tkDownload, path: rel, hash: r.hash, size: r.size, remoteETag: r.entry.ETag, reason: "远端已更新"}
				tasks = append(tasks, t)
			} else if e.opts.PropagateDeletes {
				tasks = append(tasks, &task{kind: tkDeleteLocal, path: rel, backupLocal: true, removeBase: true, reason: "远端已删除，传播到本地"})
			} else {
				t := &task{kind: tkUpload, path: rel, hash: l.Hash, size: l.Size, reason: "远端缺失，从本地恢复（未开启删除传播）"}
				tasks = append(tasks, t)
			}
			continue
		}
		// Both sides changed relative to the baseline.
		winner := e.conflictWinner(rel, lok, rok, l, r)
		if winner == "skip" {
			detail := "两边从上次同步后都有修改"
			if !lok || !rok {
				detail = "一边删除而另一边修改了文件"
			}
			e.conflict(rel, detail)
			continue
		}
		t := e.conflictTask(rel, winner, lok, rok, l, r, b)
		if t != nil {
			tasks = append(tasks, t)
		}
	}
	return tasks
}

func (e *Engine) conflictWinner(rel string, lok, rok bool, l LocalFile, r remoteFile) string {
	switch e.opts.ConflictPolicy {
	case "skip":
		return "skip"
	case "local":
		return "local"
	case "remote":
		return "remote"
	case "newer":
		if !lok || !rok || r.entry.LastModified.IsZero() || l.ModTime.IsZero() {
			return "skip"
		}
		lt, rt := l.ModTime.UTC().Truncate(time.Second), r.entry.LastModified.UTC().Truncate(time.Second)
		if lt.After(rt) {
			return "local"
		}
		if rt.After(lt) {
			return "remote"
		}
		return "skip"
	}
	return "skip"
}

// conflictTask builds the direction-specific action for a resolved conflict.
// b is unused by the current logic but retained to make it explicit that the
// caller already established a baseline; metadata is refreshed on success.
func (e *Engine) conflictTask(rel, winner string, lok, rok bool, l LocalFile, r remoteFile, b BaseEntry) *task {
	if winner == "local" {
		if !lok {
			return &task{kind: tkDeleteRemote, path: rel, hash: r.hash, size: r.size, remoteExists: true, remoteETag: r.entry.ETag, backupRemote: true, removeBase: true, reason: "冲突策略 local：删除远端"}
		}
		return &task{kind: tkUpload, path: rel, hash: l.Hash, size: l.Size, remoteExists: rok, remoteETag: r.entry.ETag, backupRemote: rok, reason: "冲突策略 " + e.opts.ConflictPolicy + "：保留本地版本并上传"}
	}
	if winner == "remote" {
		if !rok {
			return &task{kind: tkDeleteLocal, path: rel, backupLocal: lok, removeBase: true, reason: "冲突策略 " + e.opts.ConflictPolicy + "：采用远端删除"}
		}
		return &task{kind: tkDownload, path: rel, hash: r.hash, size: r.size, remoteETag: r.entry.ETag, backupLocal: lok, reason: "冲突策略 " + e.opts.ConflictPolicy + "：保留远端版本并下载"}
	}
	return nil
}

func (e *Engine) planPush() []*task {
	var tasks []*task
	localSet, remoteSet, baseSet := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for k := range e.local {
		localSet[k] = true
	}
	for k := range e.remote {
		remoteSet[k] = true
	}
	for k := range e.state.Entries {
		baseSet[k] = true
	}
	for _, rel := range unionKeys(localSet, remoteSet, baseSet) {
		l, lok := e.local[rel]
		r, rok := e.remote[rel]
		if lok {
			if !rok || l.Hash != r.hash {
				reason := "推送更新"
				if !rok {
					reason = "推送新增"
				}
				tasks = append(tasks, &task{kind: tkUpload, path: rel, hash: l.Hash, size: l.Size, remoteETag: r.entry.ETag, backupRemote: rok, reason: reason})
			} else {
				e.setBaseIfLive(rel, BaseEntry{Hash: l.Hash, Size: l.Size, RemoteETag: r.entry.ETag})
			}
			continue
		}
		if rok {
			if e.opts.PropagateDeletes {
				tasks = append(tasks, &task{kind: tkDeleteRemote, path: rel, hash: r.hash, size: r.size, remoteETag: r.entry.ETag, backupRemote: true, removeBase: true, reason: "本地没有且允许删除远端"})
			} else {
				e.removeBaseIfLive(rel)
			}
		} else {
			e.removeBaseIfLive(rel)
		}
	}
	return tasks
}

func (e *Engine) planPull() []*task {
	var tasks []*task
	localSet, remoteSet, baseSet := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for k := range e.local {
		localSet[k] = true
	}
	for k := range e.remote {
		remoteSet[k] = true
	}
	for k := range e.state.Entries {
		baseSet[k] = true
	}
	for _, rel := range unionKeys(localSet, remoteSet, baseSet) {
		l, lok := e.local[rel]
		r, rok := e.remote[rel]
		if rok {
			if !lok || l.Hash != r.hash {
				reason := "拉取新增"
				if lok {
					reason = "拉取并覆盖本地不同版本（旧版本已备份）"
				}
				tasks = append(tasks, &task{kind: tkDownload, path: rel, hash: r.hash, size: r.size, remoteETag: r.entry.ETag, backupLocal: lok, reason: reason})
			} else {
				e.setBaseIfLive(rel, BaseEntry{Hash: r.hash, Size: r.size, RemoteETag: r.entry.ETag})
			}
			continue
		}
		if lok {
			if e.opts.PropagateDeletes {
				tasks = append(tasks, &task{kind: tkDeleteLocal, path: rel, backupLocal: true, removeBase: true, reason: "远端没有且允许删除本地"})
			} else {
				e.removeBaseIfLive(rel)
			}
		} else {
			e.removeBaseIfLive(rel)
		}
	}
	return tasks
}

func (e *Engine) recordPlanned(tasks []*task) {
	for _, t := range tasks {
		switch t.kind {
		case tkUpload:
			e.report.Uploaded++
			e.report.BytesUploaded += t.size
			e.addAction(Action{Type: "upload", Path: t.path, Detail: t.reason, Status: "plan"})
		case tkDownload:
			e.report.Downloaded++
			e.report.BytesDownloaded += t.size
			e.addAction(Action{Type: "download", Path: t.path, Detail: t.reason, Status: "plan"})
		case tkDeleteRemote:
			e.report.DeletedRemote++
			e.addAction(Action{Type: "delete-remote", Path: t.path, Detail: t.reason, Status: "plan"})
		case tkDeleteLocal:
			e.report.DeletedLocal++
			e.addAction(Action{Type: "delete-local", Path: t.path, Detail: t.reason, Status: "plan"})
		}
	}
}

func (e *Engine) execute(ctx context.Context, tasks []*task) {
	if len(tasks) == 0 {
		return
	}
	jobs := make(chan *task)
	var wg sync.WaitGroup
	for i := 0; i < e.opts.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range jobs {
				if ctx.Err() != nil {
					continue
				}
				if err := e.executeOne(ctx, t); err != nil {
					e.addError(fmt.Errorf("%s: %w", t.path, err))
					e.mu.Lock()
					e.addAction(Action{Type: kindName(t.kind), Path: t.path, Detail: err.Error(), Status: "error"})
					e.mu.Unlock()
				}
			}
		}()
	}
	for _, t := range tasks {
		if ctx.Err() != nil {
			break
		}
		jobs <- t
	}
	close(jobs)
	wg.Wait()
}

func kindName(k taskKind) string {
	switch k {
	case tkUpload:
		return "upload"
	case tkDownload:
		return "download"
	case tkDeleteRemote:
		return "delete-remote"
	default:
		return "delete-local"
	}
}

func (e *Engine) executeOne(ctx context.Context, t *task) error {
	switch t.kind {
	case tkUpload:
		return e.doUpload(ctx, t)
	case tkDownload:
		return e.doDownload(ctx, t)
	case tkDeleteRemote:
		return e.doDeleteRemote(ctx, t)
	case tkDeleteLocal:
		return e.doDeleteLocal(ctx, t)
	}
	return errors.New("未知操作")
}

func shaHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (e *Engine) doUpload(ctx context.Context, t *task) error {
	target, err := e.localTarget(t.path)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return err
	}
	if got := shaHex(data); got != t.hash {
		return errors.New("本地文件在扫描后发生变化，本次未上传；请重新运行同步")
	}
	if t.backupRemote && t.remoteExists {
		old, err := e.remoteBytes(ctx, t.path)
		if err != nil {
			return fmt.Errorf("备份远端旧版本: %w", err)
		}
		if err := e.backupBytes("remote-before-overwrite", t.path, old); err != nil {
			return fmt.Errorf("备份远端旧版本: %w", err)
		}
	}
	etag, err := e.client.Put(ctx, t.path, data, t.remoteETag, !t.remoteExists)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.state.Entries[t.path] = BaseEntry{Hash: t.hash, Size: int64(len(data)), RemoteETag: etag}
	e.report.Uploaded++
	e.report.BytesUploaded += int64(len(data))
	e.addAction(Action{Type: "upload", Path: t.path, Detail: t.reason, Status: "ok"})
	e.mu.Unlock()
	return nil
}

func (e *Engine) remoteBytes(ctx context.Context, rel string) ([]byte, error) {
	r, ok := e.remote[rel]
	if !ok {
		return nil, errors.New("远端文件不存在")
	}
	var data []byte
	if r.data != nil {
		data = r.data
	} else {
		var err error
		data, _, err = e.client.GetBytes(ctx, rel)
		if err != nil {
			return nil, err
		}
	}
	if shaHex(data) != r.hash {
		return nil, errors.New("远端内容与扫描时不一致（可能被并发修改），请重新运行同步")
	}
	return data, nil
}

func (e *Engine) doDownload(ctx context.Context, t *task) error {
	data, err := e.remoteBytes(ctx, t.path)
	if err != nil {
		return err
	}
	target, err := e.localTarget(t.path)
	if err != nil {
		return err
	}
	if t.backupLocal {
		if err := e.backupLocalFile("local-before-overwrite", t.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("备份本地旧版本: %w", err)
		}
	}
	if err := atomicWrite(target, data, 0o644); err != nil {
		return err
	}
	e.mu.Lock()
	e.state.Entries[t.path] = BaseEntry{Hash: t.hash, Size: int64(len(data)), RemoteETag: t.remoteETag}
	e.report.Downloaded++
	e.report.BytesDownloaded += int64(len(data))
	e.addAction(Action{Type: "download", Path: t.path, Detail: t.reason, Status: "ok"})
	e.mu.Unlock()
	return nil
}

func (e *Engine) doDeleteRemote(ctx context.Context, t *task) error {
	if t.backupRemote {
		data, err := e.remoteBytes(ctx, t.path)
		if err != nil {
			return fmt.Errorf("备份待删除远端文件: %w", err)
		}
		if err := e.backupBytes("remote-deleted", t.path, data); err != nil {
			return fmt.Errorf("备份待删除远端文件: %w", err)
		}
	}
	err := e.client.Delete(ctx, t.path, t.remoteETag)
	if err != nil && !dav.IsNotFound(err) {
		return err
	}
	e.mu.Lock()
	delete(e.state.Entries, t.path)
	e.report.DeletedRemote++
	e.addAction(Action{Type: "delete-remote", Path: t.path, Detail: t.reason, Status: "ok"})
	e.mu.Unlock()
	return nil
}

func (e *Engine) doDeleteLocal(ctx context.Context, t *task) error {
	_ = ctx
	target, err := e.localTarget(t.path)
	if err != nil {
		return err
	}
	if t.backupLocal {
		if err := e.backupLocalFile("local-deleted", t.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("备份待删除本地文件: %w", err)
		}
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	e.pruneEmptyDirs(filepath.Dir(target))
	e.mu.Lock()
	delete(e.state.Entries, t.path)
	e.report.DeletedLocal++
	e.addAction(Action{Type: "delete-local", Path: t.path, Detail: t.reason, Status: "ok"})
	e.mu.Unlock()
	return nil
}

func (e *Engine) historyDirectory(kind string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.historyDir == "" {
		e.historyDir = filepath.Join(e.stateDir, "history", e.stateID, e.runStamp)
	}
	dir := filepath.Join(e.historyDir, kind)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func (e *Engine) backupBytes(kind, rel string, data []byte) error {
	dir, err := e.historyDirectory(kind)
	if err != nil {
		return err
	}
	target, err := safeJoin(dir, rel)
	if err != nil {
		return err
	}
	if err := atomicWrite(target, data, 0o600); err != nil {
		return err
	}
	e.mu.Lock()
	e.report.Backups++
	e.report.HistoryDir = e.historyDir
	e.mu.Unlock()
	return nil
}

func (e *Engine) backupLocalFile(kind, rel string) error {
	source, err := e.localTarget(rel)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return e.backupBytes(kind, rel, data)
}

func (e *Engine) pruneEmptyDirs(dir string) {
	for {
		clean := filepath.Clean(dir)
		if clean == e.localRoot || len(clean) <= len(e.localRoot) || !strings.HasPrefix(strings.ToLower(clean), strings.ToLower(e.localRoot+string(os.PathSeparator))) {
			return
		}
		if err := os.Remove(clean); err != nil {
			return
		}
		dir = filepath.Dir(clean)
	}
}

func validateRelative(rel string) error {
	if rel == "" || strings.ContainsRune(rel, '\x00') || strings.Contains(rel, "\\") {
		return fmt.Errorf("不安全或为空的相对路径 %q", rel)
	}
	if strings.HasPrefix(rel, "/") || path.Clean(rel) != rel {
		return fmt.Errorf("相对路径未规范化 %q", rel)
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("相对路径含危险段 %q", rel)
		}
	}
	return nil
}

func safeJoin(root, rel string) (string, error) {
	if err := validateRelative(rel); err != nil {
		return "", err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	target := filepath.Join(absRoot, filepath.FromSlash(rel))
	inside, err := filepath.Rel(absRoot, target)
	if err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(os.PathSeparator)) || filepath.IsAbs(inside) {
		return "", fmt.Errorf("路径 %q 越出目标目录", rel)
	}
	return target, nil
}

var windowsReserved = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true, "com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true, "lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

func validateForLocalOS(rel string) error {
	if err := validateRelative(rel); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		return nil
	}
	for _, part := range strings.Split(rel, "/") {
		if strings.ContainsAny(part, `<>:"|?*`) || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return fmt.Errorf("远端路径 %q 含 Windows 不允许的文件名", rel)
		}
		for _, r := range part {
			if r < 32 {
				return fmt.Errorf("远端路径 %q 含控制字符", rel)
			}
		}
		base := strings.ToLower(part)
		if i := strings.IndexByte(base, '.'); i >= 0 {
			base = base[:i]
		}
		if windowsReserved[base] {
			return fmt.Errorf("远端路径 %q 使用 Windows 保留设备名", rel)
		}
	}
	return nil
}

func (e *Engine) localTarget(rel string) (string, error) {
	if err := validateForLocalOS(rel); err != nil {
		return "", err
	}
	target, err := safeJoin(e.localRoot, rel)
	if err != nil {
		return "", err
	}
	// Reject symlink components below the mods root. The root itself may be a
	// user-chosen symlink, but no remote path may redirect writes through a
	// link inside it.
	cur := e.localRoot
	for _, part := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("拒绝通过符号链接写入 %q", rel)
		}
	}
	return target, nil
}

func atomicWrite(target string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".modsync-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil && runtime.GOOS != "windows" {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}
