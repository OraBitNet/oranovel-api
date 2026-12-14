// Package schema 定义后台设置表单的唯一真相。
//
// 返回结构刻意对齐旧版 PHP SchemaProvider：SPA 的 SchemaPage 直接消费
// {domain,title,sections{key:{key,title,version,groups:[{key,title,fields:[...]}]}}}，
// 因此字段命名沿用 snake_case。
package schema

// Domain 是一个设置域（对应 settings 表一行）。
type Domain struct {
	Key      string              `json:"domain"`
	Title    string              `json:"title"`
	Sections map[string]*Section `json:"sections"`
}

// Section 是一个可独立读写的分组（JSONB 内一个键）。
type Section struct {
	Key     string  `json:"key"`
	Title   string  `json:"title"`
	Version string  `json:"version"`
	Groups  []Group `json:"groups"`
	// Secret 标记整节包含敏感字段：导出时默认剔除。
	Secret bool `json:"secret,omitempty"`
}

// Group 是表单里的一组字段。
type Group struct {
	Key    string  `json:"key"`
	Title  string  `json:"title"`
	Desc   string  `json:"desc,omitempty"`
	Fields []Field `json:"fields"`
}

// Field 是单个表单字段。Type 与旧 SPA 的 JioField 类型一致。
type Field struct {
	Key         string      `json:"key"`
	Label       string      `json:"label"`
	Type        string      `json:"type"`
	Default     any         `json:"default,omitempty"`
	Options     []Option    `json:"options,omitempty"`
	Help        string      `json:"help,omitempty"`
	Min         *int64      `json:"min,omitempty"`
	Max         *int64      `json:"max,omitempty"`
	Step        *int64      `json:"step,omitempty"`
	Secret      bool        `json:"secret,omitempty"`
	Suffix      string      `json:"suffix,omitempty"`
	Placeholder string      `json:"placeholder,omitempty"`
	DependsOn   *Dependency `json:"dependsOn,omitempty"`
	Rows        int         `json:"rows,omitempty"`
	// Fields 是 list 类型每一项的子字段（例如公告列表的每一条）。
	Fields []Field `json:"fields,omitempty"`
}

// Option 是 select/radio 的选项。
type Option struct {
	Label string `json:"label"`
	Value any    `json:"value"`
}

// Dependency 控制字段显隐。
type Dependency struct {
	Key      string `json:"key,omitempty"`
	Value    any    `json:"value,omitempty"`
	Operator string `json:"operator,omitempty"`
	// All 是 AND 条件组：里面的每一条都满足时才显示。
	// 用于「开关打开 且 选择了某个服务商」这类组合，单条件表达不了。
	All []Dependency `json:"all,omitempty"`
}

// Defaults 汇总某节所有字段的默认值（含 group 内字段）。
func (s *Section) Defaults() map[string]any {
	out := map[string]any{}
	for _, g := range s.Groups {
		for _, f := range g.Fields {
			if f.Default != nil {
				out[f.Key] = f.Default
			}
		}
	}
	return out
}

// Fields 返回扁平字段列表。
func (s *Section) Fields() []Field {
	var out []Field
	for _, g := range s.Groups {
		out = append(out, g.Fields...)
	}
	return out
}
