package updater

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// verifyStampName 记录最近一次校验通过时各模块的云端哈希与本地文件指纹。
// 它放在资源目录内，随资源一起被用户看到的概率很低，写失败也不影响功能。
const verifyStampName = ".verify.json"

// verifyStamp 按模块分别记录，词条与字体互不牵连：
// 词条几乎每周都更新而字体很少变，一次词条更新不该让字体重新校验，
// 字体缺文件也不该把词条再下一遍。
type verifyStamp struct {
	CSV  bundleStamp `json:"csv"`
	Font fontStamp   `json:"font"`
}

// bundleStamp 记录资源包自身：校验通过时云端清单里的包哈希与本地包文件指纹。
type bundleStamp struct {
	Hash string    `json:"hash"`
	Zip  fileStamp `json:"zip"`
}

// fontStamp 额外记录解压目录：字体直接从目录写入客户端，目录被动过就不能算就绪。
type fontStamp struct {
	Hash string    `json:"hash"`
	Zip  fileStamp `json:"zip"`
	Dir  treeStamp `json:"dir"`
}

type fileStamp struct {
	Size    int64 `json:"size"`
	ModTime int64 `json:"mtime"`
}

type treeStamp struct {
	Files      int   `json:"files"`
	Size       int64 `json:"size"`
	ModTimeSum int64 `json:"mtimeSum"`
	// EntriesDigest 是「相对路径|大小|mtime」按路径排序后的清单摘要。
	// 单靠文件数/总大小/mtime 之和，删一个文件再补一个同大小同时间的文件就能绕过；
	// 逐文件指纹让增删、互换立刻现形，代价仍只是一次目录遍历。
	EntriesDigest string `json:"entriesDigest"`
}

func readVerifyStamp(resourceDir string) *verifyStamp {
	data, err := os.ReadFile(filepath.Join(resourceDir, verifyStampName))
	if err != nil {
		return nil
	}
	var s verifyStamp
	if err := json.Unmarshal(data, &s); err != nil {
		return nil
	}
	return &s
}

func writeVerifyStamp(resourceDir string, s verifyStamp) {
	data, err := json.Marshal(s)
	if err != nil {
		return
	}
	path := filepath.Join(resourceDir, verifyStampName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
	}
}

func captureBundleStamp(zipPath, hash string) bundleStamp {
	return bundleStamp{Hash: hash, Zip: statFile(zipPath)}
}

func captureFontStamp(resourceDir string, remote *Manifest) fontStamp {
	if remote == nil || remote.Font.SHA256 == "" {
		return fontStamp{}
	}
	s := fontStamp{
		Hash: remote.Font.SHA256,
		Zip:  statFile(filepath.Join(resourceDir, "font.zip")),
	}
	if dirStamp, ok := scanTreeStamp(filepath.Join(resourceDir, "font")); ok {
		s.Dir = dirStamp
	}
	return s
}

func statFile(path string) fileStamp {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return fileStamp{}
	}
	return fileStamp{Size: st.Size(), ModTime: st.ModTime().UnixNano()}
}

func (s fileStamp) matches(path string) bool {
	if s.Size == 0 && s.ModTime == 0 {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir() && s.Size == st.Size() && s.ModTime == st.ModTime().UnixNano()
}

// csvMatches 判断词条快照包是否仍是上次校验通过时的状态。
func (s verifyStamp) csvMatches(resourceDir string, remote *Manifest) bool {
	if remote == nil || s.CSV.Hash == "" || s.CSV.Hash != remote.RawEXD.SHA256 {
		return false
	}
	return s.CSV.Zip.matches(filepath.Join(resourceDir, "rawexd.zip"))
}

// fontMatches 判断字体包与解压目录是否仍是上次校验通过时的状态。
// 云端清单里没有字体包时这一项恒为就绪，不必下载。
func (s verifyStamp) fontMatches(resourceDir string, remote *Manifest) bool {
	if remote == nil || remote.Font.SHA256 == "" {
		return true
	}
	if s.Font.Hash != remote.Font.SHA256 || s.Font.Dir.Files == 0 {
		return false
	}
	if !s.Font.Zip.matches(filepath.Join(resourceDir, "font.zip")) {
		return false
	}
	dirStamp, ok := scanTreeStamp(filepath.Join(resourceDir, "font"))
	return ok && dirStamp == s.Font.Dir
}

// scanTreeStamp 汇总目录下所有文件的数量、总大小、修改时间之和与逐文件指纹；
// 内联修改不改变父目录时间戳，因此只能逐文件取元数据，好在不读文件内容。
func scanTreeStamp(root string) (treeStamp, bool) {
	var s treeStamp
	exists := false
	entries := make([]string, 0, 256)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path == root {
				exists = true
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		s.Files++
		s.Size += info.Size()
		s.ModTimeSum += info.ModTime().UnixNano()
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			rel = path
		}
		entries = append(entries, fmt.Sprintf("%s|%d|%d", rel, info.Size(), info.ModTime().UnixNano()))
		return nil
	})
	if err == nil && len(entries) > 0 {
		sort.Strings(entries)
		sum := sha256.Sum256([]byte(strings.Join(entries, "\n")))
		s.EntriesDigest = hex.EncodeToString(sum[:])
	}
	return s, exists && err == nil
}
