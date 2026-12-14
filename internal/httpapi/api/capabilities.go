package api

import "sort"

// capColumns 是能力矩阵的列，与旧版一致。
var capColumns = []struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}{
	{"all", "所有人"},
	{"logged", "已登录"},
	{"level", "等级≥"},
	{"vip", "VIP≥"},
	{"auth", "已认证"},
}

// capDef 是单条能力定义。
type capDef struct {
	Key          string         `json:"cap_id"`
	Label        string         `json:"label"`
	Group        string         `json:"group"`
	ExcludeRoles []string       `json:"exclude_roles,omitempty"`
	Default      map[string]any `json:"default,omitempty"`
}

func capDefinitions() []capDef {
	return []capDef{
		{Key: "user_report", Label: "举报其它用户", Group: "user", Default: map[string]any{"logged": true}},
		{Key: "balance_transfer", Label: "余额转账给其他用户", Group: "user", ExcludeRoles: []string{"all"}},
		{Key: "points_transfer", Label: "积分转账给其他用户", Group: "user", ExcludeRoles: []string{"all"}},
		{Key: "balance_withdraw", Label: "余额提现", Group: "user", ExcludeRoles: []string{"all"}},

		{Key: "new_post_add", Label: "发布新文章", Group: "post", Default: map[string]any{"logged": true}},
		{Key: "new_post_audit_no", Label: "投稿无需审核直接发布", Group: "post", ExcludeRoles: []string{"all"}},
		{Key: "new_post_upload_video", Label: "投稿允许上传视频", Group: "post", ExcludeRoles: []string{"all"}},
		{Key: "new_post_pay", Label: "投稿允许设置付费内容", Group: "post", ExcludeRoles: []string{"all"}},
		{Key: "new_post_pay_download", Label: "投稿允许设置付费下载", Group: "post", ExcludeRoles: []string{"all"}},
		{Key: "new_post_edit", Label: "修改自己发布的投稿", Group: "post", Default: map[string]any{"logged": true}},
		{Key: "new_post_delete", Label: "删除自己发布的投稿", Group: "post", ExcludeRoles: []string{"all"}},

		{Key: "comment_view", Label: "查看评论", Group: "comment", Default: map[string]any{"all": true}},
		{Key: "comment_add", Label: "发表评论", Group: "comment", Default: map[string]any{"logged": true}},
		{Key: "comment_edit", Label: "修改自己发布的评论", Group: "comment", Default: map[string]any{"logged": true}},
		{Key: "comment_delete", Label: "删除自己发布的评论", Group: "comment", ExcludeRoles: []string{"all"}},

		{Key: "upload_submit_image", Label: "投稿图片上传", Group: "upload", ExcludeRoles: []string{"all"}},
		{Key: "upload_comment_image", Label: "评论图片上传", Group: "upload", ExcludeRoles: []string{"all"}},
		{Key: "upload_resource_attachment", Label: "资源附件上传", Group: "upload", ExcludeRoles: []string{"all"}},

		{Key: "resource_download", Label: "资源下载", Group: "download", Default: map[string]any{"logged": true}},
	}
}

func capColumnKeys() []string {
	out := make([]string, len(capColumns))
	for i, c := range capColumns {
		out[i] = c.Key
	}
	return out
}

// resolveCapabilities 合并默认值，缺省 -1 / false。
func resolveCapabilities(stored map[string]any) map[string]map[string]any {
	raw, _ := stored["user_caps"].(map[string]any)
	out := map[string]map[string]any{}
	for _, def := range capDefinitions() {
		row := map[string]any{}
		excluded := map[string]bool{}
		for _, ex := range def.ExcludeRoles {
			excluded[ex] = true
		}
		for _, col := range capColumnKeys() {
			if excluded[col] {
				row[col] = false
				continue
			}
			if v, ok := lookup(raw, def.Key, col); ok {
				row[col] = v
				continue
			}
			if def.Default != nil {
				if v, ok := def.Default[col]; ok {
					row[col] = v
					continue
				}
			}
			if col == "level" || col == "vip" {
				row[col] = int64(-1)
			} else {
				row[col] = false
			}
		}
		out[def.Key] = row
	}
	return out
}

func lookup(raw map[string]any, cap, col string) (any, bool) {
	if raw == nil {
		return nil, false
	}
	row, ok := raw[cap].(map[string]any)
	if !ok {
		return nil, false
	}
	v, ok := row[col]
	return v, ok
}

// cleanCapabilities 把输入限制到定义范围内，level/vip 夹到 0..10 / 0..2。
func cleanCapabilities(input map[string]map[string]any) map[string]any {
	out := map[string]any{}
	for _, def := range capDefinitions() {
		row := map[string]any{}
		raw := input[def.Key]
		excluded := map[string]bool{}
		for _, ex := range def.ExcludeRoles {
			excluded[ex] = true
		}
		for _, col := range capColumnKeys() {
			if excluded[col] {
				row[col] = resolveCapabilities(nil)[def.Key][col]
				continue
			}
			switch col {
			case "level":
				row[col] = clampInt(raw[col], -1, 10)
			case "vip":
				row[col] = clampInt(raw[col], -1, 2)
			default:
				row[col] = truthy(raw[col])
			}
		}
		out[def.Key] = row
	}
	return out
}

func clampInt(v any, min, max int) int {
	n := asInt(v, min)
	if n < min {
		return min
	}
	if n > max {
		return max
	}
	return n
}

func asInt(v any, fallback int) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		n := 0
		neg := false
		for i, r := range x {
			if i == 0 && r == '-' {
				neg = true
				continue
			}
			if r < '0' || r > '9' {
				return fallback
			}
			n = n*10 + int(r-'0')
		}
		if neg {
			n = -n
		}
		return n
	}
	return fallback
}

func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case int:
		return x != 0
	case string:
		return x == "1" || x == "true"
	}
	return false
}

// capGroups 按前缀分组，供 SPA 渲染。
func capGroups(matrix map[string]map[string]any) []map[string]any {
	buckets := map[string][]map[string]any{}
	titles := []struct{ key, title string }{
		{"user", "用户治理"}, {"post", "投稿权限"}, {"comment", "评论权限"},
		{"upload", "上传权限"}, {"download", "下载权限"},
	}
	defs := capDefinitions()
	for _, def := range defs {
		buckets[def.Group] = append(buckets[def.Group], map[string]any{
			"cap_id":          def.Key,
			"label":           def.Label,
			"visible_columns": visibleColumns(def),
			"values":          matrix[def.Key],
		})
	}
	out := make([]map[string]any, 0, len(titles))
	for _, t := range titles {
		items := buckets[t.key]
		sort.SliceStable(items, func(i, j int) bool { return false })
		out = append(out, map[string]any{"key": t.key, "title": t.title, "items": items})
	}
	return out
}

func visibleColumns(def capDef) []string {
	excluded := map[string]bool{}
	for _, ex := range def.ExcludeRoles {
		excluded[ex] = true
	}
	var out []string
	for _, col := range capColumnKeys() {
		if !excluded[col] {
			out = append(out, col)
		}
	}
	return out
}
