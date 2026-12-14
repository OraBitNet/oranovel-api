package storage

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalDriverProbeLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	drv, err := NewLocal(dir)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	if err := Probe(context.Background(), drv); err != nil {
		t.Fatalf("Probe(可写目录) 不应失败: %v", err)
	}
	// 探测留下的临时文件必须清理干净。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".probe-") {
			t.Fatalf("探测残留临时文件: %s", e.Name())
		}
	}
}

func TestLocalDriverProbeFailsOnRemovedRoot(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "uploads")
	drv, err := NewLocal(sub)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	// 根目录被删除后，创建临时文件会失败（Unix）或权限校验失败。
	if err := os.RemoveAll(sub); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Skipf("无法收紧权限，跳过: %v", err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }()
	if err := Probe(context.Background(), drv); err == nil {
		t.Fatal("根目录不存在且父目录不可写时 Probe 应失败")
	}
}

func TestProbeSkipsDriversWithoutProber(t *testing.T) {
	// 未实现 Prober 的驱动应视为无需探测，而不是报错。
	if err := Probe(context.Background(), noTargetDriver{}); err != nil {
		t.Fatalf("Probe(未实现 Prober) 不应报错: %v", err)
	}
	if err := Probe(context.Background(), nil); err != nil {
		t.Fatalf("Probe(nil) 不应报错: %v", err)
	}
}

// noTargetDriver 只实现 Driver 的最小集合，用于验证回落分支。
type noTargetDriver struct{}

func (noTargetDriver) Put(context.Context, string, io.Reader, int64, string) error { return nil }
func (noTargetDriver) Open(context.Context, string) (io.ReadCloser, ObjectInfo, error) {
	return nil, ObjectInfo{}, ErrNotFound
}
func (noTargetDriver) Delete(context.Context, string) error { return nil }
func (noTargetDriver) Exists(context.Context, string) bool  { return false }
func (noTargetDriver) Name() string                         { return "fake" }
