package schema

// Registry 汇总所有 V1 域的 schema。新增页面 = 在这里注册一个 Section。
type Registry struct {
	domains map[string]*Domain
	order   []string
}

// NewRegistry 构造 schema 注册表。
//
// 核心域固定注册；模块自带设置域通过 extra 传入（由模块注册表汇总）。
// 同名域以 extra 为准并保持原位置，便于模块覆盖/扩展核心域时顺序稳定。
func NewRegistry(extra ...*Domain) *Registry {
	r := &Registry{domains: map[string]*Domain{}}
	r.add(globalDomain())
	r.add(usersDomain())
	r.add(permissionsDomain())
	r.add(paymentDomain())
	r.add(opsDomain())
	for _, d := range extra {
		if d == nil || d.Key == "" {
			continue
		}
		r.add(d)
	}
	return r
}

func (r *Registry) add(d *Domain) {
	if _, exists := r.domains[d.Key]; !exists {
		r.order = append(r.order, d.Key)
	}
	r.domains[d.Key] = d
}

// Domain 返回某域。
func (r *Registry) Domain(key string) (*Domain, bool) {
	d, ok := r.domains[key]
	return d, ok
}

// Section 返回某域的某节。
func (r *Registry) Section(domain, section string) (*Section, bool) {
	d, ok := r.domains[domain]
	if !ok {
		return nil, false
	}
	s, ok := d.Sections[section]
	return s, ok
}

// Keys 返回域顺序。
func (r *Registry) Keys() []string { return append([]string(nil), r.order...) }

// All 返回全部域（按注册顺序）。
func (r *Registry) All() []*Domain {
	out := make([]*Domain, 0, len(r.order))
	for _, k := range r.order {
		out = append(out, r.domains[k])
	}
	return out
}

func i64(v int64) *int64 { return &v }

func switchField(key, label string, def bool, help string) Field {
	return Field{Key: key, Label: label, Type: "switch", Default: def, Help: help}
}

func inputField(key, label, def, help string) Field {
	return Field{Key: key, Label: label, Type: "input", Default: def, Help: help}
}

// colorField 是十六进制颜色：前端用取色器渲染，存的值仍是 "#RRGGBB" 字符串，
// 与从 input 时代写下的旧值完全兼容，不需要迁移。
func colorField(key, label, def, help string) Field {
	return Field{Key: key, Label: label, Type: "color", Default: def, Help: help}
}

func numberField(key, label string, def, min, max int64, help string) Field {
	return Field{Key: key, Label: label, Type: "number", Default: def, Min: i64(min), Max: i64(max), Help: help}
}

func moneyField(key, label, def, help string) Field {
	return Field{Key: key, Label: label, Type: "money", Default: def, Min: i64(0), Help: help, Suffix: "元"}
}

func selectField(key, label string, def string, options []Option, help string) Field {
	return Field{Key: key, Label: label, Type: "select", Default: def, Options: options, Help: help}
}

func textareaField(key, label, def string, rows int, help string) Field {
	return Field{Key: key, Label: label, Type: "textarea", Default: def, Rows: rows, Help: help}
}

// withDepends 让字段只在 values[key] == want 时显示（设置页的 dependsOn）。
func withDepends(f Field, key string, want any) Field {
	f.DependsOn = &Dependency{Key: key, Value: want}
	return f
}

// withAllDepends 让字段在所有条件都满足时才显示（AND）。
func withAllDepends(f Field, deps ...Dependency) Field {
	f.DependsOn = &Dependency{All: deps}
	return f
}

// enabledDep 是「听书开关已打开」这个最常见的前置条件。
func enabledDep() Dependency {
	return Dependency{Key: "enabled", Value: true}
}

// providerDep 生成「provider 命中任一取值」的条件。
func providerDep(values ...string) Dependency {
	opts := make([]any, len(values))
	for i, v := range values {
		opts[i] = v
	}
	return Dependency{Key: "provider", Value: opts, Operator: "values"}
}
