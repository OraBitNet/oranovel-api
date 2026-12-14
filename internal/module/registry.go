// Package module 提供模块注册表与生命周期调度。
//
// 契约定义在 internal/contract（零业务依赖）；本包负责：
//   - 收集模块实例并按 ID 去重；
//   - 从 modules 表读取启用状态；
//   - 按 Register → Boot → Close 的顺序驱动生命周期；
//   - 汇总模块声明的元数据（设置域、权限点、导航、任务）。
//
// 为什么模块不直接注册 HTTP 路由：后台与前台的 handler 需要共享 api.Deps
// （会话、设置、订单、账本等），把它们整体搬进模块包会制造大量循环依赖。
// 因此模块只在 Boot 阶段声明「拥有哪些路由组」，由核心 HTTP 层判定是否挂载。
package module

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/schema"
)

// Registry 是模块注册表。
type Registry struct {
	order   []string
	modules map[string]contract.Module
	enabled map[string]bool

	registerOnce sync.Once
	registerErr  error
	bootOnce     sync.Once
	bootErr      error
	closeOnce    sync.Once
	closeErr     error
}

// New 构造空注册表。
func New() *Registry {
	return &Registry{
		modules: map[string]contract.Module{},
		enabled: map[string]bool{},
	}
}

// Add 注册模块（重复 ID 返回错误）。
func (r *Registry) Add(m contract.Module) error {
	if m == nil {
		return errors.New("模块为空")
	}
	id := m.ID()
	if id == "" {
		return errors.New("模块 ID 不能为空")
	}
	if _, exists := r.modules[id]; exists {
		return fmt.Errorf("模块 %s 重复注册", id)
	}
	r.modules[id] = m
	r.order = append(r.order, id)
	return nil
}

// LoadEnabled 从 modules 表读取启用状态。
//
// 表里缺失的模块按 Spec.DefaultEnabled 写入一行，保证升级后新模块有明确状态。
// 数据库不可用（未安装）时全部按默认值处理，不报错。
//
// 启用状态只在启动时读取：装配集合由 cmd/jio 固定，后台不再提供开关，
// 因此这里保持只读，避免出现「库里关了、进程仍按旧状态跑」的偏差。
func (r *Registry) LoadEnabled(ctx context.Context, db *gorm.DB) error {
	if db == nil {
		return nil
	}
	for _, id := range r.order {
		spec := contract.SpecOf(r.modules[id])
		r.enabled[id] = spec.DefaultEnabled

		var count int64
		if err := db.WithContext(ctx).Raw(
			"SELECT COUNT(*) FROM modules WHERE key = ?", id).Scan(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			if err := db.WithContext(ctx).Exec(
				"INSERT INTO modules (key, version, enabled, licensed, installed_at) VALUES (?, ?, ?, false, now())",
				id, spec.Version, spec.DefaultEnabled).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// Enabled 判断模块是否启用。未注册的 key 返回 false。
func (r *Registry) Enabled(key string) bool {
	if r == nil {
		return false
	}
	if v, ok := r.enabled[key]; ok {
		return v
	}
	// 未 LoadEnabled 时按 Spec 默认值处理，避免装配顺序导致模块被静默关闭。
	if m, ok := r.modules[key]; ok {
		return contract.SpecOf(m).DefaultEnabled
	}
	return false
}

// RegisterAll 依次装配已启用模块。重复调用返回首次结果（幂等）。
func (r *Registry) RegisterAll(c *contract.Container) error {
	if r == nil {
		return nil
	}
	r.registerOnce.Do(func() {
		for _, id := range r.order {
			if !r.Enabled(id) {
				c.Logger().Info("模块未启用，跳过装配", "module", id)
				continue
			}
			if err := r.modules[id].Register(c); err != nil {
				r.registerErr = contract.WrapError(id, "Register", err)
				return
			}
		}
	})
	return r.registerErr
}

// BootAll 按注册顺序调用 Boot。重复调用返回首次结果（幂等）。
func (r *Registry) BootAll(ctx context.Context, router gin.IRouter) error {
	if r == nil {
		return nil
	}
	// 未 Register 就 Boot 没有意义，但也允许（部分模块无 Register 副作用）。
	r.bootOnce.Do(func() {
		for _, id := range r.order {
			if !r.Enabled(id) {
				continue
			}
			if err := r.modules[id].Boot(ctx, router); err != nil {
				r.bootErr = contract.WrapError(id, "Boot", err)
				return
			}
		}
	})
	return r.bootErr
}

// CloseAll 逆序调用 Close。错误聚合但不中断，保证每个模块都有机会释放资源。
func (r *Registry) CloseAll(_ context.Context) error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		var errs []error
		for i := len(r.order) - 1; i >= 0; i-- {
			id := r.order[i]
			if !r.Enabled(id) {
				continue
			}
			if err := r.modules[id].Close(); err != nil {
				errs = append(errs, contract.WrapError(id, "Close", err))
			}
		}
		r.closeErr = errors.Join(errs...)
	})
	return r.closeErr
}

// Specs 返回全部模块元数据（按注册顺序）。
func (r *Registry) Specs() []contract.Spec {
	if r == nil {
		return nil
	}
	out := make([]contract.Spec, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, contract.SpecOf(r.modules[id]))
	}
	return out
}

// Spec 返回单个模块元数据。
func (r *Registry) Spec(key string) (contract.Spec, bool) {
	if r == nil {
		return contract.Spec{}, false
	}
	m, ok := r.modules[key]
	if !ok {
		return contract.Spec{}, false
	}
	return contract.SpecOf(m), true
}

// Keys 返回启用的模块 key（排序后，便于稳定输出）。
func (r *Registry) Keys() []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.order))
	for _, id := range r.order {
		if r.Enabled(id) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// SettingsDomains 汇总所有启用模块的设置域。
func (r *Registry) SettingsDomains() []*schema.Domain {
	if r == nil {
		return nil
	}
	var out []*schema.Domain
	for _, id := range r.order {
		if !r.Enabled(id) {
			continue
		}
		out = append(out, contract.SettingsOf(r.modules[id])...)
	}
	return out
}

// Permissions 汇总所有启用模块的权限点（按 key 去重）。
func (r *Registry) Permissions() []contract.Permission {
	if r == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []contract.Permission
	for _, id := range r.order {
		if !r.Enabled(id) {
			continue
		}
		for _, p := range contract.SpecOf(r.modules[id]).Permissions {
			if p.Key == "" || seen[p.Key] {
				continue
			}
			seen[p.Key] = true
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Nav 汇总启用模块的前台导航。
func (r *Registry) Nav() []contract.NavLink {
	if r == nil {
		return nil
	}
	var out []contract.NavLink
	for _, id := range r.order {
		if !r.Enabled(id) {
			continue
		}
		out = append(out, contract.SpecOf(r.modules[id]).Nav...)
	}
	return out
}

// Jobs 汇总启用模块的定时任务。
func (r *Registry) Jobs() []contract.JobSpec {
	if r == nil {
		return nil
	}
	var out []contract.JobSpec
	for _, id := range r.order {
		if !r.Enabled(id) {
			continue
		}
		for _, j := range contract.SpecOf(r.modules[id]).Jobs {
			if j.Task == "" || j.Run == nil {
				continue
			}
			out = append(out, j)
		}
	}
	return out
}

// Service 返回模块写入的服务句柄。
func (r *Registry) Service(c *contract.Container, key string) any {
	if c == nil {
		return nil
	}
	v, _ := c.Get(key)
	return v
}

// Module 返回已注册的模块实例（供测试与后续阶段使用）。
func (r *Registry) Module(id string) (contract.Module, bool) {
	if r == nil {
		return nil, false
	}
	m, ok := r.modules[id]
	return m, ok
}
