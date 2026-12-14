// Package contract 定义跨模块的顶层契约。
//
// 本包刻意保持「零业务依赖」：它不 import ledger / content / payment / user 等
// 任何业务包，只依赖 config（纯配置结构体）、slog、gorm、redis 与 gin 这类基础库。
// 业务服务通过 Container 的字符串定位器传递，模块用类型断言取回具体类型
// （类型化取值器见 internal/module/accessors.go），从而避免 packages 之间互相引用。
//
// 为什么 Module 的 Boot 接受 *gin.IRouter：gin 是框架依赖而非业务依赖，
// 仓库已把它用在全部 HTTP 装配上；自造一个 Router 抽象只会增加镜像维护成本。
// 不需要挂载路由的模块直接忽略该参数即可。
package contract

import (
	"context"
	"errors"
	"fmt"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/schema"
)

// Module 是内置业务模块的生命周期契约。
//
// 调用顺序由 internal/module.Registry 保证：
//  1. Register：装配期调用一次，构造服务并把句柄写入 Container；
//  2. Boot：HTTP 引擎就绪后调用，模块可挂载自己的路由组；
//  3. Close：进程退出时逆序调用，释放后台协程、连接池等资源。
type Module interface {
	// ID 是模块唯一标识（对应 modules 表的主键）。
	ID() string
	// Register 在模块启用时调用一次：构造服务、注册履约器、声明任务。
	Register(c *Container) error
	// Boot 在路由装配完成后调用，r 由核心层传入。
	Boot(ctx context.Context, r gin.IRouter) error
	// Close 在进程退出时调用；允许返回 nil。
	Close() error
}

// Metadata 是可选接口：模块声明的元数据，用于后台模块列表与菜单汇总。
type Metadata interface {
	Spec() Spec
}

// SettingsProvider 是可选接口：模块自带的设置域并入 schema 注册表。
type SettingsProvider interface {
	SettingsDomains() []*schema.Domain
}

// ErrNotRegistered 表示模块不存在于注册表。
var ErrNotRegistered = errors.New("模块未注册")

// SpecOf 读取模块元数据；未实现 Metadata 的模块返回仅含 ID 的最小 Spec。
// 实现了 Metadata 但漏填 Key 的模块也回落到 ID，避免注册表出现空键。
func SpecOf(m Module) Spec {
	if m == nil {
		return Spec{}
	}
	if md, ok := m.(Metadata); ok {
		sp := md.Spec()
		if sp.Key == "" {
			sp.Key = m.ID()
		}
		return sp
	}
	return Spec{Key: m.ID()}
}

// SettingsOf 读取模块设置域；未实现 SettingsProvider 时返回 nil。
func SettingsOf(m Module) []*schema.Domain {
	if sp, ok := m.(SettingsProvider); ok {
		return sp.SettingsDomains()
	}
	return nil
}

// WrapError 给模块生命周期错误补上模块 ID，便于启动日志定位。
func WrapError(id, phase string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("模块 %s %s 失败: %w", id, phase, err)
}
