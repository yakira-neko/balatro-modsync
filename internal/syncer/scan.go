package syncer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type LocalFile struct {
	Hash    string
	Size    int64
	ModTime time.Time
}

func hashFile(file string) (string, int64, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func normalizeRel(rel string) string {
	return strings.Trim(strings.ReplaceAll(rel, "\\", "/"), "/")
}

// ShouldExclude protects non-mod runtime data and common editor/OS litter.
// Only the top-level "lovely" directory is excluded: a mod may legitimately
// contain its own nested "lovely" patch directory.
func ShouldExclude(rel string, isDir bool, extra []string) bool {
	rel = normalizeRel(rel)
	if rel == "" {
		return false
	}
	if rel == "lovely" && isDir {
		return true
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		switch part {
		case ".git", ".svn", ".hg", "__pycache__":
			return true
		}
	}
	base := parts[len(parts)-1]
	for _, name := range []string{".DS_Store", "Thumbs.db", "desktop.ini"} {
		if strings.EqualFold(base, name) {
			return true
		}
	}
	lower := strings.ToLower(base)
	for _, suffix := range []string{".tmp", ".part", ".swp"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	if strings.HasSuffix(base, "~") {
		return true
	}
	for _, pattern := range extra {
		pattern = strings.TrimSpace(strings.ReplaceAll(pattern, "\\", "/"))
		pattern = strings.TrimPrefix(pattern, "./")
		if pattern == "" {
			continue
		}
		if strings.HasSuffix(pattern, "/") {
			if strings.HasPrefix(rel+"/", pattern) {
				return true
			}
			continue
		}
		if ok, _ := path.Match(pattern, rel); ok {
			return true
		}
		if !strings.Contains(pattern, "/") {
			if ok, _ := path.Match(pattern, base); ok {
				return true
			}
		}
	}
	return false
}

// ScanLocal hashes every regular, non-excluded file below root. Symlinks and
// special files are skipped and reported as warnings; they are never followed.
func ScanLocal(root string, excludes []string) (map[string]LocalFile, []string, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, nil, fmt.Errorf("无法读取本地模组目录 %s: %w", root, err)
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("本地模组路径不是目录: %s", root)
	}
	files := map[string]LocalFile{}
	var warnings []string
	err = filepath.WalkDir(root, func(full string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if full == root {
			return nil
		}
		relOS, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		rel := normalizeRel(relOS)
		if d.Type()&os.ModeSymlink != 0 {
			warnings = append(warnings, "跳过符号链接: "+rel)
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if ShouldExclude(rel, true, excludes) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			warnings = append(warnings, "跳过非普通文件: "+rel)
			return nil
		}
		if ShouldExclude(rel, false, excludes) {
			return nil
		}
		hash, size, err := hashFile(full)
		if err != nil {
			return fmt.Errorf("计算本地文件 %s: %w", rel, err)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files[rel] = LocalFile{Hash: hash, Size: size, ModTime: info.ModTime()}
		return nil
	})
	if err != nil {
		return nil, warnings, err
	}
	sort.Strings(warnings)
	return files, warnings, nil
}
