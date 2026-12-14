package database

import "testing"

// 运维中心的按表统计依赖这里从原生 SQL 里认出表名；认不出就会全挤进 unknown，
// 页面上的 Treemap 与数据表便失去意义。用例取自仓库里真实出现的写法。
func TestTableFromSQL(t *testing.T) {
	cases := []struct {
		sql  string
		want string
	}{
		{"SELECT id FROM audit_logs WHERE created_at >= $1", "audit_logs"},
		{"select count(*) from financial_flows where created_at >= $1", "financial_flows"},
		{"SELECT *\n\t\tFROM settings\n\t\tWHERE domain = $1", "settings"},
		{`SELECT * FROM "public"."orders" WHERE id = $1`, "orders"},
		{`SELECT * FROM public.orders o WHERE o.id = $1`, "orders"},
		{"INSERT INTO membership_events (user_id) VALUES ($1) ON CONFLICT DO NOTHING", "membership_events"},
		{"UPDATE audit_logs SET severity = 'info' WHERE category = ''", "audit_logs"},
		{"DELETE FROM media_attachments WHERE status = 'orphan'", "media_attachments"},
		{"WITH x AS (SELECT 1) SELECT * FROM x", "x"},
		{"SELECT FROM NOW()", ""},
		{"SELECT 1", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := tableFromSQL(c.sql); got != c.want {
			t.Errorf("tableFromSQL(%q) = %q，期望 %q", c.sql, got, c.want)
		}
	}
}

func TestLeadingTableNameRejectsSubquery(t *testing.T) {
	if got := leadingTableName("(SELECT 1) AS t"); got != "" {
		t.Fatalf("子查询不应识别为表名，得到 %q", got)
	}
	if got := leadingTableName("  orders o"); got != "orders" {
		t.Fatalf("带别名应取 orders，得到 %q", got)
	}
}
