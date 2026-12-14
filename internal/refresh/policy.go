// Package refresh 提供「配置变更后按需重建」的刷新节奏。
//
// 起因：服务拆成 serve 与 worker 两个进程后，后台保存设置只会重建处理该
// 请求的进程；另一个进程若只在启动时构造一次，就会一直用旧配置。典型症状
// 是后台试听正常、异步任务却仍打到旧服务商或旧存储桶。
//
// 这里只封装「什么时候该重建」这一层：TTL 到期才检查、同一时刻只允许一个
// 重建、失败不阻塞读取、无论成败都打点。业务值（驱动实例、配置指纹比对）
// 仍由调用方自己持有——组件不关心重建出来的是什么，只调用一个回调。
package refresh

import (
	"sync"
	"sync/atomic"
	"time"
)

// Policy 是刷新节奏控制器。
//
// 零值不可用，用 New 构造。方法对 nil 接收者安全，便于调用方省掉判空。
type Policy struct {
	ttl   time.Duration
	build func() error

	// mu 串行化重建：TTL 到期瞬间可能有多个并发调用同时判定为过期，
	// 不加锁会重复构造驱动（S3 客户端、HTTP 客户端）。
	mu sync.Mutex
	// last 是上次检查的 Unix 纳秒；0 表示从未检查过。
	last atomic.Int64
}

// New 构造控制器；ttl 是两次检查的最大间隔，build 执行重建。
//
// build 返回错误不会让调用方失去旧值：本组件不持有值，失败时由调用方
// 保留上一份可用实例。无论 build 成败都会打点，避免配置写错时退化成
// 每个请求都重试一次。
func New(ttl time.Duration, build func() error) *Policy {
	return &Policy{ttl: ttl, build: build}
}

// Stale 报告是否已过检查间隔（或从未检查过）。
func (p *Policy) Stale() bool {
	if p == nil {
		return false
	}
	last := p.last.Load()
	if last == 0 {
		return true
	}
	return time.Since(time.Unix(0, last)) >= p.ttl
}

// Run 强制执行一次重建，返回 build 的错误。
//
// 用于「确定配置已变」的路径，例如设置保存后主动重载。
func (p *Policy) Run() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.runLocked()
}

// RunIfStale 在过期时执行一次重建；未过期直接返回 nil。
//
// 这是读路径使用的入口：绝大多数调用只做一次原子读，不产生任何 I/O。
func (p *Policy) RunIfStale() error {
	if p == nil || !p.Stale() {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// 等锁期间别的 goroutine 可能刚重建过，重查一次。
	if !p.Stale() {
		return nil
	}
	return p.runLocked()
}

// Mark 记录「刚检查过」，把下一次检查推到 ttl 之后。
//
// 调用方在组件之外完成初始化（例如启动时注入已构造好的驱动）后调用，
// 避免进程刚起来就以「从未检查」为由白跑一次。
func (p *Policy) Mark() {
	if p == nil {
		return
	}
	p.last.Store(time.Now().UnixNano())
}

// Invalidate 让下一次检查必定执行，并保持到那时为止。
//
// 用于确实要立刻重读配置的场合；正常情况下跨进程变更由 TTL 自然覆盖。
func (p *Policy) Invalidate() {
	if p == nil {
		return
	}
	p.last.Store(0)
}

func (p *Policy) runLocked() error {
	// 先打点再执行：配置写错时若只在成功路径打点，下一次读又会立刻重试。
	defer p.last.Store(time.Now().UnixNano())
	if p.build == nil {
		return nil
	}
	return p.build()
}
