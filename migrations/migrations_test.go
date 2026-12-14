package migrations

import (
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
)

// 这些测试不连数据库：它们只验证迁移文件本身的形状与 goose 解析契约。
// 真实的 Up/Down 执行需要 PostgreSQL（见 make test-integration），
// 在没有 Docker 的环境里必须靠这里把「非法 SQL 文件被嵌进二进制」挡在编译期之外。

// migrateFiles 读取内嵌的 sql/*.sql。
func migrateFiles(t *testing.T) map[string]string {
	t.Helper()
	files, err := Core()
	if err != nil {
		t.Fatalf("读取内嵌迁移失败: %v", err)
	}
	out := map[string]string{}
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		t.Fatalf("列出迁移目录失败: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		b, err := fs.ReadFile(files, e.Name())
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", e.Name(), err)
		}
		out[e.Name()] = string(b)
	}
	return out
}

// TestMigrationVersionsUnique 确保安装基线存在且版本号严格递增、不重复。
//
// 基线 00001 是全新安装的唯一入口；其后允许追加增量迁移（例如 00002 运维中心）。
// 版本号必须严格递增，避免 goose 在同一版本号上二选一。
func TestMigrationVersionsUnique(t *testing.T) {
	names, err := List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(names) == 0 || names[0] != "00001_baseline.sql" {
		t.Fatalf("首个迁移必须是 00001_baseline.sql，实际 %v", names)
	}
	prev := int64(0)
	for _, name := range names {
		v, err := goose.NumericComponent(name)
		if err != nil {
			t.Fatalf("%s 版本号无法解析: %v", name, err)
		}
		if v <= prev {
			t.Fatalf("迁移版本号必须严格递增：%s(%d) 未大于前一个 %d", name, v, prev)
		}
		prev = v
	}
}

// TestMigrationFileShape 校验每个迁移的 goose 注解结构，并挡住 Markdown 文档被误存为 .sql。
func TestMigrationFileShape(t *testing.T) {
	for name, content := range migrateFiles(t) {
		t.Run(name, func(t *testing.T) {
			lines := strings.Split(content, "\n")
			first := ""
			for _, l := range lines {
				if strings.TrimSpace(l) != "" {
					first = strings.TrimSpace(l)
					break
				}
			}
			if first != "-- +goose Up" {
				t.Fatalf("首个非空行必须是 '-- +goose Up'，实际为 %q", first)
			}
			if strings.Contains(content, "```") {
				t.Fatal("文件含 Markdown 代码围栏（```），说明是文档而非迁移脚本")
			}
			if regexp.MustCompile(`(?m)^package\s+\w+`).MatchString(content) {
				t.Fatal("文件含 Go 源码（package 声明），说明是文档而非迁移脚本")
			}
			begin := strings.Count(content, "-- +goose StatementBegin")
			end := strings.Count(content, "-- +goose StatementEnd")
			if begin != end {
				t.Fatalf("StatementBegin(%d) 与 StatementEnd(%d) 数量不匹配", begin, end)
			}
			if begin == 0 {
				t.Fatal("缺少 StatementBegin/StatementEnd 包裹")
			}
			if n := strings.Count(content, "-- +goose Down"); n != 1 {
				t.Fatalf("-- +goose Down 应恰好出现一次，实际 %d 次", n)
			}
			down := content[strings.Index(content, "-- +goose Down"):]
			down = strings.Replace(down, "-- +goose Down", "", 1)
			down = regexp.MustCompile(`(?m)^\s*--.*$`).ReplaceAllString(down, "")
			if strings.TrimSpace(down) == "" {
				t.Fatal("Down 段为空：回滚会静默失败")
			}
		})
	}
}

// TestBaselineSchemaContract 校验基线包含运行时必须的核心表和最终修正列。
func TestBaselineSchemaContract(t *testing.T) {
	content := migrateFiles(t)["00001_baseline.sql"]
	if !strings.Contains(content, "CREATE TABLE novel_books") {
		t.Fatal("基线缺少 novel_books")
	}
	if !strings.Contains(content, "CREATE TABLE service_instances") {
		t.Fatal("基线缺少 service_instances")
	}
	if !strings.Contains(content, "CREATE TABLE media_episode_purchases") {
		t.Fatal("基线缺少小说购买凭证表")
	}
	if !strings.Contains(content, "ALTER TABLE novel_reviews") || !strings.Contains(content, "ADD COLUMN status") {
		t.Fatal("基线缺少书评审核状态列")
	}
	if !strings.Contains(content, "INSERT INTO campaigns(code,title,campaign_type") {
		t.Fatal("基线缺少默认活动种子")
	}
	up, down, ok := splitUpDown(content)
	if !ok || strings.TrimSpace(up) == "" || strings.TrimSpace(down) == "" {
		t.Fatal("基线必须同时包含非空 Up/Down")
	}
}

// splitUpDown 返回 (Up 正文, Down 正文)。
func splitUpDown(content string) (string, string, bool) {
	upIdx := strings.Index(content, "-- +goose Up")
	downIdx := strings.Index(content, "-- +goose Down")
	if upIdx < 0 || downIdx < 0 || downIdx <= upIdx {
		return "", "", false
	}
	return content[upIdx:downIdx], content[downIdx:], true
}

// extractTables 抽取 "PREFIX <name>" 形式的表名，按出现顺序返回。
func extractTables(sql, prefix string) []string {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(prefix) + `(\w+)`)
	var out []string
	for _, m := range re.FindAllStringSubmatch(sql, -1) {
		out = append(out, m[1])
	}
	return out
}

// TestListSorted 确认 List() 输出稳定排序，便于人工核对。
func TestListSorted(t *testing.T) {
	names, err := List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if !sort.SliceIsSorted(names, func(i, j int) bool { return names[i] < names[j] }) {
		t.Fatal("List() 未按文件名排序")
	}
	if got := names[0]; got != "00001_baseline.sql" {
		t.Fatalf("首个迁移应为 00001_baseline.sql，实际 %s", got)
	}
}

// TestOpsMigrationShape 校验 00002 运维中心迁移包含审计日志扩列与权限种子。
func TestOpsMigrationShape(t *testing.T) {
	files := migrateFiles(t)
	content, ok := files["00002_ops_observability.sql"]
	if !ok {
		t.Fatal("缺少 00002_ops_observability.sql")
	}
	for _, col := range []string{"category", "severity", "request_id", "result"} {
		if !strings.Contains(content, "ADD COLUMN IF NOT EXISTS "+col) {
			t.Fatalf("00002 缺少 audit_logs.%s 扩列", col)
		}
	}
	for _, perm := range []string{
		"ops.logs.read", "ops.logs.export", "ops.logs.cleanup", "ops.audit.read",
		"ops.performance.read", "ops.performance.manage", "ops.system.read", "ops.tasks.read",
	} {
		if !strings.Contains(content, "'"+perm+"'") {
			t.Fatalf("00002 缺少权限种子 %s", perm)
		}
	}
	up, down, ok := splitUpDown(content)
	if !ok || !strings.Contains(down, "DROP COLUMN IF EXISTS category") {
		t.Fatal("00002 的 Down 必须回滚新增列")
	}
	if strings.Contains(down, "DROP TABLE IF EXISTS audit_logs") {
		t.Fatal("00002 的 Down 不得删除 audit_logs 表")
	}
	_ = up
}

// TestTaskRunsMigrationShape 校验 00010 的任务历史表随系统信息页一起发布。
func TestTaskRunsMigrationShape(t *testing.T) {
	content, ok := migrateFiles(t)["00010_ops_task_runs.sql"]
	if !ok {
		t.Fatal("缺少 00010_ops_task_runs.sql")
	}
	for _, col := range []string{
		"task_id", "queue", "type", "status", "attempt",
		"duration_ms", "error", "host", "started_at", "finished_at",
	} {
		if !strings.Contains(content, col) {
			t.Fatalf("00010 缺少 ops_task_runs.%s 列", col)
		}
	}
	if !strings.Contains(content, "CREATE INDEX IF NOT EXISTS idx_ops_task_runs_started") {
		t.Fatal("00010 缺少 started_at 索引：历史列表按时间倒序分页")
	}
	up, down, ok := splitUpDown(content)
	if !ok || !strings.Contains(down, "DROP TABLE IF EXISTS ops_task_runs") {
		t.Fatal("00010 的 Down 必须删除 ops_task_runs")
	}
	_ = up
}

// TestOpsTaskManageMigrationShape 校验 00020 只新增处置权限并授予 admin，回滚完整。
func TestOpsTaskManageMigrationShape(t *testing.T) {
	content, ok := migrateFiles(t)["00020_ops_task_manage.sql"]
	if !ok {
		t.Fatal("缺少 00020_ops_task_manage.sql")
	}
	for _, want := range []string{
		"'ops.tasks.manage'", "INSERT INTO permissions", "INSERT INTO role_permissions", "r.key = 'admin'",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("00020 缺少 %q", want)
		}
	}
	up, down, ok := splitUpDown(content)
	if !ok {
		t.Fatal("00020 缺少 Up/Down 分段")
	}
	if strings.Contains(up, "DROP ") || strings.Contains(up, "ALTER TABLE") {
		t.Fatal("00020 只应新增权限，不得改动表结构")
	}
	if !strings.Contains(down, "DELETE FROM permissions") {
		t.Fatal("00020 的 Down 必须回收权限")
	}
}
