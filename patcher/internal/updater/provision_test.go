package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockNode struct {
	srv         *httptest.Server
	manifest    Manifest
	zipData     []byte
	fontZipData []byte
	files       map[string]string
	hits        atomic.Int64
}

func newMockNode(t *testing.T, files, zipFiles map[string]string) *mockNode {
	t.Helper()
	m := &mockNode{files: files}
	if zipFiles == nil {
		zipFiles = map[string]string{}
	}
	m.zipData = buildTestZip(t, zipFiles)
	m.manifest = Manifest{
		GeneratedAt: "2026-10-29T06:00:00Z",
		RawEXD:      bundleOfBytes(m.zipData, len(zipFiles)),
		Rules:       bundleOfText(files["rules.json"]),
		Tables:      bundleOfText(files["tables.json"]),
	}
	// 文件里带了 font/ 条目就顺带提供一个字体包，供启动同步下载字体包的测试使用。
	fontFiles := map[string]string{}
	for key, content := range files {
		if strings.HasPrefix(key, "font/") {
			fontFiles[key] = content
		}
	}
	if len(fontFiles) > 0 {
		m.fontZipData = buildTestZip(t, fontFiles)
		m.manifest.Font = bundleOfBytes(m.fontZipData, len(fontFiles))
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func bundleOfBytes(data []byte, count int) BundleInfo {
	sum := sha256.Sum256(data)
	return BundleInfo{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)), Count: count}
}

func bundleOfText(content string) BundleInfo {
	sum := sha256.Sum256([]byte(content))
	return BundleInfo{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(content))}
}

func (m *mockNode) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/resource/manifest.json" {
		m.hits.Add(1)
	}
	switch {
	case r.URL.Path == "/resource/manifest.json":
		_ = json.NewEncoder(w).Encode(m.manifest)
	case r.URL.Path == "/resource/rawexd.zip":
		_, _ = w.Write(m.zipData)
	case r.URL.Path == "/resource/font.zip":
		if len(m.fontZipData) == 0 {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(m.fontZipData)
	case len(r.URL.Path) > len("/resource/"):
		key := r.URL.Path[len("/resource/"):]
		content, ok := m.files[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(content))
	default:
		http.NotFound(w, r)
	}
}

func (m *mockNode) updater() *Updater {
	return &Updater{HTTP: m.srv.Client(), Nodes: []string{m.srv.URL + "/resource/"}}
}

func provisionFixture(t *testing.T) (*mockNode, map[string]string) {
	t.Helper()
	files := map[string]string{
		"rules.json":  `{"specialWord":{}}`,
		"tables.json": `{"folders":{},"tables":{},"files":[]}`,
	}
	zipFiles := map[string]string{
		"rawexd/A.csv":       "csv-a",
		"rawexd/quest/B.csv": "csv-b",
	}
	return newMockNode(t, files, zipFiles), files
}

func TestProvisionDownloadsFullResource(t *testing.T) {
	node, files := provisionFixture(t)
	dir := t.TempDir()

	status, err := node.updater().Provision(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if !status.Updated {
		t.Fatalf("首次应下载资源: %+v", status)
	}
	for key, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(key)))
		if err != nil {
			t.Fatalf("缺少 %s: %v", key, err)
		}
		if string(got) != want {
			t.Fatalf("%s 内容不一致: %q", key, got)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "rawexd.zip")); err != nil {
		t.Fatalf("应保存 rawexd.zip: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "rawexd")); !os.IsNotExist(err) {
		t.Fatalf("内置词条直接从 rawexd.zip 读取，不应解压出 rawexd 目录: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); err != nil {
		t.Fatal("应写入 manifest.json")
	}
}

func TestProvisionSkipsWhenUpToDate(t *testing.T) {
	node, _ := provisionFixture(t)
	dir := t.TempDir()
	if _, err := node.updater().Provision(context.Background(), dir, nil); err != nil {
		t.Fatal(err)
	}
	before := node.hits.Load()

	status, err := node.updater().Provision(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if status.Updated {
		t.Fatalf("资源已是最新时不应更新: %+v", status)
	}
	if got := node.hits.Load(); got != before {
		t.Fatalf("已是最新时不应下载文件，新增请求 %d", got-before)
	}
}

func TestProvisionRepairsMissingFile(t *testing.T) {
	node, _ := provisionFixture(t)
	dir := t.TempDir()
	if _, err := node.updater().Provision(context.Background(), dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "rules.json")); err != nil {
		t.Fatal(err)
	}

	status, err := node.updater().Provision(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if !status.Updated {
		t.Fatalf("缺失文件应触发修复: %+v", status)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "rules.json")); err != nil || string(data) != `{"specialWord":{}}` {
		t.Fatalf("rules.json 未修复: %v %q", err, data)
	}
}

// 不支持离线使用：即使本地资源完整，拿不到云端清单也必须报错。
func TestProvisionOfflineWithLocalResourceFails(t *testing.T) {
	node, _ := provisionFixture(t)
	dir := t.TempDir()
	if _, err := node.updater().Provision(context.Background(), dir, nil); err != nil {
		t.Fatal(err)
	}

	offline := &Updater{
		HTTP:  node.updater().HTTP,
		Nodes: []string{"http://127.0.0.1:1/resource/"},
	}
	if _, err := offline.Provision(context.Background(), dir, nil); err == nil {
		t.Fatal("无法获取云端清单时应返回错误，不能继续使用本地资源")
	}
}

func TestProvisionOfflineWithoutLocalResource(t *testing.T) {
	offline := &Updater{Nodes: []string{"http://127.0.0.1:1/resource/"}}
	if _, err := offline.Provision(context.Background(), t.TempDir(), nil); err == nil {
		t.Fatal("无本地资源且网络不可用时应返回错误")
	}
}

// 本地开发构建只校验工作区资源，绝不发网络请求，也不写入任何文件。
func TestProvisionLocalOnlyValidatesWithoutNetwork(t *testing.T) {
	dir := t.TempDir()
	u := &Updater{LocalOnly: true, Nodes: []string{"http://127.0.0.1:1/resource/"}}

	if _, err := u.Provision(context.Background(), dir, nil); err == nil {
		t.Fatal("缺少 rawexd 时应返回错误")
	}
	if err := os.MkdirAll(filepath.Join(dir, "rawexd", "quest"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rawexd", "quest", "A.csv"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tables.json"), []byte(`{"files":["quest/A"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rules.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}

	status, err := u.Provision(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("本地资源完整时不应失败: %v", err)
	}
	if status.Updated || status.DownloadedFiles != 0 {
		t.Fatalf("本地开发构建不应下载或改动资源: %+v", status)
	}
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); !os.IsNotExist(err) {
		t.Fatalf("本地开发构建不应写 manifest.json: %v", err)
	}
}

func TestSyncTableDocLocalOnly(t *testing.T) {
	dir := t.TempDir()
	u := &Updater{LocalOnly: true}
	if _, err := u.SyncTableDoc(context.Background(), dir); err == nil {
		t.Fatal("缺少 tables.json 时应返回错误")
	}
	if err := os.WriteFile(filepath.Join(dir, "tables.json"), []byte(`{"files":["A"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	updated, err := u.SyncTableDoc(context.Background(), dir)
	if err != nil || updated {
		t.Fatalf("本地 tables.json 可用时应直接返回: updated=%v err=%v", updated, err)
	}
}

func TestEnsureFontPackLocalOnly(t *testing.T) {
	dir := t.TempDir()
	u := &Updater{LocalOnly: true, Nodes: []string{"http://127.0.0.1:1/resource/"}}
	if err := u.EnsureFontPack(context.Background(), dir, nil); err == nil {
		t.Fatal("缺少 font 目录时应返回错误")
	}
	if err := os.MkdirAll(filepath.Join(dir, "font"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := u.EnsureFontPack(context.Background(), dir, nil); err != nil {
		t.Fatalf("本地 font 目录存在时不应联网: %v", err)
	}
}

// manifest.json 只是同步元数据；本地开发构建没有它，内置词条同样可用。
func TestHasLocalResourceWithoutManifest(t *testing.T) {
	dir := t.TempDir()
	if HasLocalResource(dir) {
		t.Fatal("空目录不应判定为可用")
	}
	if err := os.WriteFile(filepath.Join(dir, "tables.json"), []byte(`{"files":["A"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "rawexd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !HasLocalResource(dir) {
		t.Fatal("rawexd 与 tables.json 齐全时应判定为可用")
	}

	dirZip := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirZip, "tables.json"), []byte(`{"files":["A"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirZip, "rawexd.zip"), []byte("zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !HasLocalResource(dirZip) {
		t.Fatal("rawexd.zip 与 tables.json 齐全时应判定为可用")
	}
}

// 字体包与内置词条在同一次启动同步里提前下载，不再等开始汉化。
func TestProvisionDownloadsFontPack(t *testing.T) {
	files := map[string]string{
		"rules.json":  `{"specialWord":{}}`,
		"tables.json": `{"folders":{},"tables":{},"files":[]}`,
		"font/A.fdt":  "font-a",
		"font/B.tex":  "font-b",
	}
	node := newMockNode(t, files, map[string]string{"rawexd/A.csv": "csv-a"})
	dir := t.TempDir()

	status, err := node.updater().Provision(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if !status.FontUpdated || status.FontError != "" {
		t.Fatalf("首次同步应准备好字体包: %+v", status)
	}
	for key, want := range map[string]string{"font/A.fdt": "font-a", "font/B.tex": "font-b"} {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(key)))
		if err != nil || string(got) != want {
			t.Fatalf("%s 内容不正确: %v %q", key, err, got)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "font.zip")); err != nil {
		t.Fatal("应保留 font.zip 作为可信来源")
	}

	// 已是最新时连字体包指纹一起跳过，不再发请求。
	before := node.hits.Load()
	status, err = node.updater().Provision(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if status.Updated {
		t.Fatalf("资源已是最新时不应更新: %+v", status)
	}
	if node.hits.Load() != before {
		t.Fatalf("已校验通过时不应重新下载，新增请求 %d", node.hits.Load()-before)
	}

	// 写入前的确认不再联网。
	if err := node.updater().EnsureFontPack(context.Background(), dir, nil); err != nil {
		t.Fatal(err)
	}
	if node.hits.Load() != before {
		t.Fatalf("字体包完整时不应重新下载，新增请求 %d", node.hits.Load()-before)
	}
}

// 不勾选替换字体、或字体来源是自定义方案时，不下载也不需要校验字体包。
func TestProvisionSkipsFontPackWhenNotNeeded(t *testing.T) {
	files := map[string]string{
		"rules.json":  `{"specialWord":{}}`,
		"tables.json": `{"folders":{},"tables":{},"files":[]}`,
		"font/A.fdt":  "font-a",
	}
	node := newMockNode(t, files, map[string]string{"rawexd/A.csv": "csv-a"})
	dir := t.TempDir()

	status, err := node.updater().Provision(context.Background(), dir, nil, SkipFontPack())
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if status.FontUpdated || status.FontError != "" {
		t.Fatalf("不需要字体时不应处理字体包: %+v", status)
	}
	if _, err := os.Stat(filepath.Join(dir, "font.zip")); !os.IsNotExist(err) {
		t.Fatalf("不需要字体时不应下载字体包: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "rawexd.zip")); err != nil {
		t.Fatalf("词条仍应同步: %v", err)
	}

	// 之后真的要用字体了，下一次同步补上。
	status, err = node.updater().Provision(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if !status.FontUpdated {
		t.Fatalf("需要字体时应补齐: %+v", status)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "font", "A.fdt")); err != nil || string(got) != "font-a" {
		t.Fatalf("字体包未补齐: %v %q", err, got)
	}
}

// 词条与字体各自判断：词条更新只重下词条、完全不碰字体；字体更新也不重下词条。
func TestProvisionUpdatesModulesIndependently(t *testing.T) {
	files := map[string]string{
		"rules.json":  `{"specialWord":{}}`,
		"tables.json": `{"folders":{},"tables":{},"files":[]}`,
		"font/A.fdt":  "font-a",
		"font/B.tex":  "font-b",
	}
	node := newMockNode(t, files, map[string]string{"rawexd/A.csv": "csv-a"})
	dir := t.TempDir()
	if _, err := node.updater().Provision(context.Background(), dir, nil); err != nil {
		t.Fatal(err)
	}

	// 云端词条更新，字体不变：只下载 rawexd.zip，字体连校验都不做。
	node.zipData = buildTestZip(t, map[string]string{"rawexd/A.csv": "csv-a2"})
	node.manifest.RawEXD = bundleOfBytes(node.zipData, 1)
	var csvDetails []string
	before := node.hits.Load()
	status, err := node.updater().Provision(context.Background(), dir, func(stage, detail string, done, total int64) {
		csvDetails = append(csvDetails, detail)
	})
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if !status.CSVUpdated || status.FontUpdated {
		t.Fatalf("只应更新词条: %+v", status)
	}
	if got := node.hits.Load() - before; got != 1 {
		t.Fatalf("只应下载词条包，新增请求 %d", got)
	}
	for _, detail := range csvDetails {
		if strings.Contains(detail, "字体") {
			t.Fatalf("词条更新不应校验或下载字体，实际阶段: %v", csvDetails)
		}
	}

	// 云端字体更新，词条不变：只下载 font.zip，词条包不重新校验。
	node.fontZipData = buildTestZip(t, map[string]string{"font/A.fdt": "font-a2", "font/B.tex": "font-b2"})
	node.manifest.Font = bundleOfBytes(node.fontZipData, 2)
	var fontDetails []string
	before = node.hits.Load()
	status, err = node.updater().Provision(context.Background(), dir, func(stage, detail string, done, total int64) {
		fontDetails = append(fontDetails, detail)
	})
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if !status.FontUpdated || status.CSVUpdated {
		t.Fatalf("只应更新字体: %+v", status)
	}
	if got := node.hits.Load() - before; got != 1 {
		t.Fatalf("只应下载字体包，新增请求 %d", got)
	}
	for _, detail := range fontDetails {
		if strings.Contains(detail, "CSV") {
			t.Fatalf("字体更新不应校验或下载词条，实际阶段: %v", fontDetails)
		}
	}
	if got, err := os.ReadFile(filepath.Join(dir, "font", "A.fdt")); err != nil || string(got) != "font-a2" {
		t.Fatalf("字体包未更新: %v %q", err, got)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "rawexd.zip")); err != nil || !bytes.Equal(got, node.zipData) {
		t.Fatalf("词条包不应被改动: %v", err)
	}
}

// 字体包下载失败只记录错误，不能让纯文本汉化也联不上网就停摆。
func TestProvisionFontFailureDoesNotBlockText(t *testing.T) {
	files := map[string]string{
		"rules.json":  `{"specialWord":{}}`,
		"tables.json": `{"folders":{},"tables":{},"files":[]}`,
		"font/A.fdt":  "font-a",
	}
	node := newMockNode(t, files, map[string]string{"rawexd/A.csv": "csv-a"})
	fontZip := node.fontZipData
	node.fontZipData = nil
	dir := t.TempDir()

	status, err := node.updater().Provision(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("字体包失败不应让整个同步失败: %v", err)
	}
	if status.FontError == "" || status.FontUpdated {
		t.Fatalf("字体包失败时应记录原因: %+v", status)
	}
	if _, err := os.Stat(filepath.Join(dir, "rawexd.zip")); err != nil {
		t.Fatalf("词条仍应同步完成: %v", err)
	}

	// 指纹不完整，下次启动仍会重试字体包，而不是判定资源已最新。
	before := node.hits.Load()
	status, err = node.updater().Provision(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if status.FontError == "" {
		t.Fatalf("字体包缺失时应继续重试: %+v", status)
	}
	if node.hits.Load() <= before {
		t.Fatal("上次未准备好的字体包不应被指纹跳过")
	}

	node.fontZipData = fontZip
	status, err = node.updater().Provision(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if !status.FontUpdated || status.FontError != "" {
		t.Fatalf("字体包可下载后应补齐: %+v", status)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "font", "A.fdt")); err != nil || string(got) != "font-a" {
		t.Fatalf("字体包未补齐: %v %q", err, got)
	}
}

// 字体包被删或被改动后，下次启动同步应直接修复，不能靠「资源已是最新」跳过。
func TestProvisionRepairsMissingFontPack(t *testing.T) {
	files := map[string]string{
		"rules.json":  `{"specialWord":{}}`,
		"tables.json": `{"folders":{},"tables":{},"files":[]}`,
		"font/A.fdt":  "font-a",
		"font/B.tex":  "font-b",
	}
	node := newMockNode(t, files, map[string]string{"rawexd/A.csv": "csv-a"})
	dir := t.TempDir()
	if _, err := node.updater().Provision(context.Background(), dir, nil); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(filepath.Join(dir, "font")); err != nil {
		t.Fatal(err)
	}
	status, err := node.updater().Provision(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if !status.Updated || !status.FontUpdated {
		t.Fatalf("字体目录缺失时应重新解压: %+v", status)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "font", "B.tex")); err != nil || string(got) != "font-b" {
		t.Fatalf("字体包未修复: %v %q", err, got)
	}
}

func TestProvisionAndFontPackReportVerifyAndExtractProgress(t *testing.T) {
	files := map[string]string{
		"rules.json":  `{"specialWord":{}}`,
		"tables.json": `{"folders":{},"tables":{},"files":[]}`,
		"font/A.fdt":  "font-a",
		"font/B.tex":  "font-b",
	}
	node := newMockNode(t, files, map[string]string{
		"rawexd/A.csv": "csv-a",
		"rawexd/B.csv": "csv-b",
	})
	dir := t.TempDir()

	var details []string
	var sawFontExtractTotal bool
	status, err := node.updater().Provision(context.Background(), dir, func(stage, detail string, done, total int64) {
		details = append(details, detail)
		if detail == "解压字体包" && total > 0 && done == total {
			sawFontExtractTotal = true
		}
	})
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if status.CSVCount != 2 || !status.CSVUpdated || !status.RulesUpdated || !status.TablesUpdated || !status.FontUpdated {
		t.Fatalf("状态字段不符合预期: %+v", status)
	}
	for _, want := range []string{"下载 CSV 快照包", "校验 CSV 快照包", "下载字体包", "校验字体包", "解压字体包"} {
		found := false
		for _, got := range details {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Provision 缺少阶段 %q，实际序列: %v", want, details)
		}
	}
	for _, got := range details {
		if got == "解压 CSV 文件" {
			t.Fatalf("内置词条免解压，不应报告阶段 %q，实际序列: %v", got, details)
		}
	}
	if !sawFontExtractTotal {
		t.Fatalf("解压字体包未报告完成总量，实际序列: %v", details)
	}

	// 字体贴图被删后，写入前的确认只重新解压、不重新下载。
	if err := os.Remove(filepath.Join(dir, "font", "A.fdt")); err != nil {
		t.Fatal(err)
	}
	var repairDetails []string
	if err := node.updater().EnsureFontPack(context.Background(), dir, func(stage, detail string, done, total int64) {
		repairDetails = append(repairDetails, detail)
	}); err != nil {
		t.Fatalf("EnsureFontPack 失败: %v", err)
	}
	foundExtract := false
	for _, got := range repairDetails {
		if got == "解压字体包" {
			foundExtract = true
		}
	}
	if !foundExtract {
		t.Fatalf("字体目录被改动时应重新解压，实际序列: %v", repairDetails)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "font", "A.fdt")); err != nil || string(got) != "font-a" {
		t.Fatalf("字体贴图未修复: %v %q", err, got)
	}
}

// 字体下载期间用户点取消，取消必须原样返回，不能被当成字体包故障吞掉。
func TestProvisionCancelsDuringFontDownload(t *testing.T) {
	csvZip := buildTestZip(t, map[string]string{"rawexd/A.csv": "csv-a"})
	fontZip := buildTestZip(t, map[string]string{"font/A.fdt": "font-a"})
	fontStarted := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/resource/manifest.json":
			_ = json.NewEncoder(w).Encode(Manifest{
				GeneratedAt: "2026-10-29T06:00:00Z",
				RawEXD:      bundleOfBytes(csvZip, 1),
				Rules:       bundleOfText(`{"specialWord":{}}`),
				Tables:      bundleOfText(`{"folders":{},"tables":{},"files":[]}`),
				Font:        bundleOfBytes(fontZip, 1),
			})
		case "/resource/rawexd.zip":
			_, _ = w.Write(csvZip)
		case "/resource/rules.json":
			_, _ = io.WriteString(w, `{"specialWord":{}}`)
		case "/resource/tables.json":
			_, _ = io.WriteString(w, `{"folders":{},"tables":{},"files":[]}`)
		case "/resource/font.zip":
			once.Do(func() { close(fontStarted) })
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := &Updater{HTTP: srv.Client(), Nodes: []string{srv.URL + "/resource/"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := u.Provision(ctx, t.TempDir(), nil)
		done <- err
	}()

	select {
	case <-fontStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("未开始下载字体包")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消应原样返回，实际为: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("取消后 Provision 未返回")
	}
}

// 云端清单里没有字体包时不算「补齐了字体包」。
func TestProvisionWithoutRemoteFontSkipsFont(t *testing.T) {
	files := map[string]string{
		"rules.json":  `{"specialWord":{}}`,
		"tables.json": `{"folders":{},"tables":{},"files":[]}`,
	}
	node := newMockNode(t, files, map[string]string{"rawexd/A.csv": "csv-a"})
	status, err := node.updater().Provision(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatalf("Provision 失败: %v", err)
	}
	if status.FontUpdated || status.FontError != "" {
		t.Fatalf("云端没有字体包时不应报告字体更新: %+v", status)
	}
}

// 启动同步失败后由 EnsureFontPack 补好字体时，本地可能还没有 .verify.json。
// 这次补齐要留下字体指纹，否则紧接着的资源同步会把整个字体包重新完整哈希一遍。
func TestEnsureFontPackWritesStampWithoutExistingRecord(t *testing.T) {
	files := map[string]string{
		"rules.json":  `{"specialWord":{}}`,
		"tables.json": `{"folders":{},"tables":{},"files":[]}`,
		"font/A.fdt":  "font-a",
		"font/B.tex":  "font-b",
	}
	node := newMockNode(t, files, map[string]string{"rawexd/A.csv": "csv-a"})
	dir := t.TempDir()
	if err := node.updater().EnsureFontPack(context.Background(), dir, nil); err != nil {
		t.Fatal(err)
	}
	stamp := readVerifyStamp(dir)
	if stamp == nil {
		t.Fatal("没有旧指纹时补齐字体包应补写记录")
	}
	if stamp.Font.Hash != node.manifest.Font.SHA256 || stamp.Font.Dir.Files == 0 {
		t.Fatalf("字体指纹不完整: %+v", stamp.Font)
	}
	if !stamp.fontMatches(dir, &node.manifest) {
		t.Fatal("补写的字体指纹应判定为就绪")
	}
	// 词条包这时还没下，空的词条记录仍会被判为过期，不影响下次同步校验词条。
	if stamp.csvMatches(dir, &node.manifest) {
		t.Fatal("没有词条包时不应判定词条已校验")
	}
}
