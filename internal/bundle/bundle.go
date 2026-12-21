// Package bundle creates a deterministic, restore-ready ZIP of the Mods tree.
// It is intentionally independent of WebDAV: callers may upload the archive,
// keep it as a backup, or inspect it before any network operation.
package bundle

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"balatro-modsync/internal/syncer"
)

const Format = "balatro-modsync-bundle/v1"

type ModInfo struct {
	Folder     string `json:"folder"`
	Files      int    `json:"files"`
	Bytes      int64  `json:"bytes"`
	TreeSHA256 string `json:"tree_sha256"`
}

type Manifest struct {
	Format    string    `json:"format"`
	Name      string    `json:"name"`
	Root      string    `json:"archive_root"`
	ContentID string    `json:"content_id"`
	Mods      []ModInfo `json:"mods"`
	Totals    struct {
		Files int   `json:"files"`
		Bytes int64 `json:"bytes"`
	} `json:"totals"`
}

type Result struct {
	Path     string    `json:"path"`
	Name     string    `json:"name"`
	Size     int64     `json:"zip_bytes"`
	SHA256   string    `json:"sha256"`
	Files    int       `json:"source_files"`
	Bytes    int64     `json:"source_bytes"`
	Mods     []ModInfo `json:"mods"`
	Warnings []string  `json:"warnings,omitempty"`
}

type Options struct {
	Excludes []string
}

type sourceFile struct {
	rel string
	abs string
	loc syncer.LocalFile
}

func fixedTime() time.Time { return time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC) }

func archiveHeader(name string, mode os.FileMode) *zip.FileHeader {
	h := &zip.FileHeader{Name: name, Method: zip.Deflate}
	h.Modified = fixedTime()
	h.SetMode(mode)
	return h
}

func writeEntry(zw *zip.Writer, name string, mode os.FileMode, data []byte) error {
	w, err := zw.CreateHeader(archiveHeader(name, mode))
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func restoreReadme(mods []ModInfo) string {
	var b strings.Builder
	b.WriteString("Balatro Mods Bundle - 恢复说明 / Restore\r\n\r\n")
	b.WriteString("1. 退出游戏。\r\n")
	b.WriteString("2. Windows: 把压缩包中的 Mods 文件夹解压到 %APPDATA%\\Balatro，合并到已有 Mods。\r\n")
	b.WriteString("   Linux: 把 Mods 的内容解压到 Lovely 使用的 Mods 目录（原生通常为 ~/.local/share/love/Mods）。\r\n")
	b.WriteString("3. 确认路径形如 Mods/smods/manifest.json；不要多嵌套一层。\r\n")
	b.WriteString("4. 本包只含模组，不含玩家存档、密码、Lovely 注入器或顶层 Mods/lovely 的运行时日志。\r\n\r\n")
	b.WriteString("Included top-level mod directories:\r\n")
	for _, m := range mods {
		fmt.Fprintf(&b, "- %s (%d files, %d bytes)\r\n", m.Folder, m.Files, m.Bytes)
	}
	return b.String()
}

// Pack builds the archive outside the local Mods tree, verifies every ZIP
// entry, and returns its SHA-256. All entry timestamps and ordering are fixed,
// so unchanged inputs produce byte-identical archives.
func Pack(localRoot, outPath string, opts Options) (*Result, error) {
	absLocal, err := filepath.Abs(localRoot)
	if err != nil {
		return nil, err
	}
	absOut, err := filepath.Abs(outPath)
	if err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(absLocal, absOut); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel) {
		return nil, errors.New("输出 ZIP 不能放在被同步的 Mods 目录内，否则会被下一次打包当成模组文件")
	}
	scan, warnings, err := syncer.ScanLocal(absLocal, opts.Excludes)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(scan))
	for rel := range scan {
		keys = append(keys, rel)
	}
	sort.Strings(keys)
	files := make([]sourceFile, 0, len(keys))
	totalBytes := int64(0)
	fileCounts := map[string]int{}
	fileBytes := map[string]int64{}
	treeInputs := map[string][]byte{}
	contentInput := make([]byte, 0, len(keys)*100)
	for _, rel := range keys {
		loc := scan[rel]
		abs := filepath.Join(absLocal, filepath.FromSlash(rel))
		files = append(files, sourceFile{rel: rel, abs: abs, loc: loc})
		totalBytes += loc.Size
		folder := "(Mods root files)"
		if i := strings.IndexByte(rel, '/'); i > 0 {
			folder = rel[:i]
		}
		fileCounts[folder]++
		fileBytes[folder] += loc.Size
		treeInputs[folder] = append(treeInputs[folder], []byte(rel+"\x00"+loc.Hash+"\n")...)
		contentInput = append(contentInput, []byte(rel+"\x00"+loc.Hash+"\n")...)
	}
	folderNames := make([]string, 0, len(fileCounts))
	for folder := range fileCounts {
		folderNames = append(folderNames, folder)
	}
	sort.Strings(folderNames)
	manifest := Manifest{Format: Format, Name: "Balatro Mods Bundle", Root: "Mods/"}
	for _, folder := range folderNames {
		treeSum := sha256.Sum256(treeInputs[folder])
		m := ModInfo{Folder: folder, Files: fileCounts[folder], Bytes: fileBytes[folder], TreeSHA256: hex.EncodeToString(treeSum[:])}
		manifest.Mods = append(manifest.Mods, m)
	}
	manifest.Totals.Files = len(files)
	manifest.Totals.Bytes = totalBytes
	contentSum := sha256.Sum256(contentInput)
	manifest.ContentID = hex.EncodeToString(contentSum[:])
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	manifestData = append(manifestData, '\n')

	if err := os.MkdirAll(filepath.Dir(absOut), 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(absOut), ".bundle-*.tmp")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	zw := zip.NewWriter(tmp)
	if err := writeEntry(zw, "README-恢复说明.txt", 0o644, []byte(restoreReadme(manifest.Mods))); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := writeEntry(zw, "installed-manifest.json", 0o644, manifestData); err != nil {
		tmp.Close()
		return nil, err
	}
	for _, sf := range files {
		data, err := os.ReadFile(sf.abs)
		if err != nil {
			tmp.Close()
			return nil, fmt.Errorf("读取 %s: %w", sf.rel, err)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != sf.loc.Hash {
			tmp.Close()
			return nil, fmt.Errorf("本地模组文件在打包期间发生变化：%s；请退出游戏并重试", sf.rel)
		}
		w, err := zw.CreateHeader(archiveHeader("Mods/"+sf.rel, 0o644))
		if err != nil {
			tmp.Close()
			return nil, err
		}
		if _, err := w.Write(data); err != nil {
			tmp.Close()
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if runtime.GOOS == "windows" {
		_ = os.Remove(absOut)
	}
	if err := os.Rename(tmpName, absOut); err != nil {
		return nil, err
	}
	hash, size, err := fileSHA(absOut)
	if err != nil {
		return nil, err
	}
	if err := verifyZip(absOut, len(files), totalBytes); err != nil {
		return nil, err
	}
	return &Result{Path: absOut, Name: filepath.Base(absOut), Size: size, SHA256: hash, Files: len(files), Bytes: totalBytes, Mods: manifest.Mods, Warnings: warnings}, nil
}

func fileSHA(file string) (string, int64, error) {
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

func verifyZip(file string, wantFiles int, wantBytes int64) error {
	zr, err := zip.OpenReader(file)
	if err != nil {
		return err
	}
	defer zr.Close()
	files := 0
	var bytes int64
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(io.Discard, rc)
		closeErr := rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if strings.HasPrefix(f.Name, "Mods/") && !strings.HasSuffix(f.Name, "/") {
			files++
			bytes += int64(f.UncompressedSize64)
		}
	}
	if files != wantFiles || bytes != wantBytes {
		return fmt.Errorf("ZIP 自检失败：实际 %d 文件/%d 字节，期望 %d/%d", files, bytes, wantFiles, wantBytes)
	}
	return nil
}

func WriteSidecar(outPath, archiveName, sha string) error {
	sidecar := outPath + ".sha256"
	tmp, err := os.CreateTemp(filepath.Dir(outPath), ".sidecar-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := fmt.Fprintf(tmp, "%s  %s\n", sha, archiveName); err != nil {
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
		_ = os.Remove(sidecar)
	}
	return os.Rename(name, sidecar)
}
