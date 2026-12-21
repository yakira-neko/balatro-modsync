package syncer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const stateVersion = 1

// BaseEntry describes content known to be identical on both sides after the
// last successful operation. RemoteETag lets later runs avoid re-downloading
// unchanged remote files merely to hash them.
type BaseEntry struct {
	Hash       string `json:"sha256"`
	Size       int64  `json:"size"`
	RemoteETag string `json:"remote_etag,omitempty"`
}

type State struct {
	Version   int                  `json:"version"`
	Remote    string               `json:"remote"`
	LocalDir  string               `json:"local_dir"`
	UpdatedAt time.Time            `json:"updated_at"`
	Entries   map[string]BaseEntry `json:"entries"`
}

func NewState(remote, local string) *State {
	return &State{Version: stateVersion, Remote: remote, LocalDir: local, Entries: map[string]BaseEntry{}}
}

// StateID derives a stable key from the local directory and exact remote URL.
// Changing either one starts a new baseline instead of misreading old state as
// hundreds of remote deletions.
func StateID(localDir, remoteBase string) (string, error) {
	abs, err := filepath.Abs(localDir)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if runtime.GOOS == "windows" {
		abs = strings.ToLower(abs)
	}
	sum := sha256.Sum256([]byte(abs + "\n" + remoteBase))
	return hex.EncodeToString(sum[:])[:20], nil
}

func LoadState(file string) (*State, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取同步状态: %w", err)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("同步状态文件损坏（%s）: %w；请保留该文件并检查，不要直接删除", file, err)
	}
	if st.Version != stateVersion {
		return nil, fmt.Errorf("不支持的同步状态版本 %d", st.Version)
	}
	if st.Entries == nil {
		st.Entries = map[string]BaseEntry{}
	}
	return &st, nil
}

func SaveState(file string, st *State) error {
	st.Version = stateVersion
	st.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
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
		return err
	}
	return nil
}
