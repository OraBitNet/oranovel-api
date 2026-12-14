package storage

import (
	"context"
	"errors"
	"io"
	"testing"
)

// fakeDriver 是一个只有名字的驱动，用于验证解析器的切换行为。
type fakeDriver struct {
	name string
}

func (d *fakeDriver) Put(context.Context, string, io.Reader, int64, string) error { return nil }
func (d *fakeDriver) Open(context.Context, string) (io.ReadCloser, ObjectInfo, error) {
	return nil, ObjectInfo{}, ErrNotFound
}
func (d *fakeDriver) Delete(context.Context, string) error { return nil }
func (d *fakeDriver) Exists(context.Context, string) bool  { return false }
func (d *fakeDriver) Name() string                         { return d.name }

func TestResolverReloadSwapsDrivers(t *testing.T) {
	driver := "local"
	res := NewResolver(func() PrivateConfig { return PrivateConfig{Driver: driver} })
	res.Seed(&fakeDriver{name: "local-1"}, nil, "")

	if got := res.Private().Name(); got != "local-1" {
		t.Fatalf("Seed 后私有驱动 = %q，期望 local-1", got)
	}

	var built []string
	res.SetBuilders(
		func(PrivateConfig) (Driver, error) { return &fakeDriver{name: "private-" + driver}, nil },
		func(PrivateConfig) (Driver, string, error) {
			return &fakeDriver{name: "public-" + driver}, "/cdn", nil
		},
	)
	built = append(built, driver)

	driver = "s3"
	if err := res.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	priv, pub := res.Private(), mustPublic(t, res)
	if priv.Name() != "private-s3" || pub.Name() != "public-s3" {
		t.Fatalf("Reload 后驱动 = %q/%q，期望 private-s3/public-s3", priv.Name(), pub.Name())
	}
	if _, prefix := res.Public(); prefix != "/cdn" {
		t.Fatalf("公开前缀 = %q，期望 /cdn", prefix)
	}
}

func TestResolverKeepsOldDriverWhenBuildFails(t *testing.T) {
	res := NewResolver(func() PrivateConfig { return PrivateConfig{Driver: "s3"} })
	res.Seed(&fakeDriver{name: "good"}, nil, "")
	res.SetBuilders(
		func(PrivateConfig) (Driver, error) { return nil, errors.New("凭据无效") },
		nil,
	)
	if err := res.Reload(); err == nil {
		t.Fatal("构建失败时 Reload 应返回错误")
	}
	// 失败后仍保留上一组驱动：一次笔误不能把封面/附件能力整个打挂。
	if got := res.Private(); got == nil || got.Name() != "good" {
		t.Fatalf("构建失败后驱动被清空或替换: %v", got)
	}
}

func TestResolverNilIsSafe(t *testing.T) {
	var res *Resolver
	if res.Private() != nil {
		t.Fatal("nil 解析器应返回 nil 驱动")
	}
	drv, prefix := res.Public()
	if drv != nil || prefix != "" {
		t.Fatalf("nil 解析器公开驱动应为空: %v %q", drv, prefix)
	}
	if err := res.Reload(); err != nil {
		t.Fatalf("nil 解析器 Reload 应无操作: %v", err)
	}
}

// 另一个进程（worker）改完存储配置后，本进程不重启也必须跟上。
func TestResolverAutoReload(t *testing.T) {
	driver := "local"
	res := NewResolver(func() PrivateConfig { return PrivateConfig{Driver: driver} })
	res.Seed(&fakeDriver{name: "seed"}, nil, "")
	builds := 0
	res.SetBuilders(
		func(c PrivateConfig) (Driver, error) {
			builds++
			return &fakeDriver{name: c.Driver}, nil
		}, nil,
	)

	// Seed 已打点：刚启动时不应因为「过期」而白读一次配置。
	if got := res.Private().Name(); got != "seed" {
		t.Fatalf("Seed 后驱动 = %q", got)
	}
	if builds != 0 {
		t.Fatalf("刚 Seed 就重建了 %d 次", builds)
	}

	driver = "s3"
	if got := res.Private().Name(); got != "seed" {
		t.Fatalf("TTL 未到不应重建，得到 %q", got)
	}

	res.policy.Invalidate()
	if got := res.Private().Name(); got != "s3" {
		t.Fatalf("检查间隔到期应重建，得到 %q", got)
	}
	if got, _ := res.Public(); got != nil {
		t.Fatalf("未设公开构建函数时不应凭空产出驱动: %v", got)
	}
}

// 构建失败时保留上一份驱动，且不能变成每次取驱动都重试。
func TestResolverAutoReloadFailureKeepsDriver(t *testing.T) {
	res := NewResolver(func() PrivateConfig { return PrivateConfig{Driver: "s3"} })
	res.Seed(&fakeDriver{name: "good"}, nil, "")
	builds := 0
	res.SetBuilders(
		func(PrivateConfig) (Driver, error) {
			builds++
			return nil, errors.New("凭据无效")
		}, nil,
	)
	res.policy.Invalidate()

	for i := 0; i < 3; i++ {
		got := res.Private()
		if got == nil || got.Name() != "good" {
			t.Fatalf("第 %d 次取驱动 = %v，应沿用 good", i+1, got)
		}
	}
	if builds != 1 {
		t.Fatalf("构建失败不应每次重试，构建次数 = %d", builds)
	}
}

// 配置没变时只顺延检查，不重复构造驱动。
func TestResolverSkipsRebuildWhenConfigUnchanged(t *testing.T) {
	res := NewResolver(func() PrivateConfig { return PrivateConfig{Driver: "local"} })
	res.Seed(&fakeDriver{name: "seed"}, nil, "")
	builds := 0
	res.SetBuilders(
		func(PrivateConfig) (Driver, error) {
			builds++
			return &fakeDriver{name: "built"}, nil
		}, nil,
	)

	// 首次过期检查：演算配置并记录，构建一次。
	res.policy.Invalidate()
	if got := res.Private().Name(); got != "built" {
		t.Fatalf("驱动 = %q", got)
	}
	if builds != 1 {
		t.Fatalf("首次检查应构建一次，实际 %d", builds)
	}

	// 再次过期但配置未变：不应重建。
	for i := 0; i < 3; i++ {
		res.policy.Invalidate()
		res.Private()
	}
	if builds != 1 {
		t.Fatalf("配置未变不应重建，构建次数 = %d", builds)
	}
}

func mustPublic(t *testing.T, r *Resolver) Driver {
	t.Helper()
	drv, _ := r.Public()
	if drv == nil {
		t.Fatal("公开驱动为 nil")
	}
	return drv
}
