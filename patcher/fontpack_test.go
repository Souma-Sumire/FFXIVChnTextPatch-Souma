package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"

	"github.com/Souma-Sumire/FFXIVChnTextPatch-Souma/patcher/internal/updater"
)

func writeFontZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(out)
	for name, content := range files {
		fw, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

// 解压到一半失败会留下部分新文件：只看目录里有没有 .tex 会把它当成完整字体包，
// 写进客户端就是乱码。这里要求内容与 font.zip 逐文件一致。
func TestFontPackIntactDetectsPartialExtract(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "font.zip")
	writeFontZip(t, zipPath, map[string]string{
		"font/A.fdt": "font-a",
		"font/B.tex": "font-b",
	})
	if err := updater.ExtractZip(zipPath, dir); err != nil {
		t.Fatal(err)
	}

	app := &App{updater: &updater.Updater{}}
	if !app.fontPackIntact(dir) {
		t.Fatal("完整字体包应判定就绪")
	}

	// 同尺寸不同内容（被旧版本文件覆盖）
	if err := os.WriteFile(filepath.Join(dir, "font", "B.tex"), []byte("font-c"), 0o644); err != nil {
		t.Fatal(err)
	}
	if app.fontPackIntact(dir) {
		t.Fatal("字体文件内容与包内不符时不应判定就绪")
	}

	// 少一个非贴图文件：目录里还有 .tex，只能靠逐文件核对发现
	if err := updater.ExtractZip(zipPath, dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "font", "A.fdt")); err != nil {
		t.Fatal(err)
	}
	if app.fontPackIntact(dir) {
		t.Fatal("字体目录缺少包内文件时不应判定就绪")
	}

	// 没有 font.zip 就无法对账，按未就绪处理，交给统一补齐流程
	if err := updater.ExtractZip(zipPath, dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(zipPath); err != nil {
		t.Fatal(err)
	}
	if app.fontPackIntact(dir) {
		t.Fatal("缺少 font.zip 时不应判定就绪")
	}

	// 本地开发构建的 resource/ 由开发者维护，没有包可对账
	localApp := &App{updater: &updater.Updater{LocalOnly: true}}
	if !localApp.fontPackIntact(dir) {
		t.Fatal("本地开发构建只要有贴图就应判定就绪")
	}
}
