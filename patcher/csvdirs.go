package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/longbridgeapp/opencc"

	"github.com/Souma-Sumire/FFXIVChnTextPatch-Souma/patcher/internal/csvx"
	"github.com/Souma-Sumire/FFXIVChnTextPatch-Souma/patcher/internal/text"
	"github.com/Souma-Sumire/FFXIVChnTextPatch-Souma/patcher/internal/updater"
)

// CSVDirLabel 是用户为词条目录自定义的名称与描述，仅用于界面展示。
type CSVDirLabel struct {
	Title string `json:"title"`
	Desc  string `json:"desc"`
}

// CSVConfig 按区服保存自定义词条目录。Selected 为空表示使用资源目录下的内置词条。
type CSVConfig struct {
	Dirs     []string               `json:"dirs"`
	Selected string                 `json:"selected"`
	Labels   map[string]CSVDirLabel `json:"labels,omitempty"`
}

// CSVDirsByRegion 按区服保存词条目录配置，键为区服代码。
type CSVDirsByRegion map[string]CSVConfig

// CSVDirOption 是前端下拉列表中的一项。
type CSVDirOption struct {
	Path      string `json:"path"`
	Valid     bool   `json:"valid"`
	Title     string `json:"title,omitempty"`
	Desc      string `json:"desc,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
	// CanDeleteFiles 表示目录由程序生成（custom-csv），移除时可一并删除文件。
	CanDeleteFiles bool `json:"canDeleteFiles"`
}

// CSVContext 是当前区服可用的词条目录与对应的表清单。
type CSVContext struct {
	Dirs              []CSVDirOption `json:"dirs"`
	Selected          string         `json:"selected"`
	Custom            bool           `json:"custom"`
	DefaultDir        string            `json:"defaultDir"`
	TableList         []TableEntry      `json:"tableList"`
	Folders           map[string]string `json:"folders,omitempty"`
	ResourceReady     bool              `json:"resourceReady"`
	ResourceUpdatedAt string         `json:"resourceUpdatedAt,omitempty"`
	// ResourceHash 是内置词条包（rawexd.zip）的 SHA256，用于标识副本基于哪份快照。
	ResourceHash string `json:"resourceHash,omitempty"`
}

// errCSVDirInvalid 表示目录里没有与内置 tables.json 对得上的词条 CSV。
var errCSVDirInvalid = errors.New("所选目录中没有可识别的词条 CSV（文件名需与内置词条一致）")

// normalizeCSVConfig 去空白、去重（Windows 下大小写不敏感），并保证 Selected 属于 Dirs。
func normalizeCSVConfig(conf CSVConfig) CSVConfig {
	out := CSVConfig{Dirs: make([]string, 0, len(conf.Dirs))}
	seen := make(map[string]bool, len(conf.Dirs))
	for _, dir := range conf.Dirs {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			continue
		}
		cleaned := filepath.Clean(trimmed)
		key := strings.ToLower(cleaned)
		if seen[key] {
			continue
		}
		seen[key] = true
		out.Dirs = append(out.Dirs, cleaned)
	}
	if selected := strings.TrimSpace(conf.Selected); selected != "" {
		key := strings.ToLower(filepath.Clean(selected))
		for _, dir := range out.Dirs {
			if strings.ToLower(dir) == key {
				out.Selected = dir
				break
			}
		}
	}
	if len(conf.Labels) > 0 {
		byKey := make(map[string]string, len(out.Dirs))
		for _, dir := range out.Dirs {
			byKey[strings.ToLower(dir)] = dir
		}
		for path, label := range conf.Labels {
			trimmed := strings.TrimSpace(path)
			if trimmed == "" {
				continue
			}
			actual, ok := byKey[strings.ToLower(filepath.Clean(trimmed))]
			if !ok {
				continue
			}
			title := strings.TrimSpace(label.Title)
			desc := strings.TrimSpace(label.Desc)
			if title == "" && desc == "" {
				continue
			}
			if out.Labels == nil {
				out.Labels = make(map[string]CSVDirLabel, len(conf.Labels))
			}
			out.Labels[actual] = CSVDirLabel{Title: title, Desc: desc}
		}
	}
	return out
}

// knownTableKeys 返回 tables.json 收录的全部表键。
func knownTableKeys(doc TablesDoc) map[string]bool {
	known := make(map[string]bool, len(doc.Files)+len(doc.Tables))
	for _, key := range doc.Files {
		known[key] = true
	}
	for key := range doc.Tables {
		known[key] = true
	}
	return known
}

// scanCSVKeys 收集目录或 rawexd.zip 内全部 CSV 的相对路径键，与 tables.json 的 files 键同构。
func scanCSVKeys(dir string) ([]string, error) {
	if st, err := os.Stat(dir); err == nil && !st.IsDir() && strings.EqualFold(filepath.Ext(dir), ".zip") {
		zr, err := zip.OpenReader(dir)
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		keys := make([]string, 0, len(zr.File))
		for _, f := range zr.File {
			if f.FileInfo().IsDir() || !strings.HasSuffix(strings.ToLower(f.Name), ".csv") {
				continue
			}
			slashed := strings.TrimPrefix(strings.ReplaceAll(f.Name, "\\", "/"), "/")
			if len(slashed) >= len("rawexd/") && strings.EqualFold(slashed[:len("rawexd/")], "rawexd/") {
				slashed = slashed[len("rawexd/"):]
			}
			keys = append(keys, slashed[:len(slashed)-len(filepath.Ext(slashed))])
		}
		sort.Strings(keys)
		return keys, nil
	}

	keys := make([]string, 0, 256)
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".csv") {
			return nil
		}
		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			return nil
		}
		slashed := filepath.ToSlash(rel)
		keys = append(keys, slashed[:len(slashed)-len(filepath.Ext(slashed))])
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(keys)
	return keys, nil
}

// validCSVKeys 只保留 tables.json 收录的表键。
func validCSVKeys(dir string, known map[string]bool) ([]string, error) {
	keys, err := scanCSVKeys(dir)
	if err != nil {
		return nil, err
	}
	out := keys[:0]
	for _, key := range keys {
		if known[key] {
			out = append(out, key)
		}
	}
	return out, nil
}

func csvDirHasTables(dir string, known map[string]bool) bool {
	keys, err := validCSVKeys(dir, known)
	return err == nil && len(keys) > 0
}

// missingCopyCount 统计副本相对内置词条还缺多少份 CSV。旧版本直接往正式目录里复制，
// 中途被强杀会留下半成品；这里只用于提示，不自动删除或重建，以免覆盖用户已有的修改。
func missingCopyCount(dstDir, srcDir string, known map[string]bool) int {
	srcKeys, err := validCSVKeys(srcDir, known)
	if err != nil {
		return 0
	}
	dstKeys, err := validCSVKeys(dstDir, known)
	if err != nil {
		return 0
	}
	have := make(map[string]struct{}, len(dstKeys))
	for _, key := range dstKeys {
		have[key] = struct{}{}
	}
	missing := 0
	for _, key := range srcKeys {
		if _, ok := have[key]; !ok {
			missing++
		}
	}
	return missing
}

// csvDirUpdatedAt 返回目录内最新的文件修改时间，展示在词条列表的名字后面。
func csvDirUpdatedAt(dir string) string {
	var latest time.Time
	_ = filepath.WalkDir(dir, func(_ string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return nil
		}
		if mt := info.ModTime(); mt.After(latest) {
			latest = mt
		}
		return nil
	})
	return formatUpdatedAt(latest)
}

// copyCSVTree 并发复制词条目录。7114 个小文件的逐个创建是主要开销（读取几乎都能命中
// 系统缓存），实测整文件读写 + 8 并发约 2.7 秒，流式 io.CopyBuffer 约 3.7 秒；
// 从 rawexd.zip 解压同样要创建 7114 个文件，没有更快，还多一次解压与时间戳修复。
// transform 非空时在落盘前改写文件内容（简繁转换副本用）。
func copyCSVTree(src, dst string, transform func([]byte) ([]byte, error), onProgress func(done, total int)) error {
	type entry struct {
		rel string
		dir bool
	}
	entries := make([]entry, 0, 8192)
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(src, path)
		if relErr != nil {
			return relErr
		}
		if rel == "." {
			return nil
		}
		entries = append(entries, entry{rel: rel, dir: d.IsDir()})
		return nil
	})
	if err != nil {
		return err
	}
	for _, it := range entries {
		if it.dir {
			if err := os.MkdirAll(filepath.Join(dst, it.rel), 0o755); err != nil {
				return err
			}
		}
	}

	files := make([]string, 0, len(entries))
	for _, it := range entries {
		if !it.dir {
			files = append(files, it.rel)
		}
	}
	total := len(files)
	if total == 0 {
		return nil
	}

	const workers = 8
	jobs := make(chan int, total)
	for i := range files {
		jobs <- i
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		done     atomic.Int64
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				mu.Lock()
				failed := firstErr != nil
				mu.Unlock()
				if failed {
					return
				}
				if err := copyCSVFile(filepath.Join(src, files[idx]), filepath.Join(dst, files[idx]), transform); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
				if onProgress != nil {
					onProgress(int(done.Add(1)), total)
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

// copyCSVFromZip 并发从 rawexd.zip 读取条目并写出为可编辑的散落 CSV 副本。
func copyCSVFromZip(zipPath, dst string, transform func([]byte) ([]byte, error), onProgress func(done, total int)) error {
	raw, err := os.ReadFile(zipPath)
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return err
	}
	type item struct {
		file *zip.File
		rel  string
	}
	items := make([]item, 0, len(zr.File))
	dirs := make(map[string]struct{}, 64)
	absDst, err := filepath.Abs(dst)
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		slashed := strings.TrimPrefix(strings.ReplaceAll(f.Name, "\\", "/"), "/")
		if len(slashed) >= len("rawexd/") && strings.EqualFold(slashed[:len("rawexd/")], "rawexd/") {
			slashed = slashed[len("rawexd/"):]
		}
		if slashed == "" {
			continue
		}
		target := filepath.Join(absDst, filepath.FromSlash(slashed))
		relCheck, relErr := filepath.Rel(absDst, target)
		if relErr != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("压缩包条目路径越界: %s", f.Name)
		}
		items = append(items, item{file: f, rel: filepath.FromSlash(slashed)})
		if dir := filepath.Dir(target); dir != absDst {
			dirs[dir] = struct{}{}
		}
	}
	for d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	total := len(items)
	if total == 0 {
		return nil
	}

	const workers = 8
	jobs := make(chan int, total)
	for i := range items {
		jobs <- i
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		done     atomic.Int64
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				mu.Lock()
				failed := firstErr != nil
				mu.Unlock()
				if failed {
					return
				}
				it := items[idx]
				rc, openErr := it.file.Open()
				if openErr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = openErr
					}
					mu.Unlock()
					return
				}
				data, readErr := io.ReadAll(rc)
				_ = rc.Close()
				if readErr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = readErr
					}
					mu.Unlock()
					return
				}
				if transform != nil {
					var convErr error
					data, convErr = transform(data)
					if convErr != nil {
						mu.Lock()
						if firstErr == nil {
							firstErr = convErr
						}
						mu.Unlock()
						return
					}
				}
				if writeErr := os.WriteFile(filepath.Join(absDst, it.rel), data, 0o644); writeErr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = writeErr
					}
					mu.Unlock()
					return
				}
				if onProgress != nil {
					onProgress(int(done.Add(1)), total)
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

// copyCSVFile 一次读完再落盘：CSV 平均只有 11KB，比读写循环少两次系统调用。
func copyCSVFile(src, dst string, transform func([]byte) ([]byte, error)) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if transform != nil {
		data, err = transform(data)
		if err != nil {
			return err
		}
	}
	return os.WriteFile(dst, data, 0o644)
}

// s2twConverter 复用同一份 OpenCC 台湾正体字典。Convert 只读字典，可并发调用。
var (
	s2twOnce sync.Once
	s2twConv *opencc.OpenCC
	s2twErr  error
)

// convertCSVS2TW 按简繁转换规则改写整份 CSV，<hex:...> 占位保持不变。
func convertCSVS2TW(data []byte) ([]byte, error) {
	s2twOnce.Do(func() { s2twConv, s2twErr = opencc.New("s2tw") })
	if s2twErr != nil {
		return nil, fmt.Errorf("简繁转换不可用: %w", s2twErr)
	}
	var convErr error
	out := text.TransformPlain(string(data), func(plain string) string {
		if plain == "" || isASCII(plain) {
			return plain
		}
		converted, err := s2twConv.Convert(plain)
		if err != nil {
			convErr = err
			return plain
		}
		return converted
	})
	if convErr != nil {
		return nil, convErr
	}
	return []byte(out), nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// resourceUpdatedAt 返回内置词条快照的生成时间。
func resourceUpdatedAt(resourceDir string) string {
	mf, err := updater.ReadLocalManifest(resourceDir)
	if err != nil || mf == nil {
		return ""
	}
	t, parseErr := time.Parse(time.RFC3339, mf.GeneratedAt)
	if parseErr != nil {
		return ""
	}
	return formatUpdatedAt(t)
}

// resourceHash 返回内置词条包（rawexd.zip）的 SHA256；清单缺失时退回根哈希。
func resourceHash(resourceDir string) string {
	mf, err := updater.ReadLocalManifest(resourceDir)
	if err != nil || mf == nil {
		return ""
	}
	if mf.RawEXD.SHA256 != "" {
		return mf.RawEXD.SHA256
	}
	return mf.RootHash
}

func formatUpdatedAt(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format("2006-01-02 15:04")
}

// csvContext 依据配置生成前端的目录列表与表清单。
func (a *App) csvContext(cfg AppConfig, doc TablesDoc, regionKey string) CSVContext {
	known := knownTableKeys(doc)
	conf := normalizeCSVConfig(cfg.CSVDirs[regionKey])
	resourceDir := a.resourceDir()
	ctx := CSVContext{
		Dirs:          make([]CSVDirOption, 0, len(conf.Dirs)),
		DefaultDir:    filepath.Join(resourceDir, "rawexd"),
		Folders:       doc.Folders,
		ResourceReady: updater.HasLocalResource(resourceDir),
	}
	if ctx.ResourceReady {
		if a.updater.LocalOnly {
			// 本地开发构建没有云端清单：直接取工作区 CSV 的最新修改时间。
			ctx.ResourceUpdatedAt = csvDirUpdatedAt(filepath.Join(resourceDir, "rawexd"))
		} else {
			ctx.ResourceUpdatedAt = resourceUpdatedAt(resourceDir)
			ctx.ResourceHash = resourceHash(resourceDir)
		}
	}
	for _, dir := range conf.Dirs {
		label := conf.Labels[dir]
		ctx.Dirs = append(ctx.Dirs, CSVDirOption{
			Path:           dir,
			Valid:          csvDirHasTables(dir, known),
			Title:          label.Title,
			Desc:           label.Desc,
			UpdatedAt:      csvDirUpdatedAt(dir),
			CanDeleteFiles: sameDirPath(dir, customCSVDir(resourceDir)),
		})
	}
	ctx.Selected = conf.Selected
	if ctx.Selected == "" {
		ctx.TableList = buildTableList(doc)
		return ctx
	}
	ctx.Custom = true
	keys, err := validCSVKeys(ctx.Selected, known)
	if err != nil {
		keys = nil
	}
	ctx.TableList = tableEntries(doc, keys)
	return ctx
}

// csvSelectedDir 返回当前区服选中的自定义目录，空字符串表示内置词条。
func (a *App) csvSelectedDir(resourceDir, regionKey string) string {
	cfg := a.loadConfig(resourceDir)
	return normalizeCSVConfig(cfg.CSVDirs[regionKey]).Selected
}

// builtinCSVSource 返回内置词条的实际读取路径（rawexd.zip 或散落 rawexd 目录）。
// 本地开发构建优先读取工作区 rawexd 目录以便改完即生效；正式版优先直读 rawexd.zip 免解压。
func (a *App) builtinCSVSource(resourceDir string) (string, bool) {
	zipPath := filepath.Join(resourceDir, "rawexd.zip")
	dirPath := filepath.Join(resourceDir, "rawexd")
	hasZip := false
	if st, err := os.Stat(zipPath); err == nil && !st.IsDir() {
		hasZip = true
	}
	hasDir := false
	if st, err := os.Stat(dirPath); err == nil && st.IsDir() {
		hasDir = true
	}
	if a.updater != nil && a.updater.LocalOnly {
		if hasDir {
			return dirPath, false
		}
		if hasZip {
			return zipPath, true
		}
		return dirPath, false
	}
	if hasZip {
		return zipPath, true
	}
	if hasDir {
		return dirPath, false
	}
	return zipPath, true
}

// resolveCSVDir 返回本次汉化使用的词条目录或 zip；custom 为 true 表示用户自选目录。
func (a *App) resolveCSVDir(resourceDir, regionKey string) (string, bool, error) {
	cfg := a.loadConfig(resourceDir)
	conf := normalizeCSVConfig(cfg.CSVDirs[regionKey])
	if conf.Selected == "" {
		src, _ := a.builtinCSVSource(resourceDir)
		return src, false, nil
	}
	doc := a.loadTablesDoc(resourceDir)
	known := knownTableKeys(doc)
	if len(known) == 0 {
		return "", true, errors.New("缺少表清单 tables.json，无法识别自定义词条目录，请先联网同步资源")
	}
	if !csvDirHasTables(conf.Selected, known) {
		return "", true, fmt.Errorf("自定义词条目录不可用：%s（目录不存在或其中没有 CSV），请重新选择或删除后重试", conf.Selected)
	}
	return conf.Selected, true, nil
}

// GetCSVContext 返回指定区服当前的词条目录配置与可选表清单。
func (a *App) GetCSVContext(language string) (CSVContext, error) {
	resourceDir := a.resourceDir()
	cfg := a.loadConfig(resourceDir)
	return a.csvContext(cfg, a.loadTablesDoc(resourceDir), normalizeRegionCode(language)), nil
}

// SetCSVDirectoryMeta 设置词条目录在界面上的名称与描述；两者都为空时恢复默认显示。
func (a *App) SetCSVDirectoryMeta(language, path, title, desc string) (CSVContext, error) {
	resourceDir := a.resourceDir()
	regionKey := normalizeRegionCode(language)
	cfg := a.loadConfig(resourceDir)
	doc := a.loadTablesDoc(resourceDir)
	current := a.csvContext(cfg, doc, regionKey)

	target := strings.TrimSpace(path)
	if target == "" {
		return current, errors.New("未指定词条目录")
	}
	conf := normalizeCSVConfig(cfg.CSVDirs[regionKey])
	matched := ""
	for _, dir := range conf.Dirs {
		if strings.EqualFold(dir, filepath.Clean(target)) {
			matched = dir
			break
		}
	}
	if matched == "" {
		return current, errors.New("该词条目录不在当前区服的列表中")
	}

	title = strings.TrimSpace(title)
	desc = strings.TrimSpace(desc)
	if len([]rune(title)) > 40 {
		title = string([]rune(title)[:40])
	}
	if len([]rune(desc)) > 120 {
		desc = string([]rune(desc)[:120])
	}
	updatedCfg, err := a.updateConfig(resourceDir, func(latest *AppConfig) error {
		latestConf := normalizeCSVConfig(latest.CSVDirs[regionKey])
		latestMatched := ""
		for _, dir := range latestConf.Dirs {
			if strings.EqualFold(dir, filepath.Clean(target)) {
				latestMatched = dir
				break
			}
		}
		if latestMatched == "" {
			return errors.New("该词条目录不在当前区服的列表中")
		}
		if title == "" && desc == "" {
			delete(latestConf.Labels, latestMatched)
		} else {
			if latestConf.Labels == nil {
				latestConf.Labels = make(map[string]CSVDirLabel, 1)
			}
			latestConf.Labels[latestMatched] = CSVDirLabel{Title: title, Desc: desc}
		}
		if latest.CSVDirs == nil {
			latest.CSVDirs = CSVDirsByRegion{}
		}
		latest.CSVDirs[regionKey] = normalizeCSVConfig(latestConf)
		return nil
	})
	if err != nil {
		return current, err
	}
	return a.csvContext(updatedCfg, doc, regionKey), nil
}

// OpenCSVDirectory 在系统文件管理器中打开词条目录；path 为空时打开内置词条目录。
func (a *App) OpenCSVDirectory(language, path string) error {
	resourceDir := a.resourceDir()
	defaultDir := filepath.Join(resourceDir, "rawexd")
	conf := normalizeCSVConfig(a.loadConfig(resourceDir).CSVDirs[normalizeRegionCode(language)])

	target := ""
	if strings.TrimSpace(path) == "" {
		target = defaultDir
	} else {
		cleaned := filepath.Clean(strings.TrimSpace(path))
		for _, dir := range conf.Dirs {
			if strings.EqualFold(dir, cleaned) {
				target = dir
				break
			}
		}
		if target == "" && strings.EqualFold(defaultDir, cleaned) {
			target = defaultDir
		}
	}
	if target == "" {
		return errors.New("只能打开词条目录列表中的目录")
	}
	if st, err := os.Stat(target); err != nil || !st.IsDir() {
		if strings.EqualFold(target, defaultDir) && hasBuiltinCSV(resourceDir) {
			return openInFileManager(resourceDir)
		}
		return fmt.Errorf("目录不存在: %s", target)
	}
	return openInFileManager(target)
}

// openInFileManager 调用系统文件管理器打开目录。
func openInFileManager(dir string) error {
	var cmd *exec.Cmd
	switch goruntime.GOOS {
	case "windows":
		cmd = exec.Command("explorer", dir)
	case "darwin":
		cmd = exec.Command("open", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	// open / explorer / xdg-open 都是短命进程，不回收会一直留到主程序退出。
	go func() { _ = cmd.Wait() }()
	return nil
}

// customCSVDirName 是自动生成的自定义词条目录名，位于 resource 目录内。
const customCSVDirName = "custom-csv"

// csvCopyTmpSuffix 是制作副本时的临时目录后缀：整份复制完成后才改名为正式目录。
const csvCopyTmpSuffix = ".building"

// customCSVDir 返回自动生成的自定义词条目录路径。dataRootFor 只在资源落到系统缓存目录时
// 改写到持久目录，那种情况下用户编辑的 CSV 同样不该留在缓存里。
func customCSVDir(resourceDir string) string {
	if root := dataRootFor(resourceDir); root != filepath.Dir(resourceDir) {
		return filepath.Join(root, customCSVDirName)
	}
	return filepath.Join(resourceDir, customCSVDirName)
}

// CopyBuiltinCSVDirectory 自动生成自定义词条目录（内置词条的一份副本）并切换过去，
// 无需用户选择位置。目录已存在时直接复用，不覆盖用户已修改的内容；
// convert 为 true 时先按内置的简繁转换（OpenCC 台湾正体）改写副本内容。
func (a *App) CopyBuiltinCSVDirectory(language string, convert bool) (CSVContext, error) {
	a.csvCopyMu.Lock()
	defer a.csvCopyMu.Unlock()

	resourceDir := a.resourceDir()
	regionKey := normalizeRegionCode(language)
	cfg := a.loadConfig(resourceDir)
	doc := a.loadTablesDoc(resourceDir)
	current := a.csvContext(cfg, doc, regionKey)

	unlock, lockErr := a.lockResource(a.baseContext())
	if lockErr != nil {
		return current, lockErr
	}
	defer unlock()

	srcPath, srcIsZip := a.builtinCSVSource(resourceDir)
	if st, err := os.Stat(srcPath); err != nil || (srcIsZip && st.IsDir()) || (!srcIsZip && !st.IsDir()) {
		return current, errors.New("内置词条尚未同步，没有可复制的 CSV；请先联网同步一次资源")
	}
	dstDir := customCSVDir(resourceDir)
	if !srcIsZip && (pathWithin(dstDir, srcPath) || pathWithin(srcPath, dstDir)) {
		return current, errors.New("自定义词条目录不能与内置词条目录重叠")
	}
	// 复制到临时目录，全部写完再改名成正式目录：进程被强杀时只会留下 .building，
	// 正式目录要么不存在、要么完整，不会再出现半成品被当成可用副本的情况。
	tmpDir := dstDir + csvCopyTmpSuffix

	entries, err := os.ReadDir(dstDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return current, err
	}
	created := len(entries) == 0
	if !created {
		if convert {
			return current, errors.New("已存在内置词条副本，请先删除旧副本再生成繁体副本")
		}
		a.emitInfo(logTagCSV, "已选用现有词条副本")
		if missing := missingCopyCount(dstDir, srcPath, knownTableKeys(doc)); missing > 0 {
			a.emitWarn(logTagCSV, "词条副本缺少 %d 张数据表文件（缺失的表将保留原文），建议删除后重做", missing)
		}
	} else {
		transform := func(data []byte) ([]byte, error) { return data, nil }
		detail := "制作副本"
		if convert {
			// 提前初始化字典：失败时不必先复制一遍再回滚。
			if _, err := convertCSVS2TW(nil); err != nil {
				return current, err
			}
			transform = convertCSVS2TW
			detail = "简繁转换"
		}
		// 上次被强杀留下的半成品先清掉，否则 rename 会失败，也可能混进新副本。
		if err := os.RemoveAll(tmpDir); err != nil {
			return current, fmt.Errorf("清理上次未完成的副本失败: %w", err)
		}
		if err := os.MkdirAll(tmpDir, 0o755); err != nil {
			return current, fmt.Errorf("创建自定义词条目录失败: %w", err)
		}
		var lastEmitNano atomic.Int64
		onProgress := func(done, total int) {
			if !a.hasUI() {
				return
			}
			now := time.Now().UnixNano()
			prev := lastEmitNano.Load()
			if done != total && now-prev < int64(100*time.Millisecond) {
				return
			}
			if done != total && !lastEmitNano.CompareAndSwap(prev, now) {
				return
			}
			if done == total {
				lastEmitNano.Store(now)
			}
			a.emitEvent("csv-copy-progress", ProgressEvent{
				Stage:  "copy",
				Detail: detail,
				Done:   int64(done),
				Total:  int64(total),
			})
		}
		var copyErr error
		if srcIsZip {
			copyErr = copyCSVFromZip(srcPath, tmpDir, transform, onProgress)
		} else {
			copyErr = copyCSVTree(srcPath, tmpDir, transform, onProgress)
		}
		if copyErr != nil {
			_ = os.RemoveAll(tmpDir)
			return current, fmt.Errorf("复制内置词条失败: %w", copyErr)
		}
		// Windows 的 rename 不能覆盖已存在的目录，上一次失败留下的空目录要先删掉。
		if err := os.Remove(dstDir); err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = os.RemoveAll(tmpDir)
			return current, fmt.Errorf("清理空的自定义词条目录失败: %w", err)
		}
		if err := os.Rename(tmpDir, dstDir); err != nil {
			_ = os.RemoveAll(tmpDir)
			return current, fmt.Errorf("提交自定义词条目录失败: %w", err)
		}
		if convert {
			a.emitOK(logTagCSV, "已生成繁体词条副本")
		} else {
			a.emitOK(logTagCSV, "已生成词条副本")
		}
	}

	updatedCfg, err := a.updateConfig(resourceDir, func(latest *AppConfig) error {
		conf := normalizeCSVConfig(latest.CSVDirs[regionKey])
		conf.Dirs = append(conf.Dirs, dstDir)
		if created {
			if conf.Labels == nil {
				conf.Labels = make(map[string]CSVDirLabel, 1)
			}
			conf.Labels[dstDir] = CSVDirLabel{Desc: copyDescription(resourceDir, convert)}
		}
		conf = normalizeCSVConfig(conf)
		conf.Selected = dstDir
		if latest.CSVDirs == nil {
			latest.CSVDirs = CSVDirsByRegion{}
		}
		latest.CSVDirs[regionKey] = conf
		return nil
	})
	if err != nil {
		return current, err
	}
	a.emitDiag("词条操作：切换词条来源（区服=%s | 目标=%s）", regionKey, dstDir)
	return a.csvContext(updatedCfg, doc, regionKey), nil
}

// copyDescription 记录副本基于哪份内置词条快照，简繁转换副本额外注明。
func copyDescription(resourceDir string, convert bool) string {
	hash := resourceHash(resourceDir)
	desc := "基于内置词条制作"
	if hash != "" {
		short := hash
		if len(short) > 8 {
			short = short[:8]
		}
		desc = "基于内置词条 " + short + " 制作"
	}
	if convert {
		desc += "（已简繁转换）"
	}
	return desc
}

// pathWithin 判断 path 是否位于 base 之内（含相等）。
func pathWithin(path, base string) bool {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

// sameDirPath 判断两个路径是否指向同一目录；Windows 盘符与路径大小写不敏感。
func sameDirPath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// SetCSVSelection 切换当前区服使用的词条目录，空字符串表示回到内置词条。
func (a *App) SetCSVSelection(language, path string) (CSVContext, error) {
	resourceDir := a.resourceDir()
	regionKey := normalizeRegionCode(language)
	cfg := a.loadConfig(resourceDir)
	doc := a.loadTablesDoc(resourceDir)
	current := a.csvContext(cfg, doc, regionKey)

	updatedCfg, err := a.updateConfig(resourceDir, func(latest *AppConfig) error {
		latestConf := normalizeCSVConfig(latest.CSVDirs[regionKey])
		latestConf.Selected = ""
		if strings.TrimSpace(path) != "" {
			target := filepath.Clean(strings.TrimSpace(path))
			matched := ""
			for _, dir := range latestConf.Dirs {
				if strings.EqualFold(dir, target) {
					matched = dir
					break
				}
			}
			if matched == "" {
				return errors.New("该词条目录不在当前区服的列表中")
			}
			if !csvDirHasTables(matched, knownTableKeys(doc)) {
				return errCSVDirInvalid
			}
			latestConf.Selected = matched
		}
		if latest.CSVDirs == nil {
			latest.CSVDirs = CSVDirsByRegion{}
		}
		latest.CSVDirs[regionKey] = latestConf
		return nil
	})
	if err != nil {
		return current, err
	}
	selectedDesc := "内置词条"
	if sel := normalizeCSVConfig(updatedCfg.CSVDirs[regionKey]).Selected; sel != "" {
		selectedDesc = sel
	}
	a.emitDiag("词条操作：切换词条来源（区服=%s | 目标=%s）", regionKey, selectedDesc)
	return a.csvContext(updatedCfg, doc, regionKey), nil
}

// removeCSVDirectoryFiles 删除程序生成的词条副本目录。
// 只接受规范的 custom-csv 路径：用户自选目录、内置词条目录、资源目录本身及其父级一律拒绝，
// 目标为符号链接/联接点时也不删，避免沿着链接删到别处。
func removeCSVDirectoryFiles(resourceDir, target string) error {
	managed := filepath.Clean(customCSVDir(resourceDir))
	if !sameDirPath(managed, target) {
		return errors.New("只能删除程序生成的词条副本目录，该目录的文件不会被删除")
	}
	if filepath.Dir(managed) == managed {
		return errors.New("拒绝删除文件系统根目录")
	}
	if pathWithin(resourceDir, managed) {
		return errors.New("目标目录包含资源目录，已取消删除")
	}
	info, err := os.Lstat(managed)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return errors.New("目标不是目录，已取消删除")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("目标目录是符号链接，已取消删除")
	}
	// 父目录链上的链接（如 macOS 的 /var -> /private/var）会改变整条路径的解析结果，
	// 但删除目标仍是同一个副本目录；只有最后一段解析到别处才拒绝。
	if resolved, resolveErr := filepath.EvalSymlinks(managed); resolveErr == nil {
		parent, parentErr := filepath.EvalSymlinks(filepath.Dir(managed))
		if parentErr == nil && !sameDirPath(resolved, filepath.Join(parent, filepath.Base(managed))) {
			return errors.New("目标目录指向其他位置，已取消删除")
		}
	}
	return os.RemoveAll(managed)
}

// RemoveCSVDirectory 从当前区服的列表中移除目录，被移除项正在使用时回到内置词条。
// deleteFiles 为 true 时一并删除程序生成的目录文件；删除失败则保留列表项，便于重试。
func (a *App) RemoveCSVDirectory(language, path string, deleteFiles bool) (CSVContext, error) {
	resourceDir := a.resourceDir()
	regionKey := normalizeRegionCode(language)
	cfg := a.loadConfig(resourceDir)
	doc := a.loadTablesDoc(resourceDir)
	current := a.csvContext(cfg, doc, regionKey)

	target := filepath.Clean(strings.TrimSpace(path))
	conf := normalizeCSVConfig(cfg.CSVDirs[regionKey])
	matched := ""
	for _, dir := range conf.Dirs {
		if strings.EqualFold(dir, target) {
			matched = dir
			break
		}
	}
	if matched == "" {
		return current, errors.New("该词条目录不在当前区服的列表中")
	}
	if deleteFiles {
		if err := removeCSVDirectoryFiles(resourceDir, matched); err != nil {
			return current, err
		}
	}

	updatedCfg, err := a.updateConfig(resourceDir, func(latest *AppConfig) error {
		latestConf := normalizeCSVConfig(latest.CSVDirs[regionKey])
		kept := make([]string, 0, len(latestConf.Dirs))
		for _, dir := range latestConf.Dirs {
			if !strings.EqualFold(dir, matched) {
				kept = append(kept, dir)
			}
		}
		latestConf.Dirs = kept
		if strings.EqualFold(latestConf.Selected, matched) {
			latestConf.Selected = ""
		}
		for key := range latestConf.Labels {
			if strings.EqualFold(key, matched) {
				delete(latestConf.Labels, key)
			}
		}
		if latest.CSVDirs == nil {
			latest.CSVDirs = CSVDirsByRegion{}
		}
		latest.CSVDirs[regionKey] = normalizeCSVConfig(latestConf)
		return nil
	})
	if err != nil {
		return a.csvContext(updatedCfg, doc, regionKey), err
	}
	a.emitDiag("词条操作：移除自定义词条目录（区服=%s | 删除文件=%t | 目录=%s）", regionKey, deleteFiles, matched)
	return a.csvContext(updatedCfg, doc, regionKey), nil
}

// CSVPreviewResult 是前端小窗预览单个 CSV 表的返回结果。
type CSVPreviewResult struct {
	TableKey  string     `json:"tableKey"`
	Headers   []string   `json:"headers"`
	Rows      [][]string `json:"rows"`
	TotalRows int        `json:"totalRows"`
	AllRows   int        `json:"allRows"`
	Offset    int        `json:"offset"`
	Limit     int        `json:"limit"`
	HasMore   bool       `json:"hasMore"`
}

// readCSVFromSource 从目录或 rawexd.zip 读取单张 CSV 原文，供预览与全文搜索复用。
type csvBlobReader struct {
	dir      string
	zipFiles map[string]*zip.File
}

func openCSVBlobReader(src string) (*csvBlobReader, error) {
	if st, err := os.Stat(src); err == nil && !st.IsDir() && strings.EqualFold(filepath.Ext(src), ".zip") {
		raw, err := os.ReadFile(src)
		if err != nil {
			return nil, err
		}
		zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			return nil, err
		}
		files := make(map[string]*zip.File, len(zr.File))
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			key := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(f.Name, "\\", "/"), "/"))
			key = strings.TrimPrefix(key, "rawexd/")
			files[key] = f
		}
		return &csvBlobReader{zipFiles: files}, nil
	}
	return &csvBlobReader{dir: filepath.Clean(src)}, nil
}

func (r *csvBlobReader) read(tableKey string) ([]byte, error) {
	if r.zipFiles != nil {
		key := strings.ToLower(strings.ReplaceAll(tableKey, "\\", "/")) + ".csv"
		f, ok := r.zipFiles[key]
		if !ok {
			return nil, os.ErrNotExist
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(rc)
		_ = rc.Close()
		return data, readErr
	}
	csvPath := filepath.Clean(filepath.Join(r.dir, filepath.FromSlash(tableKey)+".csv"))
	rel, relErr := filepath.Rel(r.dir, csvPath)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errors.New("无效的表文件路径")
	}
	return os.ReadFile(csvPath)
}

// PreviewCSVTable 读取当前词条目录中指定表的内容片段供前端小窗预览。
func (a *App) PreviewCSVTable(language, tableKey, query string, offset, limit int) (CSVPreviewResult, error) {
	trimmedKey := strings.TrimSpace(strings.ReplaceAll(tableKey, "\\", "/"))
	trimmedKey = strings.TrimPrefix(trimmedKey, "/")
	if trimmedKey == "" || strings.Contains(trimmedKey, "..") {
		return CSVPreviewResult{}, errors.New("无效的表文件名")
	}
	if limit <= 0 {
		limit = 100
	} else if limit > 500 {
		limit = 500
	}
	if offset < 0 {
		offset = 0
	}

	resourceDir := a.resourceDir()
	csvDir, _, err := a.resolveCSVDir(resourceDir, normalizeRegionCode(language))
	if err != nil {
		return CSVPreviewResult{}, err
	}
	reader, err := openCSVBlobReader(csvDir)
	if err != nil {
		return CSVPreviewResult{}, fmt.Errorf("打开词条来源失败: %w", err)
	}
	data, err := reader.read(trimmedKey)
	if err != nil {
		return CSVPreviewResult{}, fmt.Errorf("读取 CSV 文件失败: %w", err)
	}

	headers := extractEXDHeaders(data)
	allParsed := csvx.Parse(data)
	dataStart := exdDataStartIndex(allParsed)
	dataRows := allParsed[dataStart:]

	if len(headers) == 0 && len(dataRows) > 0 {
		headers = make([]string, len(dataRows[0]))
		for i := range headers {
			headers[i] = fmt.Sprintf("列 %d", i+1)
		}
	}

	q := strings.ToLower(strings.TrimSpace(query))
	var matched [][]string
	if q == "" {
		matched = dataRows
	} else {
		matched = make([][]string, 0, min(len(dataRows), limit))
		for _, row := range dataRows {
			for _, cell := range row {
				if strings.Contains(strings.ToLower(cell), q) {
					matched = append(matched, row)
					break
				}
			}
		}
	}

	total := len(matched)
	if offset > total {
		offset = total
	}
	end := min(offset+limit, total)
	page := matched[offset:end]
	if headers == nil {
		headers = []string{}
	}
	if page == nil {
		page = [][]string{}
	}

	return CSVPreviewResult{
		TableKey:  trimmedKey,
		Headers:   headers,
		Rows:      page,
		TotalRows: total,
		AllRows:   len(dataRows),
		Offset:    offset,
		Limit:     limit,
		HasMore:   end < total,
	}, nil
}

// extractEXDHeaders 从 EXD CSV 的前两行（key,... 与 #,...）提取列名，优先使用 # 行的语义名称。
func extractEXDHeaders(data []byte) []string {
	cleaned := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	lines := strings.SplitN(string(cleaned), "\n", 4)
	if len(lines) == 0 {
		return nil
	}
	firstRows := csvx.Parse([]byte(lines[0]))
	if len(firstRows) == 0 || len(firstRows[0]) == 0 {
		return nil
	}
	indexRow := firstRows[0]
	var nameRow []string
	if len(lines) > 1 {
		line2 := strings.TrimSpace(strings.TrimSuffix(lines[1], "\r"))
		if strings.HasPrefix(line2, "#") {
			// 去掉开头的 '#' 后复用 csvx.Parse 解析列名（首列保持空位，与 key 列对齐）。
			parsedNames := csvx.Parse([]byte(line2[1:]))
			if len(parsedNames) > 0 {
				nameRow = parsedNames[0]
			}
		}
	}
	colCount := max(len(indexRow), len(nameRow))
	headers := make([]string, colCount)
	for i := 0; i < colCount; i++ {
		if i == 0 && indexRow[0] == "key" {
			headers[i] = "key"
			continue
		}
		if i < len(nameRow) && strings.TrimSpace(nameRow[i]) != "" {
			headers[i] = strings.TrimSpace(nameRow[i])
		} else if i < len(indexRow) && strings.TrimSpace(indexRow[i]) != "" {
			headers[i] = strings.TrimSpace(indexRow[i])
		} else {
			headers[i] = fmt.Sprintf("列 %d", i)
		}
	}
	return headers
}

// exdDataStartIndex 跳过 EXD CSV 顶部的 key / offset / 类型元数据行，返回数据行起始下标。
func exdDataStartIndex(rows [][]string) int {
	idx := 0
	if idx < len(rows) && len(rows[idx]) > 0 && rows[idx][0] == "key" {
		idx++
		if idx < len(rows) && len(rows[idx]) > 0 && rows[idx][0] == "offset" {
			idx++
			if idx < len(rows) {
				idx++
			}
		}
	}
	return idx
}

// CSVSearchHit 描述跨表全文搜索的一条行级命中结果。
type CSVSearchHit struct {
	TableKey  string `json:"tableKey"`
	TableName string `json:"tableName"`
	RowKey    string `json:"rowKey"`
	RowIndex  int    `json:"rowIndex"`
	ColHeader string `json:"colHeader"`
	Snippet   string `json:"snippet"`
}

// CSVSearchResult 描述跨表全文搜索结果与统计。
type CSVSearchResult struct {
	Query        string         `json:"query"`
	Hits         []CSVSearchHit `json:"hits"`
	TotalHits    int            `json:"totalHits"`
	MatchedFiles int            `json:"matchedFiles"`
	Truncated    bool           `json:"truncated"`
}

// SearchCSVContent 并发扫描当前词条目录下的 CSV 文件，返回跨表全文匹配结果。
func (a *App) SearchCSVContent(language, query string, maxHits int) (CSVSearchResult, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return CSVSearchResult{Query: "", Hits: []CSVSearchHit{}}, nil
	}
	if maxHits <= 0 {
		maxHits = 200
	} else if maxHits > 500 {
		maxHits = 500
	}

	parentCtx := a.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)
	a.csvSearchMu.Lock()
	if a.csvSearchCancel != nil {
		a.csvSearchCancel()
	}
	a.csvSearchSeq++
	seq := a.csvSearchSeq
	a.csvSearchCancel = cancel
	a.csvSearchMu.Unlock()
	defer func() {
		cancel()
		a.csvSearchMu.Lock()
		if a.csvSearchSeq == seq {
			a.csvSearchCancel = nil
		}
		a.csvSearchMu.Unlock()
	}()

	resourceDir := a.resourceDir()
	csvDir, customCSV, err := a.resolveCSVDir(resourceDir, normalizeRegionCode(language))
	if err != nil {
		return CSVSearchResult{}, err
	}
	doc := a.loadTablesDoc(resourceDir)

	var entries []TableEntry
	if customCSV {
		keys, keyErr := validCSVKeys(csvDir, knownTableKeys(doc))
		if keyErr != nil {
			return CSVSearchResult{}, keyErr
		}
		entries = tableEntries(doc, keys)
	} else {
		entries = buildTableList(doc)
	}
	if len(entries) == 0 {
		return CSVSearchResult{Query: q, Hits: []CSVSearchHit{}}, nil
	}

	qLower := strings.ToLower(q)
	qBytes := []byte(q)
	qLowerBytes := []byte(qLower)
	hasASCIIUpperOrLower := q != qLower || q != strings.ToUpper(q)
	canPrefilter := !strings.ContainsRune(q, '"')

	perTableHits := make([][]CSVSearchHit, len(entries))
	var nextIdx atomic.Int64
	workers := min(max(goruntime.NumCPU(), 4), 12)
	if len(entries) < workers {
		workers = len(entries)
	}

	reader, err := openCSVBlobReader(csvDir)
	if err != nil {
		return CSVSearchResult{}, fmt.Errorf("打开词条来源失败: %w", err)
	}

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(entries) {
					return
				}
				entry := entries[idx]
				data, readErr := reader.read(entry.Key)
				if readErr != nil {
					continue
				}
				// 快速预筛：跳过整文件都不包含查询串的表，避免无意义的 CSV 全解析。
				if canPrefilter {
					if hasASCIIUpperOrLower {
						if !bytes.Contains(bytes.ToLower(data), qLowerBytes) {
							continue
						}
					} else if !bytes.Contains(data, qBytes) {
						continue
					}
				}
				if ctx.Err() != nil {
					return
				}

				headers := extractEXDHeaders(data)
				allParsed := csvx.Parse(data)
				dataStart := exdDataStartIndex(allParsed)
				if dataStart >= len(allParsed) {
					continue
				}
				dataRows := allParsed[dataStart:]

				var tableHits []CSVSearchHit
				for rowIdx, row := range dataRows {
					if len(row) == 0 {
						continue
					}
					for colIdx, cell := range row {
						if !strings.Contains(strings.ToLower(cell), qLower) {
							continue
						}
						colHeader := fmt.Sprintf("列 %d", colIdx)
						if colIdx < len(headers) && headers[colIdx] != "" {
							colHeader = headers[colIdx]
						}
						tableHits = append(tableHits, CSVSearchHit{
							TableKey:  entry.Key,
							TableName: entry.Name,
							RowKey:    row[0],
							RowIndex:  rowIdx,
							ColHeader: colHeader,
							Snippet:   buildSearchSnippet(cell, qLower),
						})
						break
					}
				}
				if len(tableHits) > 0 {
					perTableHits[idx] = tableHits
				}
			}
		}()
	}
	wg.Wait()

	if ctx.Err() != nil {
		return CSVSearchResult{}, ctx.Err()
	}

	res := CSVSearchResult{
		Query: q,
		Hits:  make([]CSVSearchHit, 0, min(maxHits, 64)),
	}
	for _, tableHits := range perTableHits {
		if len(tableHits) == 0 {
			continue
		}
		res.MatchedFiles++
		res.TotalHits += len(tableHits)
		if len(res.Hits) < maxHits {
			need := min(len(tableHits), maxHits-len(res.Hits))
			res.Hits = append(res.Hits, tableHits[:need]...)
		}
	}
	res.Truncated = res.TotalHits > len(res.Hits)
	return res, nil
}

func hasASCIILetter(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

func buildSearchSnippet(cell, qLower string) string {
	cleaned := strings.ReplaceAll(cell, "<hex:02100103>", " ")
	cleaned = strings.ReplaceAll(cleaned, "\r\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "\r", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if cleaned == "" || !strings.Contains(strings.ToLower(cleaned), qLower) {
		cleaned = strings.Join(strings.Fields(strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(cell)), " ")
	}
	runes := []rune(cleaned)
	const maxLen = 90
	if len(runes) <= maxLen {
		return cleaned
	}
	lowerRunes := []rune(strings.ToLower(cleaned))
	qRunes := []rune(qLower)
	matchRuneIdx := findRuneSubslice(lowerRunes, qRunes)
	if matchRuneIdx < 0 {
		return string(runes[:maxLen]) + "…"
	}
	start := max(0, matchRuneIdx-30)
	end := min(len(runes), start+maxLen)
	if end == len(runes) {
		start = max(0, end-maxLen)
	}
	var out strings.Builder
	if start > 0 {
		out.WriteString("…")
	}
	out.WriteString(string(runes[start:end]))
	if end < len(runes) {
		out.WriteString("…")
	}
	return out.String()
}

func findRuneSubslice(haystack, needle []rune) int {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return -1
	}
	limit := len(haystack) - len(needle)
	for i := 0; i <= limit; i++ {
		matched := true
		for j := 0; j < len(needle); j++ {
			if unicode.ToLower(haystack[i+j]) != needle[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}
