package replace

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/klauspost/compress/flate"

	"github.com/Souma-Sumire/FFXIVChnTextPatch-Souma/patcher/internal/csvx"
)

var zipFlateReaderPool = sync.Pool{
	New: func() any {
		return flate.NewReader(bytes.NewReader(nil))
	},
}

// csvSource 抽象词条读取来源：支持散落 CSV 目录与整包 rawexd.zip。
// zip 模式将压缩包一次性读入内存并按表名建立只读索引，并发读取零系统调用。
type csvSource struct {
	absDir   string
	zipFiles map[string]*zip.File
}

func openCSVSource(path string) (*csvSource, error) {
	st, err := os.Stat(path)
	if err == nil && !st.IsDir() && strings.EqualFold(filepath.Ext(path), ".zip") {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读取词条压缩包失败 (%s): %w", path, err)
		}
		zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			return nil, fmt.Errorf("解析词条压缩包失败 (%s): %w", path, err)
		}
		index := make(map[string]*zip.File, len(zr.File))
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			key := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(f.Name, "\\", "/"), "/"))
			key = strings.TrimPrefix(key, "rawexd/")
			index[key] = f
		}
		return &csvSource{zipFiles: index}, nil
	}

	absDir, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("解析 CSV 目录失败: %w", err)
	}
	return &csvSource{absDir: absDir}, nil
}

func readZipFileBytes(f *zip.File) ([]byte, error) {
	// rawexd.zip 已由更新器整包校验 SHA256，热路径直接 OpenRaw + 池化 klauspost/flate 跳过逐文件 CRC32。
	if (f.Method == zip.Deflate || f.Method == zip.Store) && f.UncompressedSize64 < 64<<20 {
		rawReader, err := f.OpenRaw()
		if err == nil {
			dst := make([]byte, int(f.UncompressedSize64))
			if f.Method == zip.Store {
				if _, err := io.ReadFull(rawReader, dst); err != nil {
					return nil, err
				}
				return dst, nil
			}
			fr := zipFlateReaderPool.Get().(io.ReadCloser)
			defer zipFlateReaderPool.Put(fr)
			if err := fr.(flate.Resetter).Reset(rawReader, nil); err != nil {
				return nil, err
			}
			_, readErr := io.ReadFull(fr, dst)
			_ = fr.Close()
			if readErr != nil {
				return nil, readErr
			}
			return dst, nil
		}
	}

	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil {
		return nil, readErr
	}
	return data, closeErr
}

func (s *csvSource) loadTable(csvRel string) (map[int]int, map[int][]string, error) {
	if s.zipFiles != nil {
		key := strings.ToLower(strings.ReplaceAll(csvRel, "\\", "/")) + ".csv"
		f, ok := s.zipFiles[key]
		if !ok {
			return nil, nil, fmt.Errorf("读取 CSV 失败: %w (%s)", os.ErrNotExist, key)
		}
		data, err := readZipFileBytes(f)
		if err != nil {
			return nil, nil, fmt.Errorf("读取压缩包内 CSV 失败 (%s): %w", f.Name, err)
		}
		rows, err := csvx.ParseStrict(data)
		if err != nil {
			return nil, nil, fmt.Errorf("解析 CSV 失败 (%s): %w", f.Name, err)
		}
		return parseCSVRows(f.Name, rows)
	}

	csvPath, ok := safeJoinUnderAbs(s.absDir, filepath.FromSlash(csvRel)+".csv")
	if !ok {
		return nil, nil, fmt.Errorf("跳过异常路径 %s", csvRel)
	}
	return loadCSV(csvPath)
}
