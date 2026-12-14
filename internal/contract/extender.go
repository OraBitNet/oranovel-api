package contract

import "errors"

// Extender 是 Flarum 式链式扩展单元：每个扩展只做一件事（注册设置域、
// 注册驱动、挂载路由…），由 Chain / ChainBuilder 按顺序执行。
type Extender interface {
	// Name 用于错误定位与日志。
	Name() string
	// Extend 在模块 Register 阶段执行。
	Extend(c *Container) error
}

// ExtenderFunc 让普通函数直接满足 Extender。
type ExtenderFunc struct {
	ExtenderName string
	Fn           func(c *Container) error
}

// Name 实现 Extender。
func (f ExtenderFunc) Name() string { return f.ExtenderName }

// Extend 实现 Extender。
func (f ExtenderFunc) Extend(c *Container) error {
	if f.Fn == nil {
		return nil
	}
	return f.Fn(c)
}

// chain 是按顺序执行的扩展集合。
type chain struct {
	name  string
	items []Extender
}

// Chain 把多个扩展组合成一个。
// 执行语义：按传入顺序依次执行；任一失败即中止，但**不回滚**已成功的扩展
// （与 Flarum 一致——扩展本应幂等或只做追加式注册）。
func Chain(exts ...Extender) Extender {
	return &chain{name: "chain", items: filterNil(exts)}
}

func (c *chain) Name() string { return c.name }

func (c *chain) Extend(ctr *Container) error {
	var errs []error
	for _, e := range c.items {
		if err := e.Extend(ctr); err != nil {
			errs = append(errs, WrapError(e.Name(), "扩展", err))
			// 链式扩展在一块失败后继续会制造半初始化状态，直接中止。
			break
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// ChainBuilder 是链式构造器：NewChain().Add(a).Add(b).Build()。
type ChainBuilder struct {
	name  string
	items []Extender
}

// NewChain 构造空链。
func NewChain(name string) *ChainBuilder {
	if name == "" {
		name = "chain"
	}
	return &ChainBuilder{name: name}
}

// Add 追加扩展并返回自身，便于链式调用。
func (b *ChainBuilder) Add(e Extender) *ChainBuilder {
	if e != nil {
		b.items = append(b.items, e)
	}
	return b
}

// AddFunc 追加函数式扩展。
func (b *ChainBuilder) AddFunc(name string, fn func(c *Container) error) *ChainBuilder {
	return b.Add(ExtenderFunc{ExtenderName: name, Fn: fn})
}

// Len 返回已追加的扩展数量。
func (b *ChainBuilder) Len() int { return len(b.items) }

// Build 产出可执行的链。
func (b *ChainBuilder) Build() Extender {
	return &chain{name: b.name, items: append([]Extender(nil), b.items...)}
}

// Apply 直接构造并执行一次（等价于 NewChain(...).Add(...).Build().Extend(c)）。
func (b *ChainBuilder) Apply(c *Container) error {
	return b.Build().Extend(c)
}

func filterNil(in []Extender) []Extender {
	out := make([]Extender, 0, len(in))
	for _, e := range in {
		if e != nil {
			out = append(out, e)
		}
	}
	return out
}
