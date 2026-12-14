package refresh

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPolicyStaleAfterTTL(t *testing.T) {
	p := New(time.Hour, nil)
	if !p.Stale() {
		t.Fatal("从未检查过应视为过期")
	}
	p.Mark()
	if p.Stale() {
		t.Fatal("刚打点不应视为过期")
	}
	p.Invalidate()
	if !p.Stale() {
		t.Fatal("Invalidate 后应视为过期")
	}
}

func TestPolicyRunIfStaleSkipsFresh(t *testing.T) {
	var builds atomic.Int32
	p := New(time.Hour, func() error { builds.Add(1); return nil })
	p.Mark()
	for i := 0; i < 5; i++ {
		if err := p.RunIfStale(); err != nil {
			t.Fatalf("RunIfStale: %v", err)
		}
	}
	if n := builds.Load(); n != 0 {
		t.Fatalf("未过期不应重建，构建 %d 次", n)
	}
	p.Invalidate()
	_ = p.RunIfStale()
	if n := builds.Load(); n != 1 {
		t.Fatalf("过期后应重建一次，构建 %d 次", n)
	}
}

// 并发到达时只允许一次重建。
func TestPolicyRunIfStaleIsSingleFlight(t *testing.T) {
	var builds atomic.Int32
	p := New(time.Hour, func() error {
		builds.Add(1)
		time.Sleep(20 * time.Millisecond)
		return nil
	})
	p.Invalidate()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = p.RunIfStale()
		}()
	}
	wg.Wait()
	if n := builds.Load(); n != 1 {
		t.Fatalf("并发调用应只重建一次，构建 %d 次", n)
	}
}

// 失败也要打点：否则每个请求都会重试一次。
func TestPolicyMarksEvenOnFailure(t *testing.T) {
	var builds atomic.Int32
	p := New(time.Hour, func() error {
		builds.Add(1)
		return errors.New("凭据无效")
	})
	p.Invalidate()
	if err := p.RunIfStale(); err == nil {
		t.Fatal("应把构建错误返回给调用方")
	}
	for i := 0; i < 3; i++ {
		_ = p.RunIfStale()
	}
	if n := builds.Load(); n != 1 {
		t.Fatalf("失败后不应每次重试，构建 %d 次", n)
	}
}

func TestPolicyRunForcesRebuild(t *testing.T) {
	var builds atomic.Int32
	p := New(time.Hour, func() error { builds.Add(1); return nil })
	p.Mark()
	if err := p.Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if n := builds.Load(); n != 1 {
		t.Fatalf("Run 应强制重建，构建 %d 次", n)
	}
}

func TestPolicyNilIsSafe(t *testing.T) {
	var p *Policy
	if p.Stale() {
		t.Fatal("nil 控制器不应报告过期")
	}
	if err := p.Run(); err != nil {
		t.Fatalf("nil Run: %v", err)
	}
	if err := p.RunIfStale(); err != nil {
		t.Fatalf("nil RunIfStale: %v", err)
	}
	p.Mark()
	p.Invalidate()
}
