package campaign

import (
	"fmt"
	"sort"
	"sync"
)

// Registry 是活动机制注册表：campaigns.campaign_type 必须解析到已注册的
// Mechanic。它是并发安全的，注册发生在装配期，读取可随时进行。
type Registry struct {
	mu        sync.RWMutex
	mechanics map[string]Mechanic
}

// NewRegistry 构造空注册表。
func NewRegistry() *Registry {
	return &Registry{mechanics: make(map[string]Mechanic)}
}

// Register 注册一个机制。
//
// 重复注册或 Type 为空属于编程错误，直接 panic——这类问题必须在启动期暴露，
// 而不是让线上活动静默解析到错误的实现。
func (r *Registry) Register(m Mechanic) {
	if m == nil {
		panic("campaign: 注册的机制不能为 nil")
	}
	typ := m.Type()
	if typ == "" {
		panic("campaign: 机制 Type 不能为空")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.mechanics[typ]; exists {
		panic(fmt.Sprintf("campaign: 机制 %q 重复注册", typ))
	}
	r.mechanics[typ] = m
}

// Resolve 按类型查找机制；未知类型返回 (nil, false)。
func (r *Registry) Resolve(typ string) (Mechanic, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.mechanics[typ]
	return m, ok
}

// List 返回全部机制（按 Type 升序）。
func (r *Registry) List() []Mechanic {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Mechanic, 0, len(r.mechanics))
	for _, m := range r.mechanics {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Type() < out[j].Type() })
	return out
}

// MetaList 返回全部机制元数据（按 Type 升序），供后台类型选择渲染。
func (r *Registry) MetaList() []MechanicMeta {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]MechanicMeta, 0, len(r.mechanics))
	for _, m := range r.mechanics {
		out = append(out, m.Meta())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Type < out[j].Type })
	return out
}
