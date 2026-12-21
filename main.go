package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"balatro-modsync/internal/bundle"
	"balatro-modsync/internal/config"
	"balatro-modsync/internal/dav"
	"balatro-modsync/internal/syncer"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

const mainHelp = `balatro-modsync — 《小丑牌》Mod 的 WebDAV 双向同步工具

用法:
  modsync init      初始化配置（密码不会保存）
  modsync test      测试 WebDAV 连接与认证
  modsync status    只读检查本地与远端的差异
  modsync sync      双向同步（默认不传播删除，冲突时两边都保留）
  modsync push      单向推送：本地 -> 远端
  modsync pull      单向拉取：远端 -> 本地
  modsync pack      只打包：生成可复现的压缩模组包和 .sha256
  modsync version   查看版本

常用示例:
  modsync init --url https://dav.example.com/path --username alice
  modsync status --verbose
  modsync sync --dry-run
  modsync sync
  modsync sync --delete
  modsync push --dry-run
  modsync pull --verbose

压缩后上传（archive_mode）:
  在 config.json 设置 "archive_mode": true（或 init --archive）。
  sync/push 会先把本地 Mods 自动打成确定性的单个 ZIP + SHA-256，再上传这两个文件；
  模组内容未变时重复执行不会重复上传。pull 不适用于压缩上传模式。

密码请放在环境变量 MODSYNC_PASSWORD 中，或用 --password-stdin 从标准输入读取。
每个子命令都支持 --help。默认仅同步 Mods 目录，不会同步存档或 WebDAV 密码。
`

type boolOption struct {
	value bool
	set   bool
}

func (b *boolOption) String() string { return strconv.FormatBool(b.value) }
func (b *boolOption) Set(s string) error {
	v, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	b.value, b.set = v, true
	return nil
}
func (b *boolOption) IsBoolFlag() bool { return true }

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, mainHelp)
		return 0
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, mainHelp)
		return 0
	case "version", "--version", "-version":
		fmt.Fprintf(stdout, "balatro-modsync %s\n", version)
		return 0
	case "init":
		return cmdInit(args[1:], stdout, stderr)
	case "test":
		return cmdTest(ctx, args[1:], stdin, stdout, stderr)
	case "status":
		return cmdSync(ctx, "status", args[1:], stdin, stdout, stderr)
	case "sync":
		return cmdSync(ctx, "sync", args[1:], stdin, stdout, stderr)
	case "push":
		return cmdSync(ctx, "push", args[1:], stdin, stdout, stderr)
	case "pull":
		return cmdSync(ctx, "pull", args[1:], stdin, stdout, stderr)
	case "pack":
		return cmdPack(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "未知子命令 %q。运行 modsync help 查看用法。\n", args[0])
		return 2
	}
}

func configPathOrDefault(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	return config.DefaultConfigPath()
}

func cmdInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法: modsync init --url <WebDAV基础URL> --username <账号> [选项]")
		fmt.Fprintln(stderr, "选项:")
		fs.PrintDefaults()
	}
	urlValue := fs.String("url", os.Getenv("MODSYNC_URL"), "WebDAV 基础 URL，例如 https://cloud.example.com/remote.php/dav/files/alice")
	username := fs.String("username", os.Getenv("MODSYNC_USERNAME"), "WebDAV 用户名（不是密码）")
	remoteDir := fs.String("remote-dir", "BalatroMods", "远端基础 URL 下的模组目录；传空字符串可把 URL 本身当作模组根目录")
	localDir := fs.String("local-dir", "", "本地 Mods 目录；留空自动检测 Balatro/Lovely 的默认位置")
	passwordEnv := fs.String("password-env", config.DefaultPasswordEnv, "存放密码的环境变量名")
	configFile := fs.String("config", "", "配置文件路径；留空使用系统用户配置目录")
	concurrency := fs.Int("concurrency", 4, "并行传输数（1-16）")
	timeout := fs.Int("timeout", 30, "单次 HTTP 请求超时秒数（3-600）")
	retries := fs.Int("retries", 2, "网络错误/429/5xx 重试次数（0-10）")
	conflict := fs.String("conflict", "skip", "双向同步冲突策略：skip、local、remote、newer")
	deleteFlag := fs.Bool("delete", false, "双向同步时传播删除；也可稍后编辑 propagate_deletes 或每次用 --delete")
	archiveMode := fs.Bool("archive", false, "压缩后上传模式：sync/push 先打包为单个 ZIP 与 .sha256 再上传")
	archiveName := fs.String("archive-name", "balatro-mods.zip", "压缩上传模式使用的远端 ZIP 文件名")
	insecure := fs.Bool("allow-insecure-http", false, "允许非本机明文 HTTP（不推荐，密码会明文传输）")
	force := fs.Bool("force", false, "覆盖已有配置文件")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "init 不接受位置参数。")
		return 2
	}
	path, err := configPathOrDefault(*configFile)
	if err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		return 2
	}
	if _, err := os.Stat(path); err == nil && !*force {
		fmt.Fprintf(stderr, "配置文件已存在：%s\n如确认覆盖请加 --force。\n", path)
		return 2
	}
	if *localDir == "" {
		*localDir, err = config.DefaultLocalDir()
		if err != nil {
			fmt.Fprintln(stderr, "错误:", err)
			return 2
		}
	}
	cfg := &config.Config{
		URL: *urlValue, Username: *username, RemoteDir: strings.TrimSpace(*remoteDir),
		LocalDir: *localDir, PasswordEnv: *passwordEnv, Concurrency: *concurrency,
		TimeoutSeconds: *timeout, Retries: *retries, ConflictPolicy: *conflict,
		PropagateDeletes: *deleteFlag, ArchiveMode: *archiveMode, ArchiveName: *archiveName,
		AllowInsecureHTTP: *insecure,
	}
	if err := cfg.Normalize(); err != nil {
		fmt.Fprintln(stderr, "配置错误:", err)
		return 2
	}
	if err := config.Save(path, cfg); err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		return 2
	}
	base, _ := cfg.BaseURL()
	fmt.Fprintf(stdout, "已写入配置：%s\n", path)
	fmt.Fprintf(stdout, "本地 Mods：%s\n远端目录：%s\n用户名：%s\n", cfg.LocalDir, base, cfg.Username)
	if cfg.ArchiveMode {
		fmt.Fprintf(stdout, "上传方式：压缩后上传（单个 %s + %s.sha256）\n", cfg.ArchiveName, cfg.ArchiveName)
	}
	fmt.Fprintln(stdout, "密码没有保存。下一步请设置环境变量 MODSYNC_PASSWORD，然后运行 modsync test 和 modsync status --verbose。")
	fmt.Fprintln(stdout, "确认计划无误后，先用 modsync sync --dry-run 预演，再执行 modsync sync。")
	return 0
}

func cmdTest(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法: modsync test [--config 文件] [--password-stdin]")
		fs.PrintDefaults()
	}
	configFile := fs.String("config", "", "配置文件路径")
	passwordStdin := fs.Bool("password-stdin", false, "从标准输入第一行读取密码")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	path, err := configPathOrDefault(*configFile)
	if err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		return 2
	}
	cfg, err := config.Load(path)
	if err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		return 2
	}
	password, err := cfg.Password(*passwordStdin, stdin)
	if err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		return 2
	}
	base, _ := cfg.BaseURL()
	client, err := dav.New(base, cfg.Username, password, time.Duration(cfg.TimeoutSeconds)*time.Second, cfg.Retries)
	if err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		return 2
	}
	entry, err := client.Test(ctx)
	if err != nil {
		if dav.IsNotFound(err) {
			fmt.Fprintf(stdout, "连接与认证成功，但远端目录尚不存在：%s\n首次 sync/push 会自动创建它。\n", base)
			return 0
		}
		fmt.Fprintln(stderr, "连接测试失败:", err)
		if dav.IsAuth(err) {
			return 3
		}
		return 3
	}
	if !entry.Collection {
		fmt.Fprintf(stderr, "远端 URL 指向的是文件而不是集合目录：%s\n", base)
		return 3
	}
	fmt.Fprintf(stdout, "连接成功：%s\n认证有效，远端目录可访问。\n", base)
	return 0
}

type syncFlags struct {
	configFile    string
	passwordStdin bool
	json          bool
	verbose       bool
	dryRun        bool
	deleteOpt     boolOption
	conflict      string
	mode          string
	concurrency   int
	stateDir      string
}

func cmdSync(ctx context.Context, command string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "用法: modsync %s [选项]\n", command)
		fs.PrintDefaults()
	}
	var sf syncFlags
	fs.StringVar(&sf.configFile, "config", "", "配置文件路径")
	fs.BoolVar(&sf.passwordStdin, "password-stdin", false, "从标准输入第一行读取密码")
	fs.BoolVar(&sf.json, "json", false, "输出机器可读的 JSON 报告")
	fs.BoolVar(&sf.verbose, "verbose", false, "列出逐文件操作")
	fs.BoolVar(&sf.dryRun, "dry-run", false, "只计算并展示计划，不写入本地、远端或状态")
	fs.Var(&sf.deleteOpt, "delete", "传播删除（不带值时启用；--delete=false 可覆盖配置为关闭）")
	fs.StringVar(&sf.conflict, "conflict", "", "本次冲突策略：skip、local、remote、newer（默认取配置）")
	fs.IntVar(&sf.concurrency, "concurrency", 0, "本次并行传输数（覆盖配置）")
	fs.StringVar(&sf.stateDir, "state-dir", "", "覆盖本地同步状态和历史备份目录（通常无需设置）")
	if command == "sync" {
		fs.StringVar(&sf.mode, "mode", syncer.ModeTwoWay, "同步模式：two-way、push、pull；也可直接用 push/pull 子命令")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "%s 不接受位置参数。\n", command)
		return 2
	}
	path, err := configPathOrDefault(sf.configFile)
	if err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		return 2
	}
	cfg, err := config.Load(path)
	if err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		return 2
	}
	password, err := cfg.Password(sf.passwordStdin, stdin)
	if err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		return 2
	}
	opts := syncer.Options{
		Password: password, DryRun: sf.dryRun || command == "status", Mode: sf.mode,
		PropagateDeletes: cfg.PropagateDeletes, ConflictPolicy: sf.conflict,
		Concurrency: sf.concurrency, StateDir: sf.stateDir, Excludes: cfg.Exclude,
	}
	if sf.deleteOpt.set {
		opts.PropagateDeletes = sf.deleteOpt.value
	}
	switch command {
	case "push":
		opts.Mode = syncer.ModePush
	case "pull":
		opts.Mode = syncer.ModePull
	case "status":
		opts.Mode = syncer.ModeTwoWay
		opts.DryRun = true
	}
	if opts.ConflictPolicy == "" {
		opts.ConflictPolicy = cfg.ConflictPolicy
	}
	var bundleResult *bundle.Result
	syncCfg := cfg
	if cfg.ArchiveMode {
		if opts.Mode == syncer.ModePull {
			fmt.Fprintln(stderr, "当前配置启用了 archive_mode（压缩后上传）；pull 不适用。请使用 sync/push 上传压缩包，或下载 ZIP 后手动解压。")
			return 2
		}
		// Archive mode is one-way upload of a deterministic bundle. The stable
		// staging directory doubles as the local copy of the latest archive.
		opts.Mode = syncer.ModePush
		stateDir := sf.stateDir
		if stateDir == "" {
			stateDir, err = config.DefaultStateDir()
			if err != nil {
				fmt.Fprintln(stderr, "错误:", err)
				return 2
			}
		}
		absState, err := filepath.Abs(stateDir)
		if err != nil {
			fmt.Fprintln(stderr, "错误:", err)
			return 2
		}
		stageDir := filepath.Join(absState, "archive-stage")
		if err := os.RemoveAll(stageDir); err != nil {
			fmt.Fprintln(stderr, "清理旧打包暂存目录失败:", err)
			return 2
		}
		archivePath := filepath.Join(stageDir, cfg.ArchiveName)
		bundleResult, err = bundle.Pack(cfg.LocalDir, archivePath, bundle.Options{Excludes: cfg.Exclude})
		if err != nil {
			fmt.Fprintln(stderr, "压缩模组失败:", err)
			return 2
		}
		if err := bundle.WriteSidecar(archivePath, cfg.ArchiveName, bundleResult.SHA256); err != nil {
			fmt.Fprintln(stderr, "写入校验文件失败:", err)
			return 2
		}
		copyCfg := *cfg
		copyCfg.LocalDir = stageDir
		copyCfg.Exclude = nil
		syncCfg = &copyCfg
		opts.Excludes = nil
	}
	report, runErr := syncer.Run(ctx, syncCfg, opts)
	if sf.json {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if report != nil {
			if bundleResult != nil {
				_ = enc.Encode(struct {
					Bundle *bundle.Result `json:"bundle"`
					Report *syncer.Report `json:"report"`
				}{bundleResult, report})
			} else {
				_ = enc.Encode(report)
			}
		}
	} else {
		if bundleResult != nil {
			printBundleResult(stdout, bundleResult, opts.DryRun)
		}
		if report != nil {
			printReport(stdout, report, sf.verbose)
		}
	}
	if runErr != nil {
		fmt.Fprintln(stderr, "错误:", runErr)
		if report == nil {
			if dav.IsAuth(runErr) || strings.Contains(strings.ToLower(runErr.Error()), "webdav") {
				return 3
			}
			return 3
		}
		if report.Errors > 0 {
			return 1
		}
		return 3
	}
	if report != nil && report.Conflicts > 0 {
		return 1
	}
	return 0
}

func cmdPack(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pack", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法: modsync pack [--config 文件] [--output 文件.zip] [--json]")
		fmt.Fprintln(stderr, "只生成压缩模组包及同名 .sha256，不连接 WebDAV，也不需要密码。")
		fs.PrintDefaults()
	}
	configFile := fs.String("config", "", "配置文件路径（读取 local_dir 与 exclude）")
	output := fs.String("output", "", "输出 ZIP 路径；默认当前目录下的 archive_name（balatro-mods.zip）")
	asJSON := fs.Bool("json", false, "输出 JSON 打包结果")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "pack 不接受位置参数。")
		return 2
	}
	path, err := configPathOrDefault(*configFile)
	if err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		return 2
	}
	cfg, err := config.Load(path)
	if err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		return 2
	}
	out := *output
	if out == "" {
		out = cfg.ArchiveName
	}
	absOut, err := filepath.Abs(out)
	if err != nil {
		fmt.Fprintln(stderr, "错误:", err)
		return 2
	}
	result, err := bundle.Pack(cfg.LocalDir, absOut, bundle.Options{Excludes: cfg.Exclude})
	if err != nil {
		fmt.Fprintln(stderr, "打包失败:", err)
		return 1
	}
	if err := bundle.WriteSidecar(absOut, result.Name, result.SHA256); err != nil {
		fmt.Fprintln(stderr, "写入校验文件失败:", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(result)
	} else {
		printBundleResult(stdout, result, false)
		fmt.Fprintln(stdout, "校验文件：", absOut+".sha256")
	}
	return 0
}

func printBundleResult(w io.Writer, r *bundle.Result, dryRun bool) {
	if dryRun {
		fmt.Fprintln(w, "本地压缩包（只读预演用的本地缓存）：", r.Path)
	} else {
		fmt.Fprintln(w, "压缩后的模组包：", r.Path)
	}
	fmt.Fprintf(w, "打包结果：%d 个模组文件，%.2f MiB → 单个 ZIP %.2f MiB（%.1f%%），SHA-256 %s\n",
		r.Files, float64(r.Bytes)/1048576, float64(r.Size)/1048576, float64(r.Size)/float64(r.Bytes)*100, r.SHA256)
	for _, m := range r.Mods {
		fmt.Fprintf(w, "  - %s：%d 个文件，%.2f MiB\n", m.Folder, m.Files, float64(m.Bytes)/1048576)
	}
	for _, warning := range r.Warnings {
		fmt.Fprintln(w, "  提示：", warning)
	}
}

func actionVerb(a syncer.Action) string {
	var verb string
	switch a.Type {
	case "upload":
		verb = "上传"
	case "download":
		verb = "下载"
	case "delete-remote":
		verb = "删除远端"
	case "delete-local":
		verb = "删除本地"
	case "conflict":
		verb = "冲突"
	default:
		verb = a.Type
	}
	if a.Status == "plan" {
		return "计划" + verb
	}
	if a.Status == "conflict" {
		return "保留两侧·冲突"
	}
	if a.Status == "error" {
		return verb + "失败"
	}
	return verb
}

func printReport(w io.Writer, r *syncer.Report, verbose bool) {
	modeLabel := map[string]string{"two-way": "双向同步", "push": "单向推送（本地 → 远端）", "pull": "单向拉取（远端 → 本地）"}[r.Mode]
	if r.Mode == "" {
		modeLabel = r.Mode
	}
	if r.DryRun {
		fmt.Fprintf(w, "只读预演 / 计划（不会写入任何一侧） | %s\n", modeLabel)
	} else {
		fmt.Fprintf(w, "执行结果 | %s\n", modeLabel)
	}
	fmt.Fprintf(w, "扫描：本地 %d 个文件，远端 %d 个文件\n", r.LocalFiles, r.RemoteFiles)
	if r.DryRun {
		fmt.Fprintf(w, "计划：上传 %d，下载 %d，删除远端 %d，删除本地 %d，冲突 %d\n", r.Uploaded, r.Downloaded, r.DeletedRemote, r.DeletedLocal, r.Conflicts)
	} else {
		fmt.Fprintf(w, "完成：上传 %d，下载 %d，删除远端 %d，删除本地 %d；冲突 %d，备份 %d，错误 %d\n", r.Uploaded, r.Downloaded, r.DeletedRemote, r.DeletedLocal, r.Conflicts, r.Backups, r.Errors)
	}
	fmt.Fprintf(w, "数据量：上行 %.2f MiB，下行 %.2f MiB\n", float64(r.BytesUploaded)/1048576, float64(r.BytesDownloaded)/1048576)
	if len(r.Warnings) > 0 {
		fmt.Fprintln(w, "提示：")
		for _, warning := range r.Warnings {
			fmt.Fprintln(w, "  -", warning)
		}
	}
	if r.HistoryDir != "" {
		fmt.Fprintln(w, "被覆盖或传播删除的旧版本备份：", r.HistoryDir)
	}
	if len(r.Actions) > 0 && (verbose || r.Conflicts > 0 || r.Errors > 0) {
		fmt.Fprintln(w, "操作明细：")
		for _, a := range r.Actions {
			if !verbose && a.Status != "conflict" && a.Status != "error" {
				continue
			}
			detail := ""
			if a.Detail != "" {
				detail = " — " + a.Detail
			}
			fmt.Fprintf(w, "  [%s] %s%s\n", actionVerb(a), a.Path, detail)
		}
	}
	if r.Conflicts > 0 {
		fmt.Fprintln(w, "有冲突未处理：默认不会覆盖任一版本。可手动合并后重试，或用 --conflict local / remote / newer 做显式选择。")
		if r.DryRun && r.Conflicts > 0 {
			fmt.Fprintln(w, "注意：冲突计数也在计划结果中；实际同步仍会保留双方并返回退出码 1。")
		}
	}
}
