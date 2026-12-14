package ops_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/ops"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// insertAudit 写入一条审计记录并返回 id。
func insertAudit(t *testing.T, db *gorm.DB, category, severity, action string, actor int64, created time.Time) int64 {
	t.Helper()
	var id int64
	err := db.Raw(`
		INSERT INTO audit_logs (actor_id, action, target_type, target_id, ip, ua, payload,
			category, severity, request_id, result, created_at)
		VALUES (?, ?, 'novel_book', '42', '127.0.0.1', 'test', '{"token":"should-mask"}', ?, ?, 'req-1', 'success', ?)
		RETURNING id`,
		actor, action, category, severity, created).Scan(&id).Error
	if err != nil {
		t.Fatalf("插入审计记录失败: %v", err)
	}
	return id
}

func TestAuditLogQueryFilters(t *testing.T) {
	db := testdb.Start(t)
	q := ops.NewLogQuerier(db, nil, nil)
	now := time.Now().UTC()

	opID := insertAudit(t, db, "operation", "info", "novel.book.update", 7, now.Add(-time.Hour))
	insertAudit(t, db, "security", "warn", "auth.login.failed", 0, now.Add(-time.Hour))
	insertAudit(t, db, "operation", "error", "ops.performance.gc", 7, now.Add(-48*time.Hour))

	ctx := context.Background()

	// 按分类
	page, err := q.Query(ctx, ops.LogFilter{Category: "operation"})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 {
		t.Fatalf("operation 应有 2 条，实际 %d", page.Total)
	}

	// 按级别 + 操作者 + 时间范围
	page, err = q.Query(ctx, ops.LogFilter{
		Category: "operation", Severity: "info", ActorID: 7,
		From: now.Add(-2 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || page.Items[0].Action != "novel.book.update" {
		t.Fatalf("组合过滤失败: %+v", page)
	}

	// 详情必须脱敏
	item, ok, err := q.Get(ctx, "operation", fmt.Sprint(opID))
	if err != nil || !ok {
		t.Fatalf("详情读取失败: %v %v", ok, err)
	}
	if item.Metadata["token"] != "***" {
		t.Fatalf("详情未脱敏: %+v", item.Metadata)
	}
	if item.RequestID != "req-1" {
		t.Fatalf("request_id 丢失: %q", item.RequestID)
	}

	// 未指定分类时只返回 operation+security
	page, _ = q.Query(ctx, ops.LogFilter{})
	if page.Total != 3 {
		t.Fatalf("默认分类应合并 operation+security，实际 %d", page.Total)
	}
}

func TestCleanupOnlyTouchesAllowedCategory(t *testing.T) {
	db := testdb.Start(t)
	cleaner := ops.NewCleaner(db)
	now := time.Now().UTC()

	oldOp := insertAudit(t, db, "operation", "info", "old.op", 1, now.Add(-400*24*time.Hour))
	oldSec := insertAudit(t, db, "security", "warn", "old.sec", 1, now.Add(-400*24*time.Hour))
	newOp := insertAudit(t, db, "operation", "info", "new.op", 1, now.Add(-time.Hour))

	// 资金流水：清理绝不应触碰
	if err := db.Exec(`
		INSERT INTO financial_flows (flow_number, operation_key, event_type, metadata, created_at)
		VALUES ('F0001', 'op-1', 'purchase', '{}', ?)`, now.Add(-400*24*time.Hour)).Error; err != nil {
		t.Fatalf("插入资金流水失败: %v", err)
	}
	var flowCountBefore int64
	db.Raw("SELECT COUNT(*) FROM financial_flows").Scan(&flowCountBefore)

	// 预览不删除
	dry, err := cleaner.Clean(context.Background(), "operation", now.Add(-100*24*time.Hour), true)
	if err != nil {
		t.Fatal(err)
	}
	if dry.Deleted != 1 {
		t.Fatalf("预览应报告 1 条，实际 %d", dry.Deleted)
	}
	var still int64
	db.Raw("SELECT COUNT(*) FROM audit_logs WHERE id = ?", oldOp).Scan(&still)
	if still != 1 {
		t.Fatal("dry-run 删除了记录")
	}

	// 执行清理
	res, err := cleaner.Clean(context.Background(), "operation", now.Add(-100*24*time.Hour), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 || res.Batches < 1 {
		t.Fatalf("清理结果错误: %+v", res)
	}

	var remainingOld, remainingNew int64
	db.Raw("SELECT COUNT(*) FROM audit_logs WHERE id = ?", oldOp).Scan(&remainingOld)
	db.Raw("SELECT COUNT(*) FROM audit_logs WHERE id = ?", newOp).Scan(&remainingNew)
	if remainingOld != 0 {
		t.Fatal("过期 operation 记录未被清理")
	}
	if remainingNew != 1 {
		t.Fatal("未过期的 operation 记录被误删")
	}

	// 安全类不在本次清理范围
	var secLeft int64
	db.Raw("SELECT COUNT(*) FROM audit_logs WHERE id = ?", oldSec).Scan(&secLeft)
	if secLeft != 1 {
		t.Fatal("清理 operation 时误删了 security 记录")
	}

	// 资金流水行数不变
	var flowCountAfter int64
	db.Raw("SELECT COUNT(*) FROM financial_flows").Scan(&flowCountAfter)
	if flowCountAfter != flowCountBefore {
		t.Fatalf("资金流水被清理影响: before=%d after=%d", flowCountBefore, flowCountAfter)
	}
}

func TestFinancialAuditIsReadOnlyAndJoinsEntries(t *testing.T) {
	db := testdb.Start(t)
	q := ops.NewLogQuerier(db, nil, nil)
	ctx := context.Background()

	// 造一笔最小账务：transaction + 两条分录 + 流水头。
	var txID int64
	if err := db.Raw(`
		INSERT INTO ledger_transactions (operation_key, payload_hash, reason, ref_type, ref_key, metadata)
		VALUES ('itest-op-1', repeat('a', 64), 'purchase', 'novel', '1', '{}')
		RETURNING id`).Scan(&txID).Error; err != nil {
		t.Fatalf("插入账务失败: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO ledger_entries (transaction_id, line_no, user_id, asset, entry_type,
			delta_minor, balance_after_minor, remark)
		VALUES (?, 1, 100, 'balance', 'debit', -500, 9500, 'buy'),
		       (?, 2, 0, 'balance', 'credit', 500, 500, 'platform')`, txID, txID).Error; err != nil {
		t.Fatalf("插入分录失败: %v", err)
	}
	var flowID int64
	if err := db.Raw(`
		INSERT INTO financial_flows (flow_number, operation_key, event_type, ref_type, ref_key,
			order_number, ledger_transaction_id, metadata)
		VALUES ('F0002', 'itest-op-1', 'purchase', 'novel', '1', 'ORD-1', ?, '{}')
		RETURNING id`, txID).Scan(&flowID).Error; err != nil {
		t.Fatalf("插入流水头失败: %v", err)
	}

	page, err := q.Query(ctx, ops.LogFilter{Category: "financial", BusinessID: "F0002"})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || page.Items[0].Category != "financial" {
		t.Fatalf("资金审计查询失败: %+v", page)
	}

	item, ok, err := q.Get(ctx, "financial", fmt.Sprint(flowID))
	if err != nil || !ok {
		t.Fatalf("资金详情读取失败: %v %v", ok, err)
	}
	entries, _ := item.Metadata["entries"].([]map[string]any)
	if len(entries) != 2 {
		t.Fatalf("应联查 2 条分录，实际 %d: %+v", len(entries), item.Metadata)
	}

	// 清理接口必须拒绝 financial
	if _, err := ops.NewCleaner(db).Clean(ctx, "financial", time.Now(), false); err != ops.ErrCleanupForbidden {
		t.Fatalf("financial 清理应被拒绝，实际 %v", err)
	}
	// 并且数据仍在
	var n int64
	db.Raw("SELECT COUNT(*) FROM financial_flows WHERE id = ?", flowID).Scan(&n)
	if n != 1 {
		t.Fatal("资金流水被删除")
	}
}

func TestMigrationAddsOpsColumnsAndPermissions(t *testing.T) {
	db := testdb.Start(t)
	// testdb.Start 会 TRUNCATE 权限相关表（测试之间互不影响），
	// 因此这里重新执行一次迁移里的权限种子来验证语句本身可用。
	if err := db.Exec(`
		INSERT INTO roles (key, name) VALUES ('admin', '管理员'), ('editor', '编辑')
		ON CONFLICT (key) DO NOTHING;
		INSERT INTO permissions (key, name, grp) VALUES
			('ops.logs.read', '查看运维日志', 'ops'),
			('ops.logs.export', '导出运维日志', 'ops'),
			('ops.logs.cleanup', '维护与清理日志', 'ops'),
			('ops.audit.read', '查看资金审计', 'ops'),
			('ops.performance.read', '查看性能监控', 'ops'),
			('ops.performance.manage', '执行性能维护操作', 'ops'),
			('ops.system.read', '查看系统信息', 'ops'),
			('ops.tasks.read', '查看后台任务', 'ops')
		ON CONFLICT (key) DO NOTHING;
		INSERT INTO role_permissions (role_id, permission_id)
		SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
		WHERE r.key = 'admin' AND p.grp = 'ops'
		ON CONFLICT DO NOTHING;`).Error; err != nil {
		t.Fatalf("重放权限种子失败: %v", err)
	}

	var cols int64
	if err := db.Raw(`
		SELECT COUNT(*) FROM information_schema.columns
		WHERE table_name = 'audit_logs'
		  AND column_name IN ('category','severity','request_id','result')`).Scan(&cols).Error; err != nil {
		t.Fatal(err)
	}
	if cols != 4 {
		t.Fatalf("audit_logs 应新增 4 列，实际 %d", cols)
	}

	var perms int64
	if err := db.Raw(`SELECT COUNT(*) FROM permissions WHERE grp = 'ops'`).Scan(&perms).Error; err != nil {
		t.Fatal(err)
	}
	if perms != 8 {
		t.Fatalf("应有 8 个 ops.* 权限，实际 %d", perms)
	}

	// admin 角色拥有全部 ops 权限
	var adminPerms int64
	if err := db.Raw(`
		SELECT COUNT(*) FROM role_permissions rp
		JOIN roles r ON r.id = rp.role_id
		JOIN permissions p ON p.id = rp.permission_id
		WHERE r.key = 'admin' AND p.grp = 'ops'`).Scan(&adminPerms).Error; err != nil {
		t.Fatal(err)
	}
	if adminPerms != 8 {
		t.Fatalf("admin 应拥有 8 个 ops 权限，实际 %d", adminPerms)
	}

	// editor 不应获得 ops 权限
	var editorPerms int64
	if err := db.Raw(`
		SELECT COUNT(*) FROM role_permissions rp
		JOIN roles r ON r.id = rp.role_id
		JOIN permissions p ON p.id = rp.permission_id
		WHERE r.key = 'editor' AND p.grp = 'ops'`).Scan(&editorPerms).Error; err != nil {
		t.Fatal(err)
	}
	if editorPerms != 0 {
		t.Fatalf("editor 不应获得 ops 权限，实际 %d", editorPerms)
	}
}

func TestAuditRetentionKeepsSecurityLonger(t *testing.T) {
	db := testdb.Start(t)
	now := time.Now().UTC()

	// 300 天前的 operation 与 security：180 天保留期下前者应删除；
	// 安全事件按 2 倍保留期（360 天）仍在，因此保留。
	oldOp := insertAudit(t, db, "operation", "info", "old.op", 1, now.Add(-300*24*time.Hour))
	oldSec := insertAudit(t, db, "security", "warn", "old.sec", 1, now.Add(-300*24*time.Hour))

	deps := auditRetentionDeps(db)
	n, err := deps.Run(context.Background(), 180)
	if err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatalf("应至少清理 1 条，实际 %d", n)
	}

	var opLeft, secLeft int64
	db.Raw("SELECT COUNT(*) FROM audit_logs WHERE id = ?", oldOp).Scan(&opLeft)
	db.Raw("SELECT COUNT(*) FROM audit_logs WHERE id = ?", oldSec).Scan(&secLeft)
	if opLeft != 0 {
		t.Fatal("过期 operation 记录未清理")
	}
	if secLeft != 1 {
		t.Fatal("安全事件被过早清理（应按 2 倍保留期）")
	}
}
