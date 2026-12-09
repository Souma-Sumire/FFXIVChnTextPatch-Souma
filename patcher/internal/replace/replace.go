// Package replace 移植旧版 ReplaceEXDF / ReplaceFont 的二进制替换主流程。
package replace

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Souma-Sumire/FFXIVChnTextPatch-Souma/patcher/internal/csvx"
	"github.com/Souma-Sumire/FFXIVChnTextPatch-Souma/patcher/internal/exd"
	"github.com/Souma-Sumire/FFXIVChnTextPatch-Souma/patcher/internal/pipeline"
	"github.com/Souma-Sumire/FFXIVChnTextPatch-Souma/patcher/internal/sqpack"
	"github.com/Souma-Sumire/FFXIVChnTextPatch-Souma/patcher/internal/text"
)

// Options 控制文本替换流程。
type Options struct {
	Context         context.Context
	TextIndexPath   string
	CSVResourceDir  string
	SourceLanguage  string   // 单语言兼容 (如 JA / EN / TC / KO / DE / FR)
	TargetLanguages []string // 批量目标语言 (若指定，将依次处理所有指定语言，如国际服处理 JA, EN, DE, FR)
	SkipFiles       string   // 与旧版 conf 一致，使用 | 分隔
	// IncludeFiles 非空时，只替换其中列出的表（键为小写的 "exd/..." 路径，不含扩展名）。
	IncludeFiles map[string]bool
	// QuietMissingCSV 为真时，CSV 文件缺失不再逐表记录日志，用于用户自选词条目录的场景。
	QuietMissingCSV bool
	Rules           *pipeline.Registry
	Progress        func(done, total int, file string)
	Log             func(format string, args ...any)
	// Undo 非空时记录写前状态，失败/中止后可据此撤回本次写入（可为 nil）。
	Undo *Undo
}

// Stats 记录替换统计。
type Stats struct {
	Tables        int
	Files         int
	Entries       int
	AppendedBytes int64
}

// ReplaceEXDF 执行 CSV 文本替换：把新的 EXDF 二进制块追加到 0a0000 dat0，
// 并把新偏移回写到 index（与旧版 ReplaceEXDF 完全一致）。
func ReplaceEXDF(opts Options) (Stats, error) {
	var stats Stats
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	if opts.Progress == nil {
		opts.Progress = func(int, int, string) {}
	}
	if opts.Rules == nil {
		opts.Rules = pipeline.NewRegistry(nil)
	}

	index, err := sqpack.OpenIndex(opts.TextIndexPath)
	if err != nil {
		return stats, err
	}
	dat0Path := datPathFor(opts.TextIndexPath, 0)

	datFile, err := os.OpenFile(dat0Path, os.O_RDWR, 0)
	if err != nil {
		if os.IsPermission(err) {
			return stats, fmt.Errorf("打开 dat0 (%s) 失败: %w（权限不足，若游戏在系统受保护目录请以管理员身份运行）", dat0Path, err)
		}
		return stats, fmt.Errorf("打开 dat0 (%s) 失败: %w", dat0Path, err)
	}
	defer datFile.Close()
	indexFile, err := os.OpenFile(opts.TextIndexPath, os.O_RDWR, 0)
	if err != nil {
		if os.IsPermission(err) {
			return stats, fmt.Errorf("打开 index (%s) 失败: %w（权限不足，若游戏在系统受保护目录请以管理员身份运行）", opts.TextIndexPath, err)
		}
		return stats, fmt.Errorf("打开 index (%s) 失败: %w", opts.TextIndexPath, err)
	}
	defer indexFile.Close()

	datLength, err := datFile.Seek(0, io.SeekEnd)
	if err != nil {
		return stats, fmt.Errorf("定位 dat0 (%s) 末尾失败: %w", dat0Path, err)
	}
	if datLength%8 != 0 {
		return stats, fmt.Errorf("dat0 (%s) 长度未按 8 字节对齐: %d", dat0Path, datLength)
	}
	if rem := datLength % 128; rem != 0 {
		pad := make([]byte, 128-rem)
		opts.Undo.MarkDatWritten()
		if _, err := datFile.WriteAt(pad, datLength); err != nil {
			return stats, fmt.Errorf("补齐 dat0 (%s) 128 字节对齐失败: %w", dat0Path, err)
		}
		datLength += int64(len(pad))
		stats.AppendedBytes += int64(len(pad))
	}
	if _, err := datFile.Seek(datLength, io.SeekStart); err != nil {
		return stats, fmt.Errorf("定位 dat0 (%s) 写入起点失败: %w", dat0Path, err)
	}
	datWriter := bufio.NewWriterSize(datFile, 4<<20)

	fileList, err := readRootExl(opts.TextIndexPath, index)
	if err != nil {
		return stats, err
	}
	skipFiles := strings.Split(strings.ToLower(opts.SkipFiles), "|")
	pending := make([]pendingOffset, 0, 1024)

	rawTargetLangs := opts.TargetLanguages
	if len(rawTargetLangs) == 0 {
		if opts.SourceLanguage != "" {
			rawTargetLangs = []string{opts.SourceLanguage}
		} else {
			rawTargetLangs = []string{"JA"}
		}
	}
	targetLangs := make([]string, len(rawTargetLangs))
	for i, l := range rawTargetLangs {
		targetLangs[i] = strings.ToUpper(strings.TrimSpace(l))
	}

	absCSVBase, err := filepath.Abs(opts.CSVResourceDir)
	if err != nil {
		return stats, fmt.Errorf("解析 CSV 目录失败: %w", err)
	}

	type builtEXDF struct {
		entry   *sqpack.IndexFile
		name    string
		block   []byte
		entries int
	}
	type tableJob struct {
		exhPath string
	}
	type tableResult struct {
		exhPath string
		blocks  []builtEXDF
		logs    []string
		matched bool
		err     error
	}

	parentCtx := opts.Context
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	workCtx, cancelWork := context.WithCancel(parentCtx)
	defer cancelWork()

	processTable := func(cache *datCache, exhPath string) tableResult {
		res := tableResult{exhPath: exhPath}
		if !strings.HasSuffix(strings.ToUpper(exhPath), ".EXH") {
			return res
		}
		dotIdx := strings.LastIndex(exhPath, ".")
		replaceFileName := strings.ToLower(exhPath[:dotIdx])
		if shouldSkip(replaceFileName, skipFiles) {
			return res
		}
		if len(opts.IncludeFiles) > 0 && !opts.IncludeFiles[replaceFileName] {
			return res
		}

		slashIdx := strings.LastIndex(exhPath, "/")
		filePatch := exhPath[:slashIdx]
		fileName := exhPath[slashIdx+1:]

		folder := index.Folders[sqpack.ComputeCRCString(filePatch)]
		if folder == nil {
			return res
		}
		exhEntry := folder.Files[sqpack.ComputeCRCString(fileName)]
		if exhEntry == nil {
			return res
		}
		exhData, err := cache.extract(opts.TextIndexPath, exhEntry.DataOffset)
		if err != nil {
			res.logs = append(res.logs, fmt.Sprintf("读取 EXH 失败 %s: %v", exhPath, err))
			return res
		}
		exh, err := exd.ParseEXHF(exhData)
		if err != nil {
			res.logs = append(res.logs, fmt.Sprintf("解析 EXH 失败 %s: %v", exhPath, err))
			return res
		}
		if len(exh.Langs) == 0 || len(exh.Pages) == 0 || exh.Variant > 1 {
			return res
		}
		if dotIdx <= 4 {
			return res
		}
		csvRel := exhPath[4:dotIdx]
		csvPath, ok := safeJoinUnderAbs(absCSVBase, filepath.FromSlash(csvRel)+".csv")
		if !ok {
			res.logs = append(res.logs, fmt.Sprintf("跳过异常路径 %s", exhPath))
			return res
		}

		type exdTarget struct {
			name  string
			entry *sqpack.IndexFile
		}
		targets := make([]exdTarget, 0, len(exh.Pages)*len(targetLangs))
		for _, page := range exh.Pages {
			for _, langSuffix := range targetLangs {
				exdFileName := strings.Replace(fileName, ".EXH",
					fmt.Sprintf("_%d_%s.EXD", page.PageNum, langSuffix), 1)
				if exdEntry := folder.Files[sqpack.ComputeCRCString(exdFileName)]; exdEntry != nil {
					targets = append(targets, exdTarget{name: exdFileName, entry: exdEntry})
				}
			}
		}

		if len(targets) == 0 {
			return res
		}

		offsetMap, dataMap, err := loadCSV(csvPath)
		if err != nil {
			// 自定义词条目录允许只包含部分表，缺文件属于预期情况，不逐表刷日志。
			if !(opts.QuietMissingCSV && errors.Is(err, os.ErrNotExist)) {
				res.logs = append(res.logs, fmt.Sprintf("跳过 %s: %v", exhPath, err))
			}
			return res
		}

		res.matched = true
		res.blocks = make([]builtEXDF, 0, len(targets))
		for _, tgt := range targets {
			if err := workCtx.Err(); err != nil {
				res.err = err
				return res
			}
			exdData, err := cache.extract(opts.TextIndexPath, tgt.entry.DataOffset)
			if err != nil {
				if !errors.Is(err, sqpack.ErrEmptyDatBlock) {
					res.logs = append(res.logs, fmt.Sprintf("读取 EXD 失败 %s: %v", tgt.name, err))
				}
				continue
			}
			exdFile, err := exd.ParseEXDF(exdData)
			if err != nil {
				res.logs = append(res.logs, fmt.Sprintf("解析 EXD 失败 %s: %v", tgt.name, err))
				continue
			}
			newEntries, count, err := buildEntries(exh, exdFile, csvRel, offsetMap, dataMap, opts.Rules)
			if err != nil {
				res.logs = append(res.logs, fmt.Sprintf("构建 %s 失败: %v", tgt.name, err))
				continue
			}
			exdfBytes, err := exd.BuildEXDF(newEntries)
			if err != nil {
				res.err = fmt.Errorf("封装 EXDF (%s) 失败: %w", tgt.name, err)
				return res
			}
			block, err := sqpack.BuildBinaryBlock(exdfBytes)
			if err != nil {
				res.err = fmt.Errorf("压缩二进制块 (%s) 失败: %w", tgt.name, err)
				return res
			}
			res.blocks = append(res.blocks, builtEXDF{
				entry:   tgt.entry,
				name:    tgt.name,
				block:   block,
				entries: count,
			})
		}
		return res
	}

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	jobs := make(chan tableJob, workers*2)
	results := make(chan tableResult, workers*2)

	// 所有 worker 共享一份只读 datCache（底层采用只读 mmap 无锁访问），避免重复映射与句柄开销。
	sharedCache := newDatCache()
	defer sharedCache.Close()

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				if workCtx.Err() != nil {
					return
				}
				res := processTable(sharedCache, job.exhPath)
				select {
				case results <- res:
				case <-workCtx.Done():
					return
				}
			}
		}()
	}

	go func() {
		defer close(jobs)
		for _, exhPath := range fileList {
			select {
			case jobs <- tableJob{exhPath: exhPath}:
			case <-workCtx.Done():
				return
			}
		}
	}()

	go func() {
		wg.Wait()
		close(results)
	}()

	doneCount := 0
	var firstErr error
	for res := range results {
		doneCount++
		if firstErr != nil {
			continue
		}
		for _, msg := range res.logs {
			opts.Log("%s", msg)
		}
		if strings.HasSuffix(strings.ToUpper(res.exhPath), ".EXH") {
			opts.Progress(doneCount, len(fileList), res.exhPath)
		}
		if res.err != nil {
			firstErr = res.err
			cancelWork()
			continue
		}
		for _, b := range res.blocks {
			if datLength+int64(len(b.block)) > maxDatFileSize {
				firstErr = fmt.Errorf("dat0 (%s) 追加后将超过 2GB 上限 (%d 字节)，请先还原原版客户端后重新汉化", dat0Path, datLength+int64(len(b.block)))
				cancelWork()
				break
			}
			opts.Undo.MarkDatWritten()
			if _, err := datWriter.Write(b.block); err != nil {
				firstErr = fmt.Errorf("写入 dat0 (%s, %s, off=%d) 失败: %w", dat0Path, b.name, datLength, err)
				cancelWork()
				break
			}
			pending = append(pending, pendingOffset{entry: b.entry, offset: datLength / 8})
			datLength += int64(len(b.block))
			stats.AppendedBytes += int64(len(b.block))
			stats.Files++
			stats.Entries += b.entries
		}
		if firstErr == nil && res.matched {
			stats.Tables++
		}
	}
	// 所有读盘 worker 已退出，提前解除只读 mmap 以便后续写回与异常回滚。
	sharedCache.Close()
	if firstErr != nil {
		_ = datWriter.Flush()
		return stats, firstErr
	}
	if err := parentCtx.Err(); err != nil {
		_ = datWriter.Flush()
		return stats, err
	}
	if err := datWriter.Flush(); err != nil {
		return stats, fmt.Errorf("刷新 dat0 (%s) 写入缓冲失败: %w", dat0Path, err)
	}
	if err := commitIndexOffsets(datFile, indexFile, pending, opts.Undo); err != nil {
		return stats, err
	}
	return stats, nil
}

func loadCSV(path string) (map[int]int, map[int][]string, error) {
	rows, err := csvx.ParseFile(path)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) < 2 {
		return nil, nil, fmt.Errorf("CSV (%s) 行数不足 (%d 行)", path, len(rows))
	}
	offsetMap := make(map[int]int, len(rows[1]))
	for i := 1; i < len(rows[1]); i++ {
		offset, err := strconv.Atoi(strings.TrimSpace(rows[1][i]))
		if err != nil {
			return nil, nil, fmt.Errorf("CSV (%s) 第 2 行第 %d 列不是列 Offset 映射表: %w", path, i+1, err)
		}
		offsetMap[offset] = i - 1
	}
	dataMap := make(map[int][]string, len(rows))
	for i := 3; i < len(rows); i++ {
		row := rows[i]
		if len(row) == 0 {
			continue
		}
		key, err := strconv.Atoi(strings.TrimSpace(row[0]))
		if err != nil {
			return nil, nil, fmt.Errorf("CSV (%s) 第 %d 行主键非法 (%q): %w", path, i+1, row[0], err)
		}
		dataMap[key] = row[1:]
	}
	return offsetMap, dataMap, nil
}

func buildEntries(exh *exd.EXHF, file *exd.File, tableName string,
	offsetMap map[int]int, dataMap map[int][]string, rules *pipeline.Registry) (map[int32][]byte, int, error) {

	keys := make([]int32, 0, len(file.Entries))
	for k := range file.Entries {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

	type strCol struct {
		offset int
		col    int
		hasCol bool
	}
	strCols := make([]strCol, 0, len(exh.Datasets))
	for _, dataset := range exh.Datasets {
		if dataset.Type != 0 {
			continue
		}
		off := int(dataset.Offset)
		col, ok := offsetMap[off]
		strCols = append(strCols, strCol{offset: off, col: col, hasCol: ok && col >= 0})
	}

	hasRules := rules != nil && rules.HasEnabled()
	out := make(map[int32][]byte, len(file.Entries))
	origTotal := 0
	for _, v := range file.Entries {
		origTotal += len(v)
	}
	arena := make([]byte, 0, origTotal+len(file.Entries)*8)
	var zeroPad [4]byte

	processed := 0
	var chunkBuf []byte
	var newString []byte
	var ctx pipeline.CellContext

	for _, rowIndex := range keys {
		rawEntry := file.Entries[rowIndex]
		entry := exd.NewEntry(rawEntry, int(exh.DatasetChunkSize))
		if len(entry.Data) == 0 {
			out[rowIndex] = rawEntry
			continue
		}
		if cap(chunkBuf) < len(entry.Chunk) {
			chunkBuf = make([]byte, len(entry.Chunk))
		}
		chunk := chunkBuf[:len(entry.Chunk)]
		copy(chunk, entry.Chunk)

		newString = newString[:0]
		rowStrings := dataMap[int(rowIndex)]
		for _, sc := range strCols {
			jaBytes := entry.GetString(sc.offset)
			if sc.offset+4 > len(chunk) {
				return nil, 0, fmt.Errorf("表 %s 行 %d 字符串列偏移越界: offset=%d chunkLen=%d", tableName, rowIndex, sc.offset, len(chunk))
			}
			binary.BigEndian.PutUint32(chunk[sc.offset:], uint32(len(newString)))

			replaced := false
			if rowStrings != nil && sc.hasCol && sc.col < len(rowStrings) {
				target := rowStrings[sc.col]
				if hasRules {
					ctx = pipeline.CellContext{
						TableName: tableName,
						RowKey:    int(rowIndex),
						ColIndex:  sc.col,
						ColOffset: sc.offset,
						SourceStr: string(jaBytes),
						TargetStr: target,
					}
					target = rules.Apply(&ctx)
				}
				if target != "" {
					strStart := len(newString)
					var err error
					newString, err = text.AppendTargetString(newString, target)
					if err != nil {
						return nil, 0, fmt.Errorf("表 %s 行 %d 列 %d 编码文本失败: %w", tableName, rowIndex, sc.col, err)
					}
					if err := text.ValidateSeString(newString[strStart:]); err != nil {
						return nil, 0, fmt.Errorf("表 %s 行 %d 列 %d 控制码校验失败: %w", tableName, rowIndex, sc.col, err)
					}
					replaced = true
				}
			}
			if !replaced {
				newString = append(newString, jaBytes...)
			}
			newString = append(newString, 0)
		}

		bodyLen := len(chunk) + len(newString)
		paddingSize := 4 - bodyLen%4
		if paddingSize == 0 {
			paddingSize = 4
		}
		off := len(arena)
		arena = append(arena, chunk...)
		arena = append(arena, newString...)
		arena = append(arena, zeroPad[:paddingSize]...)
		out[rowIndex] = arena[off:len(arena):len(arena)]
		processed++
	}
	return out, processed, nil
}

func readRootExl(indexPath string, index *sqpack.Index) ([]string, error) {
	folder := index.Folders[sqpack.ComputeCRCString("exd")]
	if folder == nil {
		return nil, fmt.Errorf("index 中不存在 exd 目录")
	}
	root := folder.Files[sqpack.ComputeCRCString("root.exl")]
	if root == nil {
		return nil, fmt.Errorf("index 中不存在 root.exl")
	}
	cache := newDatCache()
	defer cache.Close()
	data, err := cache.extract(indexPath, root.DataOffset)
	if err != nil {
		return nil, fmt.Errorf("读取 root.exl 失败: %w", err)
	}
	lines := strings.Split(string(data), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		base := line
		if i := strings.Index(base, ","); i >= 0 {
			base = base[:i]
		}
		out = append(out, "EXD/"+base+".EXH")
	}
	return out, nil
}

func shouldSkip(name string, skipFiles []string) bool {
	for _, key := range skipFiles {
		if key == "" {
			continue
		}
		if name == key || strings.HasPrefix(name, key+"/") {
			return true
		}
	}
	return false
}

// ReplaceFont 把 resource/font 下的字体逐个打包为 Type2 / Type4 块并追加到 000000 dat0。
func ReplaceFont(indexPath, fontDir string, progress func(done, total int, file string)) (Stats, error) {
	return ReplaceFontWithContext(context.Background(), indexPath, fontDir, progress)
}

// ReplaceFontWithContext 支持 context 取消的字体替换。
func ReplaceFontWithContext(ctx context.Context, indexPath, fontDir string, progress func(done, total int, file string)) (Stats, error) {
	return ReplaceFontWithUndo(ctx, indexPath, fontDir, progress, nil)
}

// ReplaceFontWithUndo 在 ReplaceFontWithContext 的基础上记录写前状态，
// undo 非空时失败后可调用 Revert 撤回本次写入。
func ReplaceFontWithUndo(ctx context.Context, indexPath, fontDir string, progress func(done, total int, file string), undo *Undo) (Stats, error) {
	var stats Stats
	if progress == nil {
		progress = func(int, int, string) {}
	}
	index, err := sqpack.OpenIndex(indexPath)
	if err != nil {
		return stats, err
	}
	folder := index.Folders[sqpack.ComputeCRCString("common/font")]
	if folder == nil {
		return stats, fmt.Errorf("index 中不存在 common/font 目录")
	}

	entries, err := os.ReadDir(fontDir)
	if err != nil {
		return stats, fmt.Errorf("读取字体目录失败: %w", err)
	}
	fonts := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !isFontFile(e.Name()) {
			continue
		}
		fonts = append(fonts, e.Name())
	}
	sort.Strings(fonts)

	dat0Path := datPathFor(indexPath, 0)
	datFile, err := os.OpenFile(dat0Path, os.O_RDWR, 0)
	if err != nil {
		return stats, fmt.Errorf("打开字体 dat0 (%s) 失败: %w", dat0Path, err)
	}
	defer datFile.Close()
	indexFile, err := os.OpenFile(indexPath, os.O_RDWR, 0)
	if err != nil {
		return stats, fmt.Errorf("打开字体 index (%s) 失败: %w", indexPath, err)
	}
	defer indexFile.Close()

	datLength, err := datFile.Seek(0, io.SeekEnd)
	if err != nil {
		return stats, fmt.Errorf("定位字体 dat0 (%s) 末尾失败: %w", dat0Path, err)
	}
	if datLength%8 != 0 {
		return stats, fmt.Errorf("字体 dat0 (%s) 长度未按 8 字节对齐: %d", dat0Path, datLength)
	}
	if rem := datLength % 128; rem != 0 {
		pad := make([]byte, 128-rem)
		undo.MarkDatWritten()
		if _, err := datFile.WriteAt(pad, datLength); err != nil {
			return stats, fmt.Errorf("补齐字体 dat0 (%s) 128 字节对齐失败: %w", dat0Path, err)
		}
		datLength += int64(len(pad))
		stats.AppendedBytes += int64(len(pad))
	}
	if _, err := datFile.Seek(datLength, io.SeekStart); err != nil {
		return stats, fmt.Errorf("定位字体 dat0 (%s) 写入起点失败: %w", dat0Path, err)
	}
	datWriter := bufio.NewWriterSize(datFile, 4<<20)

	type fontTask struct {
		idx   int
		name  string
		entry *sqpack.IndexFile
	}
	type fontResult struct {
		idx   int
		name  string
		entry *sqpack.IndexFile
		block []byte
		err   error
	}

	tasks := make([]fontTask, len(fonts))
	for i, name := range fonts {
		entry := folder.Files[sqpack.ComputeCRCString(name)]
		if entry == nil {
			return stats, fmt.Errorf("index 中不存在字体文件: %s", name)
		}
		tasks[i] = fontTask{idx: i, name: name, entry: entry}
	}

	parentCtx := ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	workCtx, cancelWork := context.WithCancel(parentCtx)
	defer cancelWork()

	// 限制文件级并发为 4，兼顾小 .fdt 并发打包与大 .tex 内存峰值控制。
	workers := runtime.GOMAXPROCS(0)
	if workers > 4 {
		workers = 4
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(tasks) && len(tasks) > 0 {
		workers = len(tasks)
	}

	jobCh := make(chan fontTask, len(tasks))
	for _, t := range tasks {
		jobCh <- t
	}
	close(jobCh)

	resCh := make(chan fontResult, workers*2)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range jobCh {
				if workCtx.Err() != nil {
					return
				}
				data, err := os.ReadFile(filepath.Join(fontDir, t.name))
				if err != nil {
					resCh <- fontResult{idx: t.idx, name: t.name, err: fmt.Errorf("读取字体失败 %s: %w", t.name, err)}
					return
				}
				var block []byte
				if strings.HasSuffix(strings.ToLower(t.name), ".tex") {
					block, err = sqpack.BuildTexBlock(data)
				} else {
					block, err = sqpack.BuildBinaryBlock(data)
				}
				if err != nil {
					resCh <- fontResult{idx: t.idx, name: t.name, err: fmt.Errorf("构建字体块失败 %s: %w", t.name, err)}
					return
				}
				select {
				case resCh <- fontResult{idx: t.idx, name: t.name, entry: t.entry, block: block}:
				case <-workCtx.Done():
					return
				}
			}
		}()
	}
	go func() {
		wg.Wait()
		close(resCh)
	}()

	pending := make([]pendingOffset, 0, len(fonts))
	ready := make(map[int]fontResult, workers*2)
	nextIdx := 0
	var firstErr error
	for r := range resCh {
		if firstErr != nil {
			continue
		}
		if r.err != nil {
			firstErr = r.err
			cancelWork()
			continue
		}
		ready[r.idx] = r
		for {
			cur, ok := ready[nextIdx]
			if !ok {
				break
			}
			delete(ready, nextIdx)
			progress(nextIdx+1, len(fonts), cur.name)
			if datLength+int64(len(cur.block)) > maxDatFileSize {
				firstErr = fmt.Errorf("字体 dat0 (%s) 追加后将超过 2GB 上限 (%d 字节)，请先还原原版客户端后重新汉化", dat0Path, datLength+int64(len(cur.block)))
				cancelWork()
				break
			}
			undo.MarkDatWritten()
			if _, err := datWriter.Write(cur.block); err != nil {
				firstErr = fmt.Errorf("写入字体 dat0 (%s, %s, off=%d) 失败: %w", dat0Path, cur.name, datLength, err)
				cancelWork()
				break
			}
			pending = append(pending, pendingOffset{entry: cur.entry, offset: datLength / 8})
			datLength += int64(len(cur.block))
			stats.AppendedBytes += int64(len(cur.block))
			stats.Files++
			nextIdx++
		}
	}
	if firstErr != nil {
		_ = datWriter.Flush()
		return stats, firstErr
	}
	if err := parentCtx.Err(); err != nil {
		_ = datWriter.Flush()
		return stats, err
	}
	if err := datWriter.Flush(); err != nil {
		return stats, fmt.Errorf("刷新字体 dat0 (%s) 写入缓冲失败: %w", dat0Path, err)
	}
	if err := commitIndexOffsets(datFile, indexFile, pending, undo); err != nil {
		return stats, err
	}
	stats.Tables = 1
	return stats, nil
}

// pendingOffset 记录一条待提交的索引偏移。
type pendingOffset struct {
	entry  *sqpack.IndexFile
	offset int64
}

// commitIndexOffsets 先确保 dat 数据块全部落盘，再批量回写索引并刷盘。
// 顺序不可颠倒：任何时刻索引都只能指向已持久化的数据，否则崩溃或掉电后
// 会留下指向空洞的坏索引，游戏读取该表时会得到损坏数据。
// undo 非空时在改写每个偏移前记录其原值，供失败后撤回。
func commitIndexOffsets(datFile, indexFile *os.File, pending []pendingOffset, undo *Undo) error {
	if len(pending) == 0 {
		return nil
	}
	if err := datFile.Sync(); err != nil {
		return fmt.Errorf("同步 dat0 (%s) 失败: %w", datFile.Name(), err)
	}
	st, err := indexFile.Stat()
	if err != nil {
		return fmt.Errorf("获取 index (%s) 大小失败: %w", indexFile.Name(), err)
	}
	buf := make([]byte, st.Size())
	if _, err := indexFile.ReadAt(buf, 0); err != nil {
		return fmt.Errorf("读取 index (%s) 失败: %w", indexFile.Name(), err)
	}
	for _, p := range pending {
		if p.entry == nil {
			return fmt.Errorf("回写索引偏移 (%s) 失败: 索引条目为空", indexFile.Name())
		}
		if p.offset < 0 || p.offset > 0xFFFFFFFF {
			return fmt.Errorf("回写索引偏移 (%s, pt=%d) 失败: 索引偏移超出 uint32 范围: %d", indexFile.Name(), p.entry.Pt, p.offset)
		}
		offsetPos := p.entry.Pt + 8
		if p.entry.IsIndex2 {
			offsetPos = p.entry.Pt + 4
		}
		if offsetPos < 0 || offsetPos+4 > int64(len(buf)) {
			return fmt.Errorf("回写索引偏移 (%s, pt=%d) 失败: 写入位置越界", indexFile.Name(), p.entry.Pt)
		}
		undo.Record(p.entry)
		binary.LittleEndian.PutUint32(buf[offsetPos:], uint32(p.offset))
	}
	if _, err := indexFile.WriteAt(buf, 0); err != nil {
		return fmt.Errorf("批量回写 index (%s) 失败: %w", indexFile.Name(), err)
	}
	if err := indexFile.Sync(); err != nil {
		return fmt.Errorf("同步 index (%s) 失败: %w", indexFile.Name(), err)
	}
	return nil
}

func datPathFor(indexPath string, datNum int) string {
	base := indexPath
	switch {
	case strings.HasSuffix(strings.ToLower(base), ".index2"):
		base = base[:len(base)-len(".index2")]
	case strings.HasSuffix(strings.ToLower(base), ".index"):
		base = base[:len(base)-len(".index")]
	}
	return base + ".dat" + strconv.Itoa(datNum)
}

type datCache struct {
	mu    sync.RWMutex
	files map[string]*sqpack.DatFile
}

func newDatCache() *datCache { return &datCache{files: make(map[string]*sqpack.DatFile)} }

func (c *datCache) extract(indexPath string, dataOffset int32) ([]byte, error) {
	datNum, aligned := sqpack.DatNumAndAlignedOffset(dataOffset)
	path := datPathFor(indexPath, datNum)

	c.mu.RLock()
	dat := c.files[path]
	c.mu.RUnlock()

	if dat == nil {
		c.mu.Lock()
		dat = c.files[path]
		if dat == nil {
			var err error
			dat, err = sqpack.OpenDat(path)
			if err != nil {
				c.mu.Unlock()
				return nil, err
			}
			c.files[path] = dat
		}
		c.mu.Unlock()
	}
	return dat.ExtractFile(aligned)
}

// Close 释放缓存中的 dat 句柄。
func (c *datCache) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range c.files {
		_ = f.Close()
	}
	c.files = make(map[string]*sqpack.DatFile)
}

const maxDatFileSize int64 = 0x7FFFFFFF

func safeJoinUnder(baseDir, rel string) (string, bool) {
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", false
	}
	return safeJoinUnderAbs(absBase, rel)
}

func safeJoinUnderAbs(absBase, rel string) (string, bool) {
	if filepath.IsAbs(rel) {
		return "", false
	}
	full := filepath.Join(absBase, rel)
	relPath, err := filepath.Rel(absBase, full)
	if err != nil || relPath == "." || relPath == ".." || strings.HasPrefix(relPath, ".."+string(os.PathSeparator)) {
		return "", false
	}
	return full, true
}
