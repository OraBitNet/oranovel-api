package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

// makeTarGz 构造只含 jio 的 tar.gz。
func makeTarGz(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	body := []byte("#!/bin/sh\necho hi\n")
	if err := tw.WriteHeader(&tar.Header{
		Name: "jio-1.2.0-linux-amd64/jio", Mode: 0o755,
		Size: int64(len(body)), Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExtractBinaryFromTarGz(t *testing.T) {
	dir := t.TempDir()
	got, cleanup, err := extractBinary(makeTarGz(t, dir, "pkg.tar.gz"), dir)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("解出内容 = %q", body)
	}
	// 清理后不应残留临时文件。
	cleanup()
	if _, err := os.Stat(got); !os.IsNotExist(err) {
		t.Fatalf("cleanup 后文件仍存在: %s", got)
	}
}

func TestExtractBinaryFromZip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pkg.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("jio.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("MZ-fake")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	got, cleanup, err := extractBinary(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	body, _ := os.ReadFile(got)
	if string(body) != "MZ-fake" {
		t.Fatalf("解出内容 = %q", body)
	}
}

func TestExtractBinaryRejectsUnknownFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pkg.dmg")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractBinary(path, dir); err == nil {
		t.Fatal("未知格式应报错")
	}
}

func TestExtractBinaryMissingEntry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "empty.tar.gz")
	f, _ := os.Create(path)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0o644, Size: 4, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write([]byte("read"))
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	if _, _, err := extractBinary(path, dir); err == nil {
		t.Fatal("归档里没有服务二进制时应报错")
	}
}

func TestIsJioBinary(t *testing.T) {
	// 新名字与旧名字都认：升级包可能来自迁移前的版本。
	for _, name := range []string{"oranovel", "oranovel.exe", "pkg/oranovel", `pkg\oranovel.exe`, "jio", "pkg/jio"} {
		if !isJioBinary(name) {
			t.Errorf("%q 应识别为服务二进制", name)
		}
	}
	for _, name := range []string{"oranovel-worker", "README.md", "oranovel.tar.gz"} {
		if isJioBinary(name) {
			t.Errorf("%q 不应识别为服务二进制", name)
		}
	}
}
