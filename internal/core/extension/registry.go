package extension

import (
	"errors"
	"fmt"
	"sort"
	"sync"
)

// DriverKind 是可插拔驱动的类别。
type DriverKind string

const (
	DriverStorage    DriverKind = "storage"
	DriverModeration DriverKind = "moderation"
	DriverTTS        DriverKind = "tts"
	DriverProvision  DriverKind = "provisioner"
)

// ErrDuplicateDriver 表示同类别下重复注册同一 id。
var ErrDuplicateDriver = errors.New("驱动重复注册")

// DriverInfo 是注册表对外暴露的描述。
type DriverInfo struct {
	Kind DriverKind `json:"kind"`
	ID   string     `json:"id"`
}

// DriverRegistry 是四大驱动的注册中心。
//
// 只保存 any 形式的实例：具体类型断言由调用方完成，
// 这样 contract 与 extension 都不需要 import 具体实现包。
type DriverRegistry struct {
	mu      sync.RWMutex
	drivers map[DriverKind]map[string]any
}

// NewDriverRegistry 构造空注册表。
func NewDriverRegistry() *DriverRegistry {
	return &DriverRegistry{drivers: map[DriverKind]map[string]any{}}
}

// Register 注册驱动实例。同类别同 id 重复注册返回 ErrDuplicateDriver。
func (r *DriverRegistry) Register(kind DriverKind, id string, drv any) error {
	if id == "" {
		return errors.New("驱动 id 不能为空")
	}
	if drv == nil {
		return fmt.Errorf("驱动 %s 为空", id)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drivers == nil {
		r.drivers = map[DriverKind]map[string]any{}
	}
	bucket, ok := r.drivers[kind]
	if !ok {
		bucket = map[string]any{}
		r.drivers[kind] = bucket
	}
	if _, exists := bucket[id]; exists {
		return fmt.Errorf("%w: %s/%s", ErrDuplicateDriver, kind, id)
	}
	bucket[id] = drv
	return nil
}

// Replace 注册或覆盖（重新装配时使用）。
func (r *DriverRegistry) Replace(kind DriverKind, id string, drv any) {
	if drv == nil || id == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drivers == nil {
		r.drivers = map[DriverKind]map[string]any{}
	}
	if r.drivers[kind] == nil {
		r.drivers[kind] = map[string]any{}
	}
	r.drivers[kind][id] = drv
}

// Get 按类别与 id 取驱动。
func (r *DriverRegistry) Get(kind DriverKind, id string) (any, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	bucket, ok := r.drivers[kind]
	if !ok {
		return nil, false
	}
	drv, ok := bucket[id]
	return drv, ok
}

// List 返回某类别下的全部驱动（按 id 排序，输出稳定）。
func (r *DriverRegistry) List(kind DriverKind) []DriverInfo {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	bucket := r.drivers[kind]
	out := make([]DriverInfo, 0, len(bucket))
	for id := range bucket {
		out = append(out, DriverInfo{Kind: kind, ID: id})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// IDs 返回某类别下的驱动 id 列表。
func (r *DriverRegistry) IDs(kind DriverKind) []string {
	infos := r.List(kind)
	out := make([]string, 0, len(infos))
	for _, info := range infos {
		out = append(out, info.ID)
	}
	return out
}

// DriverIDs / Driver 是给「不想 import extension 的调用方」用的字符串版访问器。
//
// 业务模块（novel 等）只需要「有哪些 tts/storage 驱动」这一个能力，
// 用字符串参数的最小接口断言就能拿到，既避免模块依赖扩展中心，
// 也避免把 DriverKind 这类类型泄漏到模块边界之外。
func (r *DriverRegistry) DriverIDs(kind string) []string {
	return r.IDs(DriverKind(kind))
}

// Driver 按类别与 id 取驱动实例。
func (r *DriverRegistry) Driver(kind, id string) (any, bool) {
	return r.Get(DriverKind(kind), id)
}
