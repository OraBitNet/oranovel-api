package setting

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"git.orabit.net/orabit/oranovel-api/internal/schema"
)

// newTestFacade 在真实 PostgreSQL 上开一个事务，测试结束后整体回滚，
// 不碰库里的既有数据。没有可用数据库时跳过。
func newTestFacade(t *testing.T) *Facade {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://jio:jio@127.0.0.1:55432/jio?sslmode=disable"
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Skipf("测试库不可用，跳过: %v", err)
	}
	if err := db.Exec(`SELECT 1 FROM settings LIMIT 1`).Error; err != nil && err != gorm.ErrRecordNotFound {
		if pingErr := db.Raw("SELECT 1").Scan(new(int)).Error; pingErr != nil {
			t.Skipf("测试库不可用，跳过: %v", pingErr)
		}
	}
	// gorm 的 Session 默认不会在结束时自动回滚；显式包一层事务并在清理时 rollback。
	tx := db.Begin()
	if tx.Error != nil {
		t.Skipf("无法开启事务，跳过: %v", tx.Error)
	}
	t.Cleanup(func() { _ = tx.Rollback().Error })
	if err := tx.Exec(`CREATE TABLE IF NOT EXISTS settings (
		domain varchar(64) PRIMARY KEY,
		value jsonb NOT NULL DEFAULT '{}'::jsonb,
		updated_by bigint NOT NULL DEFAULT 0,
		updated_at timestamptz NOT NULL DEFAULT now()
	)`).Error; err != nil {
		t.Skipf("无法建表，跳过: %v", err)
	}
	if err := tx.Exec(`DELETE FROM settings WHERE domain IN ('global', 'payment')`).Error; err != nil {
		t.Skipf("settings 表不可用，跳过: %v", err)
	}
	reg := schema.NewRegistry()
	return NewFacade(tx, nil, reg, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// TestSaveSectionCreatesMissingDomainRow 是「保存后刷新就丢失」的回归测试。
//
// settings 表的行按 domain 懒创建：首次保存时表里还没有这一行。
// 旧实现把查询错误复用给 json.Marshal，导致 first-write 永远走 UPDATE 分支、
// 影响 0 行，接口返回 200 但什么都没写进去。
func TestSaveSectionCreatesMissingDomainRow(t *testing.T) {
	f := newTestFacade(t)
	ctx := context.Background()

	if _, err := f.SaveSection(ctx, "global", "common", map[string]any{
		"site_name": "测试站点",
		"site_url":  "https://example.com",
	}, nil, 7); err != nil {
		t.Fatalf("首次保存失败: %v", err)
	}

	// jsonb 直接扫进 []byte 会失败，取文本再解析。
	var raw string
	if err := f.db.WithContext(ctx).Raw(
		"SELECT value::text FROM settings WHERE domain = 'global'").Scan(&raw).Error; err != nil || raw == "" {
		var count int64
		_ = f.db.WithContext(ctx).Raw("SELECT COUNT(*) FROM settings WHERE domain = 'global'").Scan(&count).Error
		t.Fatalf("settings 里没有写入 global 行 (count=%d, err=%v)", count, err)
	}
	var stored map[string]map[string]any
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		t.Fatalf("解析 settings 失败: %v", err)
	}
	if got := stored["common"]["site_name"]; got != "测试站点" {
		t.Fatalf("site_name = %v, want 测试站点", got)
	}

	// 再读一次必须拿到同样的值（之前正是这里读到默认值）。
	values, err := f.DomainValues(ctx, "global")
	if err != nil {
		t.Fatalf("读取设置失败: %v", err)
	}
	if got := values["common"]["site_name"]; got != "测试站点" {
		t.Fatalf("重新读取 site_name = %v, want 测试站点", got)
	}
}

// TestSaveSectionMergesIntoExistingDomain 确认同一域不同 section 是合并写入。
func TestSaveSectionMergesIntoExistingDomain(t *testing.T) {
	f := newTestFacade(t)
	ctx := context.Background()

	if _, err := f.SaveSection(ctx, "payment", "recharge", map[string]any{
		"custom_min": 5,
	}, nil, 1); err != nil {
		t.Fatalf("首次保存失败: %v", err)
	}
	if _, err := f.SaveSection(ctx, "payment", "gateway", map[string]any{
		"currency": "CNY",
	}, nil, 1); err != nil {
		t.Fatalf("第二次保存失败: %v", err)
	}

	values, err := f.DomainValues(ctx, "payment")
	if err != nil {
		t.Fatalf("读取设置失败: %v", err)
	}
	if v, _ := values["recharge"]["custom_min"].(float64); v != 5 {
		t.Fatalf("recharge.custom_min 丢失: %v", values["recharge"]["custom_min"])
	}
	if values["gateway"]["currency"] != "CNY" {
		t.Fatalf("gateway.currency 丢失: %v", values["gateway"]["currency"])
	}
}
