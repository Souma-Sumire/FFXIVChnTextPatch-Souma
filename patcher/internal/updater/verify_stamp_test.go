package updater

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func prepareStampTree(t *testing.T) (string, *Manifest) {
	t.Helper()
	root := t.TempDir()
	res := filepath.Join(root, "resource")
	if err := os.MkdirAll(res, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(res, "rawexd.zip"), []byte("zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(res, "rules.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(res, "tables.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	return res, &Manifest{
		RawEXD: BundleInfo{SHA256: "aa"},
		Rules:  BundleInfo{SHA256: "cc"},
		Tables: BundleInfo{SHA256: "dd"},
	}
}

// buildVerifyStamp 采集全部模块的指纹，供断言「当前状态是否被判定为就绪」。
func buildVerifyStamp(resourceDir string, remote *Manifest) verifyStamp {
	if remote == nil {
		return verifyStamp{}
	}
	return verifyStamp{
		CSV:  captureBundleStamp(filepath.Join(resourceDir, "rawexd.zip"), remote.RawEXD.SHA256),
		Font: captureFontStamp(resourceDir, remote),
	}
}

func TestVerifyStampMatches(t *testing.T) {
	res, remote := prepareStampTree(t)
	stamp := buildVerifyStamp(res, remote)
	if !stamp.csvMatches(res, remote) {
		t.Fatal("刚采集的指纹应当匹配")
	}

	writeVerifyStamp(res, stamp)
	loaded := readVerifyStamp(res)
	if loaded == nil || *loaded != stamp {
		t.Fatalf("指纹存取不一致: %+v", loaded)
	}

	other := *remote
	other.RawEXD.SHA256 = "zz"
	if stamp.csvMatches(res, &other) {
		t.Fatal("云端词条变化后不应匹配")
	}
}

func TestVerifyStampDetectsChanges(t *testing.T) {
	res, remote := prepareStampTree(t)

	// 快照包被替换（大小变化）
	stamp := buildVerifyStamp(res, remote)
	zipPath := filepath.Join(res, "rawexd.zip")
	if err := os.WriteFile(zipPath, []byte("zip-new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if stamp.csvMatches(res, remote) {
		t.Fatal("快照包大小变化后不应匹配")
	}

	// 同样大小的原地覆盖：只能靠修改时间发现
	stamp = buildVerifyStamp(res, remote)
	if err := os.WriteFile(zipPath, []byte("zip-alt"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(zipPath, future, future)
	if stamp.csvMatches(res, remote) {
		t.Fatal("快照包大小相同但修改时间变化后不应匹配")
	}

	// 快照包被删除
	stamp = buildVerifyStamp(res, remote)
	if err := os.Remove(zipPath); err != nil {
		t.Fatal(err)
	}
	if stamp.csvMatches(res, remote) {
		t.Fatal("快照包缺失后不应匹配")
	}
}

// 字体包同属启动同步资源，缺失或被改动都不能判成「就绪」；
// 同时词条记录不能被字体的变化带走。
func TestVerifyStampDetectsFontPackChanges(t *testing.T) {
	res, remote := prepareStampTree(t)
	remote.Font = BundleInfo{SHA256: "ff"}
	fontZip := filepath.Join(res, "font.zip")
	if err := os.WriteFile(fontZip, []byte("font-zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	fontDir := filepath.Join(res, "font")
	if err := os.MkdirAll(fontDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fontFile := filepath.Join(fontDir, "A.tex")
	if err := os.WriteFile(fontFile, []byte("tex"), 0o644); err != nil {
		t.Fatal(err)
	}

	stamp := buildVerifyStamp(res, remote)
	if !stamp.fontMatches(res, remote) {
		t.Fatal("字体包完整时应匹配")
	}

	// 包被替换（解压目录未动）
	if err := os.WriteFile(fontZip, []byte("font-zip-new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if stamp.fontMatches(res, remote) {
		t.Fatal("字体包变化后不应匹配")
	}
	if !stamp.csvMatches(res, remote) {
		t.Fatal("字体包变化不应影响词条记录")
	}

	// 缺一个贴图
	stamp = buildVerifyStamp(res, remote)
	if err := os.Remove(fontFile); err != nil {
		t.Fatal(err)
	}
	if stamp.fontMatches(res, remote) {
		t.Fatal("字体目录内容变化后不应匹配")
	}

	// 目录整个被删
	stamp = buildVerifyStamp(res, remote)
	if err := os.RemoveAll(fontDir); err != nil {
		t.Fatal(err)
	}
	if stamp.fontMatches(res, remote) {
		t.Fatal("字体目录缺失后不应匹配")
	}

	// 云端字体包更新
	stamp = buildVerifyStamp(res, remote)
	other := *remote
	other.Font.SHA256 = "gg"
	if stamp.fontMatches(res, &other) {
		t.Fatal("云端字体包变化后不应匹配")
	}
	if !stamp.csvMatches(res, &other) {
		t.Fatal("云端字体包变化不应影响词条记录")
	}

	// 云端没有字体包时这一项无需准备
	empty := *remote
	empty.Font = BundleInfo{}
	if !stamp.fontMatches(res, &empty) {
		t.Fatal("云端无字体包时应视为就绪")
	}
}

func TestScanTreeStampMissingDir(t *testing.T) {
	root := t.TempDir()
	if _, ok := scanTreeStamp(filepath.Join(root, "absent")); ok {
		t.Fatal("目录不存在时应返回 false")
	}
	if s, ok := scanTreeStamp(root); !ok || s.Files != 0 {
		t.Fatalf("空目录应视为存在且无文件: %+v ok=%v", s, ok)
	}
}

// 规则与表清单每次重算哈希，损坏、缺失或云端变更都要能发现。
func TestFileMatchesBundleDetectsCorruption(t *testing.T) {
	dir := t.TempDir()
	rulesPath := filepath.Join(dir, "rules.json")
	if err := os.WriteFile(rulesPath, []byte("good-rules"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := bundleOfText("good-rules")
	if !fileMatchesBundle(rulesPath, want) {
		t.Fatal("内容一致时应判定就绪")
	}
	// 同尺寸原地覆盖也要靠哈希发现
	if err := os.WriteFile(rulesPath, []byte("evil-rules"), 0o644); err != nil {
		t.Fatal(err)
	}
	if fileMatchesBundle(rulesPath, want) {
		t.Fatal("内容被篡改后不应判定就绪")
	}
	if err := os.Remove(rulesPath); err != nil {
		t.Fatal(err)
	}
	if fileMatchesBundle(rulesPath, want) {
		t.Fatal("文件缺失后不应判定就绪")
	}
}
