package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ResourceStatus 描述资源自举结果。
type ResourceStatus struct {
	Updated         bool   `json:"updated"`
	DownloadedFiles int    `json:"downloadedFiles"`
	DownloadedBytes int64  `json:"downloadedBytes"`
	CSVHash         string `json:"csvHash,omitempty"`
	CSVUpdated      bool   `json:"csvUpdated,omitempty"`
	CSVCount        int    `json:"csvCount,omitempty"`
	RulesUpdated    bool   `json:"rulesUpdated,omitempty"`
	TablesUpdated   bool   `json:"tablesUpdated,omitempty"`
	FontUpdated     bool   `json:"fontUpdated,omitempty"`
	// FontError 记录字体包准备失败的原因。字体包与词条一同提前准备，
	// 但失败不阻断纯文本汉化，所以错误放在状态里而不是整体返回错误。
	FontError   string `json:"fontError,omitempty"`
	GeneratedAt string `json:"generatedAt,omitempty"`
}

// ProgressFunc 接收资源下载进度。
type ProgressFunc func(stage, detail string, done, total int64)

// FileProgress 接收逐文件/逐字节校验进度。
type FileProgress func(done, total int64)

// throttleProgress 给高频进度回调限流：阶段或文案变化立即放行，
// 同一阶段内最多每 60ms 发一次，全部完成时立即放行。
func throttleProgress(p ProgressFunc) ProgressFunc {
	if p == nil {
		return func(string, string, int64, int64) {}
	}
	var (
		mu       sync.Mutex
		last     time.Time
		lastKey  string
		lastDone int64
	)
	return func(stage, detail string, done, total int64) {
		key := stage + "|" + detail
		mu.Lock()
		now := time.Now()
		finished := total > 0 && done >= total
		if key == lastKey && done == lastDone && lastKey != "" {
			mu.Unlock()
			return
		}
		if key == lastKey && !finished && now.Sub(last) < 60*time.Millisecond {
			mu.Unlock()
			return
		}
		last = now
		lastKey = key
		lastDone = done
		mu.Unlock()
		p(stage, detail, done, total)
	}
}

// ProvisionOption 调整本次同步需要哪些模块。
type ProvisionOption func(*provisionPlan)

type provisionPlan struct {
	withFont bool
}

// SkipFontPack 表示这次运行根本用不到内置字体包（没勾选替换字体，或字体来源是自定义方案），
// 跳过字体下载与校验。默认会准备字体包，保证开始汉化时不再联网等待。
func SkipFontPack() ProvisionOption {
	return func(p *provisionPlan) { p.withFont = false }
}

// Provision 保证 resourceDir 拥有与云端清单一致的最新资源。
// 词条、字体、规则、表清单各自判断是否过期、各自修复，互不牵连：
// 词条几乎每周都更新而字体很少变，一次词条更新不该顺带把字体重新校验一遍，
// 字体缺文件也不该让词条重下。
func (u *Updater) Provision(ctx context.Context, resourceDir string, progress ProgressFunc, opts ...ProvisionOption) (ResourceStatus, error) {
	var st ResourceStatus
	plan := provisionPlan{withFont: true}
	for _, opt := range opts {
		opt(&plan)
	}
	if progress == nil {
		progress = func(string, string, int64, int64) {}
	}
	progress = throttleProgress(progress)
	if u.LocalOnly {
		return u.provisionLocal(resourceDir, progress)
	}
	if err := os.MkdirAll(resourceDir, 0o755); err != nil {
		return st, fmt.Errorf("创建资源目录失败: %w", err)
	}

	progress("manifest", "获取资源清单", 0, 0)
	remote, err := u.FetchManifest(ctx)
	if err != nil {
		return st, fmt.Errorf("获取云端资源清单失败: %w", err)
	}

	st.CSVHash = remote.RawEXD.SHA256
	st.GeneratedAt = remote.GeneratedAt

	// 用空指纹参与判断：读不到 .verify.json 时各项自然判为过期，
	// 云端清单里没有字体包时 fontMatches 也直接返回就绪。
	var next verifyStamp
	if stamp := readVerifyStamp(resourceDir); stamp != nil {
		next = *stamp
	}
	csvFresh := next.csvMatches(resourceDir, remote)
	// 用不到内置字体包时整项跳过：既不下载也不校验，已经在本地的那份保持原样。
	fontFresh := !plan.withFont || next.fontMatches(resourceDir, remote)
	rulesFresh := fileMatchesBundle(filepath.Join(resourceDir, "rules.json"), remote.Rules)
	tablesFresh := fileMatchesBundle(filepath.Join(resourceDir, "tables.json"), remote.Tables)
	if csvFresh && fontFresh && rulesFresh && tablesFresh {
		progress("done", "资源已是最新", 1, 1)
		return st, nil
	}

	if !csvFresh {
		progress("verify", "校验 CSV 快照包", 0, 0)
		if !zipMatches(resourceDir, "rawexd.zip", remote.RawEXD) {
			progress("rawexd", "下载 CSV 快照包", 0, 0)
			if err := u.downloadZip(ctx, resourceDir, "rawexd.zip", remote.RawEXD, true, false, zipProgress{
				stage:  "rawexd",
				dl:     "下载 CSV 快照包",
				verify: "校验 CSV 快照包",
				emit:   progress,
			}); err != nil {
				return st, err
			}
			st.DownloadedFiles++
			st.DownloadedBytes += remote.RawEXD.Size
			st.CSVUpdated = true
			st.CSVCount = remote.RawEXD.Count
			st.Updated = true
		}
		next.CSV = captureBundleStamp(filepath.Join(resourceDir, "rawexd.zip"), remote.RawEXD.SHA256)
	}

	metas := []struct {
		name string
		want BundleInfo
		done bool
		mark func()
	}{
		{"rules.json", remote.Rules, rulesFresh, func() { st.RulesUpdated = true }},
		{"tables.json", remote.Tables, tablesFresh, func() { st.TablesUpdated = true }},
	}
	for _, meta := range metas {
		if meta.done {
			continue
		}
		dst := filepath.Join(resourceDir, meta.name)
		progress("meta", "下载 "+meta.name, 0, 0)
		if err := u.downloadVerified(ctx, meta.name, dst, FileInfo{SHA256: meta.want.SHA256, Size: meta.want.Size}, nil); err != nil {
			return st, err
		}
		st.DownloadedFiles++
		st.DownloadedBytes += meta.want.Size
		st.Updated = true
		meta.mark()
	}

	if !fontFresh {
		progress("verify", "校验字体包", 0, 0)
		if bundleDirMatchesWithProgress(resourceDir, "font.zip", remote.Font, func(done, total int64) {
			progress("verify", "校验字体包", done, total)
		}) {
			// 包与解压目录都可信，只是还没留下指纹：记下来，下不为例。
			next.Font = captureFontStamp(resourceDir, remote)
		} else {
			// 字体包和内置词条一样在启动时准备好，避免开始汉化后才联网等待。
			// 这里失败只记录原因：纯文本汉化不依赖字体包，不该被一次网络故障挡住。
			downloaded, ferr := u.repairFontPack(ctx, resourceDir, remote.Font, progress)
			if ferr != nil {
				// 取消是用户动作，不是字体包的问题：原样返回，否则调用方会把
				// 「已取消」当成「字体准备失败」继续往下走。
				if ctx.Err() != nil {
					return st, ctx.Err()
				}
				st.FontError = ferr.Error()
				u.diag("字体包准备失败：%v", ferr)
			} else {
				st.FontUpdated = true
				st.Updated = true
				if downloaded {
					st.DownloadedFiles++
					st.DownloadedBytes += remote.Font.Size
				}
				next.Font = captureFontStamp(resourceDir, remote)
			}
		}
	}

	if err := writeManifest(resourceDir, remote); err != nil {
		return st, err
	}
	// 修复失败的模块保留旧记录（或空记录），下次启动只会单独重试这一项。
	writeVerifyStamp(resourceDir, next)
	if st.Updated {
		progress("done", "资源已更新", 1, 1)
	} else {
		progress("done", "资源已是最新", 1, 1)
	}
	return st, nil
}

// fileMatchesBundle 判断单个元数据文件是否与云端清单一致。
// rules.json 与 tables.json 都很小，每次重算哈希比维护指纹更省事，
// 也能发现同尺寸的原地篡改。
func fileMatchesBundle(path string, want BundleInfo) bool {
	if want.SHA256 == "" {
		return true
	}
	got, err := HashFile(path)
	return err == nil && got.SHA256 == want.SHA256 && (want.Size <= 0 || got.Size == want.Size)
}

// provisionLocal 只检查工作区里的资源是否齐全，绝不联网、也不改动任何文件。
// 本地开发时 resource/ 是唯一事实来源：改 CSV、换字体后重新构建即可生效。
func (u *Updater) provisionLocal(resourceDir string, progress ProgressFunc) (ResourceStatus, error) {
	var st ResourceStatus
	progress("verify", "校验本地资源", 0, 0)
	csvDir := filepath.Join(resourceDir, "rawexd")
	csvZip := filepath.Join(resourceDir, "rawexd.zip")
	if !dirExists(csvDir) {
		if stZip, err := os.Stat(csvZip); err != nil || stZip.IsDir() {
			return st, fmt.Errorf("本地开发构建不下载云端资源，但 %s 不存在", csvDir)
		}
	} else if entries, err := os.ReadDir(csvDir); err != nil || len(entries) == 0 {
		return st, fmt.Errorf("本地开发构建不下载云端资源，但 %s 为空或不可读", csvDir)
	}
	tablesPath := filepath.Join(resourceDir, "tables.json")
	data, err := os.ReadFile(tablesPath)
	if err != nil {
		return st, fmt.Errorf("本地开发构建不下载云端资源，但缺少 %s: %w", tablesPath, err)
	}
	if !json.Valid(data) {
		return st, fmt.Errorf("本地开发构建不下载云端资源，但 %s 不是合法 JSON", tablesPath)
	}
	if _, err := os.Stat(filepath.Join(resourceDir, "rules.json")); err != nil {
		return st, fmt.Errorf("本地开发构建不下载云端资源，但缺少 rules.json: %w", err)
	}
	progress("done", "使用本地资源", 1, 1)
	return st, nil
}

// EnsureFontPack 确认预编译字体包可用。启动同步已提前准备好，
// 这里只在写入字体前再确认一次（例如同步失败或目录被删除），本地完整时不联网。
func (u *Updater) EnsureFontPack(ctx context.Context, resourceDir string, progress ProgressFunc) error {
	if progress == nil {
		progress = func(string, string, int64, int64) {}
	}
	progress = throttleProgress(progress)

	if u.LocalOnly {
		fontDir := filepath.Join(resourceDir, "font")
		if !dirExists(fontDir) {
			return fmt.Errorf("本地开发构建不下载云端字体包，但 %s 不存在", fontDir)
		}
		return nil
	}

	remote, err := u.FetchManifest(ctx)
	if err != nil {
		return fmt.Errorf("获取云端资源清单失败: %w", err)
	}
	if remote.Font.SHA256 == "" {
		return errors.New("云端清单里没有字体包")
	}
	if bundleDirMatches(resourceDir, "font.zip", remote.Font) {
		refreshFontStamp(resourceDir, remote)
		return nil
	}
	if _, err := u.repairFontPack(ctx, resourceDir, remote.Font, progress); err != nil {
		return err
	}
	refreshFontStamp(resourceDir, remote)
	return nil
}

// refreshFontStamp 只更新字体这一项的指纹，词条记录保持原样，
// 免得因为一次字体补齐就让下次启动重验 28MB 的词条包。
// 没有旧记录时从空记录补写：空的词条记录本来就会被判为过期，没有副作用，
// 但不写的话下次同步要把 37MB 字体包重新完整哈希一遍。
func refreshFontStamp(resourceDir string, remote *Manifest) {
	var stamp verifyStamp
	if old := readVerifyStamp(resourceDir); old != nil {
		stamp = *old
	}
	stamp.Font = captureFontStamp(resourceDir, remote)
	writeVerifyStamp(resourceDir, stamp)
}

// repairFontPack 在字体包已被确认不完整后重新解压或下载，返回值表示是否真的下载了包。
func (u *Updater) repairFontPack(ctx context.Context, resourceDir string, want BundleInfo, progress ProgressFunc) (bool, error) {
	if want.SHA256 == "" {
		return false, nil
	}
	if zipMatches(resourceDir, "font.zip", want) {
		// 包本身可信，只是解压目录缺失或被改动：重新解压即可。
		progress("font", "解压字体包", 0, 0)
		if err := ExtractZipWithProgress(filepath.Join(resourceDir, "font.zip"), resourceDir, func(done, total int64) {
			progress("font", "解压字体包", done, total)
		}); err != nil {
			return false, fmt.Errorf("解压 font.zip 失败: %w", err)
		}
		return false, nil
	}
	progress("font", "下载字体包", 0, 0)
	if err := u.downloadZip(ctx, resourceDir, "font.zip", want, true, true, zipProgress{
		stage:   "font",
		dl:      "下载字体包",
		verify:  "校验字体包",
		extract: "解压字体包",
		emit:    progress,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// SyncTableDoc 只同步 tables.json，用于首次运行或表清单缺失时，
// 避免为了列出可汉化数据表去下载整个快照包。云端清单必须可获取，不做离线兜底。
func (u *Updater) SyncTableDoc(ctx context.Context, resourceDir string) (bool, error) {
	if u.LocalOnly {
		dst := filepath.Join(resourceDir, "tables.json")
		data, err := os.ReadFile(dst)
		if err != nil {
			return false, fmt.Errorf("本地开发构建不下载云端资源，但缺少 %s: %w", dst, err)
		}
		if !json.Valid(data) {
			return false, fmt.Errorf("本地开发构建不下载云端资源，但 %s 不是合法 JSON", dst)
		}
		return false, nil
	}
	if err := os.MkdirAll(resourceDir, 0o755); err != nil {
		return false, fmt.Errorf("创建资源目录失败: %w", err)
	}
	remote, err := u.FetchManifest(ctx)
	if err != nil {
		return false, fmt.Errorf("获取云端资源清单失败: %w", err)
	}
	dst := filepath.Join(resourceDir, "tables.json")
	if got, err := HashFile(dst); err == nil && got.SHA256 == remote.Tables.SHA256 &&
		(remote.Tables.Size <= 0 || got.Size == remote.Tables.Size) {
		return false, nil
	}
	if err := u.downloadVerified(ctx, "tables.json", dst, FileInfo{SHA256: remote.Tables.SHA256, Size: remote.Tables.Size}, nil); err != nil {
		return false, err
	}
	return true, nil
}

func shortHash(h string) string {
	if len(h) > 8 {
		return h[:8]
	}
	return h
}

type zipProgress struct {
	stage   string
	dl      string
	verify  string
	extract string
	emit    ProgressFunc
}

func (zp zipProgress) report(detail string, done, total int64) {
	if zp.emit != nil {
		zp.emit(zp.stage, detail, done, total)
	}
}

func (u *Updater) downloadZip(ctx context.Context, resourceDir, zipName string, want BundleInfo, keep, extract bool, zp zipProgress) error {
	var lastErr error
	for _, node := range u.nodes() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		url := strings.TrimRight(node, "/") + "/" + zipName
		nodeName := shortNodeName(node)
		u.diag("下载 %s：尝试节点 %s（模式=%s）", zipName, nodeName, u.modeLabel(url, false))
		tmp := filepath.Join(resourceDir, zipName+".part")
		if err := u.fetchToFile(ctx, u.httpClient(), url, tmp, func(done, total int64) {
			zp.report(zp.dl, done, total)
		}); err != nil {
			_ = os.Remove(tmp)
			u.diag("下载 %s：节点 %s 失败（%v）", zipName, nodeName, err)
			lastErr = err
			continue
		}
		zp.report(zp.verify, 0, 0)
		got, err := HashFile(tmp)
		if err != nil {
			lastErr = fmt.Errorf("计算 %s 哈希失败: %w", tmp, err)
			_ = os.Remove(tmp)
			continue
		}
		if got.SHA256 != want.SHA256 || (want.Size > 0 && got.Size != want.Size) {
			lastErr = fmt.Errorf("%s 校验失败（节点 %s，期望 SHA256=%s 大小=%d，实际 SHA256=%s 大小=%d）",
				zipName, node, shortHash(want.SHA256), want.Size, shortHash(got.SHA256), got.Size)
			u.diag("下载 %s：节点 %s 校验失败", zipName, nodeName)
			_ = os.Remove(tmp)
			continue
		}
		zipPath := tmp
		if keep {
			// 保留快照包，后续校验解压目录时作为可信来源。
			zipPath = filepath.Join(resourceDir, zipName)
			if err := os.Rename(tmp, zipPath); err != nil {
				lastErr = fmt.Errorf("保存 %s 失败: %w", zipName, err)
				_ = os.Remove(tmp)
				continue
			}
		}
		if extract {
			zp.report(zp.extract, 0, 0)
			if err := ExtractZipWithProgress(zipPath, resourceDir, func(done, total int64) {
				zp.report(zp.extract, done, total)
			}); err != nil {
				u.diag("下载 %s：节点 %s 解压失败（%v）", zipName, nodeName, err)
				lastErr = fmt.Errorf("解压 %s 失败: %w", zipName, err)
				_ = os.Remove(tmp)
				continue
			}
		}
		if !keep {
			_ = os.Remove(tmp)
		}
		u.diag("下载 %s：已从 %s 完成", zipName, nodeName)
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的下载节点")
	}
	return fmt.Errorf("下载 %s 失败: %w", zipName, lastErr)
}

func (u *Updater) downloadVerified(ctx context.Context, key, dst string, want FileInfo, progress func(done, total int64)) error {
	var lastErr error
	for _, node := range u.nodes() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		url := strings.TrimRight(node, "/") + "/" + strings.TrimLeft(key, "/")
		nodeName := shortNodeName(node)
		u.diag("下载 %s：尝试节点 %s（模式=%s）", key, nodeName, u.modeLabel(url, false))
		tmp := dst + ".part"
		if err := u.fetchToFile(ctx, u.httpClient(), url, tmp, progress); err != nil {
			_ = os.Remove(tmp)
			u.diag("下载 %s：节点 %s 失败（%v）", key, nodeName, err)
			lastErr = err
			continue
		}
		got, err := HashFile(tmp)
		if err != nil {
			lastErr = fmt.Errorf("计算 %s 哈希失败: %w", tmp, err)
			_ = os.Remove(tmp)
			continue
		}
		if got.SHA256 != want.SHA256 || (want.Size > 0 && got.Size != want.Size) {
			lastErr = fmt.Errorf("%s 校验失败（节点 %s，期望 SHA256=%s 大小=%d，实际 SHA256=%s 大小=%d）",
				key, node, shortHash(want.SHA256), want.Size, shortHash(got.SHA256), got.Size)
			u.diag("下载 %s：节点 %s 校验失败", key, nodeName)
			_ = os.Remove(tmp)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的下载节点")
	}
	return fmt.Errorf("下载 %s 失败: %w", key, lastErr)
}

const ioBufferSize = 4 * 1024 * 1024

var ioBufferPool = sync.Pool{
	New: func() any {
		b := make([]byte, ioBufferSize)
		return &b
	},
}

func getIOBuffer() *[]byte {
	return ioBufferPool.Get().(*[]byte)
}

func putIOBuffer(b *[]byte) {
	if b != nil && len(*b) == ioBufferSize {
		ioBufferPool.Put(b)
	}
}

func (u *Updater) fetchToFile(ctx context.Context, client *http.Client, url, dst string, progress func(done, total int64)) error {
	if client == nil {
		client = u.httpClient()
	}
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, url)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	total := resp.ContentLength
	done := int64(0)
	bufPtr := getIOBuffer()
	defer putIOBuffer(bufPtr)
	buf := *bufPtr

	stallTimer := time.AfterFunc(15*time.Second, func() {
		cancelStream()
	})
	defer stallTimer.Stop()

	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			stallTimer.Reset(15 * time.Second)
			if _, err := out.Write(buf[:n]); err != nil {
				_ = out.Close()
				return fmt.Errorf("写入文件 %s 失败: %w", dst, err)
			}
			done += int64(n)
			if progress != nil {
				progress(done, total)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = out.Close()
			if errors.Is(streamCtx.Err(), context.Canceled) && !errors.Is(ctx.Err(), context.Canceled) {
				return fmt.Errorf("下载节点传输停滞超时（15秒无响应）: %s", url)
			}
			return fmt.Errorf("读取下载流中断 (%s): %w", url, readErr)
		}
	}
	return out.Close()
}

func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// ReadLocalManifest 读取本地资源目录中的 manifest.json。
func ReadLocalManifest(resourceDir string) (*Manifest, error) {
	data, err := os.ReadFile(filepath.Join(resourceDir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// HasLocalResource 检查本地是否已有可运行的必要基础资源。
// manifest.json 只是同步元数据，本地开发构建本来就没有，不参与可用性判定。
func HasLocalResource(resourceDir string) bool {
	if _, err := os.Stat(filepath.Join(resourceDir, "tables.json")); err != nil {
		return false
	}
	if st, err := os.Stat(filepath.Join(resourceDir, "rawexd.zip")); err == nil && !st.IsDir() {
		return true
	}
	return dirExists(filepath.Join(resourceDir, "rawexd"))
}
