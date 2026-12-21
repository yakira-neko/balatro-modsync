// Package config loads the small, non-secret part of modsync's configuration.
// WebDAV passwords are deliberately never written to config.json or state files.
package config

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	AppName            = "balatro-modsync"
	DefaultPasswordEnv = "MODSYNC_PASSWORD"
)

var ErrPasswordMissing = errors.New("WebDAV 密码未提供")

type Config struct {
	URL               string   `json:"url"`
	Username          string   `json:"username"`
	RemoteDir         string   `json:"remote_dir,omitempty"`
	LocalDir          string   `json:"local_dir,omitempty"`
	PasswordEnv       string   `json:"password_env,omitempty"`
	Concurrency       int      `json:"concurrency,omitempty"`
	TimeoutSeconds    int      `json:"timeout_seconds,omitempty"`
	Retries           int      `json:"retries,omitempty"`
	ConflictPolicy    string   `json:"conflict_policy,omitempty"`
	PropagateDeletes  bool     `json:"propagate_deletes,omitempty"`
	ArchiveMode       bool     `json:"archive_mode,omitempty"`
	ArchiveName       string   `json:"archive_name,omitempty"`
	AllowInsecureHTTP bool     `json:"allow_insecure_http,omitempty"`
	Exclude           []string `json:"exclude,omitempty"`
}

func UserConfigDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("无法定位用户配置目录: %w", err)
	}
	return filepath.Join(dir, AppName), nil
}

func DefaultConfigPath() (string, error) {
	dir, err := UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

func DefaultStateDir() (string, error) {
	dir, err := UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "state"), nil
}

// DefaultLocalDir follows Lovely/Steamodded's documented layout. Native Linux
// builds use ~/.local/share/love/Mods; Proton prefixes use the Windows AppData
// path inside compatdata. An existing candidate wins; otherwise the native
// Linux path (or %APPDATA%\Balatro\Mods on Windows) is returned.
func DefaultLocalDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv("BALATRO_MODS_DIR")); override != "" {
		return override, nil
	}
	switch runtime.GOOS {
	case "windows":
		appdata := os.Getenv("APPDATA")
		if appdata == "" {
			return "", errors.New("APPDATA 为空，请用 --local-dir 指定模组目录")
		}
		return filepath.Join(appdata, "Balatro", "Mods"), nil
	case "linux":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dataHome := os.Getenv("XDG_DATA_HOME")
		if dataHome == "" {
			dataHome = filepath.Join(home, ".local", "share")
		}
		native := filepath.Join(dataHome, "love", "Mods")
		rel := filepath.Join("steamapps", "compatdata", "2379780", "pfx", "drive_c", "users", "steamuser", "AppData", "Roaming", "Balatro", "Mods")
		candidates := []string{
			native,
			filepath.Join(home, ".local", "share", "Steam", rel),
			filepath.Join(home, ".steam", "steam", rel),
			filepath.Join(home, ".var", "app", "com.valvesoftware.Steam", ".local", "share", "Steam", rel),
		}
		for _, candidate := range candidates {
			if info, err := os.Stat(candidate); err == nil && info.IsDir() {
				return candidate, nil
			}
		}
		return native, nil
	default:
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support", "Balatro", "Mods"), nil
	}
}

func Load(file string) (*Config, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("找不到配置文件 %s；请先运行 modsync init", file)
		}
		return nil, fmt.Errorf("读取配置: %w", err)
	}
	cfg := Config{
		PasswordEnv: DefaultPasswordEnv, Concurrency: 4, TimeoutSeconds: 30,
		Retries: 2, ConflictPolicy: "skip",
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("解析配置 %s: %w", file, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("配置 %s 含有多余内容", file)
	}
	if cfg.LocalDir == "" {
		cfg.LocalDir, err = DefaultLocalDir()
		if err != nil {
			return nil, err
		}
	}
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Save writes config atomically with user-only permissions. It refuses to
// serialize a password because Config has no password field by design.
func Save(file string, cfg *Config) error {
	if err := cfg.Normalize(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建配置目录: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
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
		_ = os.Remove(file)
	}
	if err := os.Rename(tmpName, file); err != nil {
		return fmt.Errorf("保存配置: %w", err)
	}
	return nil
}

func (c *Config) Normalize() error {
	c.URL = strings.TrimSpace(c.URL)
	c.Username = strings.TrimSpace(c.Username)
	c.LocalDir = strings.TrimSpace(c.LocalDir)
	c.RemoteDir = strings.Trim(strings.ReplaceAll(strings.TrimSpace(c.RemoteDir), "\\", "/"), "/")
	if c.PasswordEnv == "" {
		c.PasswordEnv = DefaultPasswordEnv
	}
	if c.ConflictPolicy == "" {
		c.ConflictPolicy = "skip"
	}
	if c.ArchiveName == "" {
		c.ArchiveName = "balatro-mods.zip"
	}
	if strings.ContainsAny(c.ArchiveName, `/\`) || !strings.HasSuffix(strings.ToLower(c.ArchiveName), ".zip") || c.ArchiveName == ".zip" {
		return errors.New("archive_name 必须是不含目录的 .zip 文件名，例如 balatro-mods.zip")
	}
	c.ConflictPolicy = strings.ToLower(c.ConflictPolicy)
	switch c.ConflictPolicy {
	case "skip", "local", "remote", "newer":
	default:
		return fmt.Errorf("conflict_policy 必须是 skip、local、remote 或 newer，当前为 %q", c.ConflictPolicy)
	}
	if c.Concurrency < 1 || c.Concurrency > 16 {
		return errors.New("concurrency 必须在 1 到 16 之间")
	}
	if c.TimeoutSeconds < 3 || c.TimeoutSeconds > 600 {
		return errors.New("timeout_seconds 必须在 3 到 600 之间")
	}
	if c.Retries < 0 || c.Retries > 10 {
		return errors.New("retries 必须在 0 到 10 之间")
	}
	if c.URL == "" {
		return errors.New("配置缺少 url")
	}
	if c.Username == "" {
		return errors.New("配置缺少 username（建议填写 WebDAV 用户名或邮箱）")
	}
	if c.LocalDir == "" {
		return errors.New("配置缺少 local_dir，且无法自动检测 Balatro Mods 目录")
	}
	if c.RemoteDir != "" {
		clean := path.Clean(c.RemoteDir)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(c.RemoteDir, "/") {
			return errors.New("remote_dir 必须是远端基础 URL 下的相对目录")
		}
		for _, segment := range strings.Split(c.RemoteDir, "/") {
			if segment == "" || segment == "." || segment == ".." {
				return errors.New("remote_dir 含有空目录或 . / .. 路径段")
			}
		}
		c.RemoteDir = clean
	}
	if _, err := c.BaseURL(); err != nil {
		return err
	}
	return nil
}

func (c *Config) BaseURL() (string, error) {
	u, err := url.Parse(c.URL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("无效的 WebDAV URL %q", c.URL)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", errors.New("WebDAV URL 只支持 http 或 https")
	}
	if u.User != nil {
		return "", errors.New("请把用户名放在 username 字段，不要把账号密码写进 URL")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("WebDAV URL 不能包含查询参数或 # 片段")
	}
	if u.Scheme == "http" && !c.AllowInsecureHTTP && !isLoopback(u.Hostname()) {
		return "", errors.New("非本机的 http 会明文传输密码；请改用 https，或明确设置 allow_insecure_http=true")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if c.RemoteDir != "" {
		u.Path += "/" + c.RemoteDir
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/"
	u.RawPath = ""
	return u.String(), nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// Password resolves an in-memory credential. If passwordStdin is true, the
// first line of stdin is used; otherwise password_env is read. The value is
// never persisted, printed, or included in errors.
func (c *Config) Password(passwordStdin bool, stdin io.Reader) (string, error) {
	if passwordStdin {
		if stdin == nil {
			return "", ErrPasswordMissing
		}
		reader := bufio.NewReader(io.LimitReader(stdin, 64*1024))
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("读取标准输入中的密码: %w", err)
		}
		if line == "" {
			return "", ErrPasswordMissing
		}
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		return line, nil
	}
	name := c.PasswordEnv
	if name == "" {
		name = DefaultPasswordEnv
	}
	if value := os.Getenv(name); value != "" {
		return value, nil
	}
	return "", fmt.Errorf("%w：请设置环境变量 %s，或使用 --password-stdin 从标准输入传入", ErrPasswordMissing, name)
}
