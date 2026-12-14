package ops

import (
	"bytes"
	"context"
	"encoding/csv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestCacheCleanerValidate(t *testing.T) {
	c := NewCacheCleaner(nil)

	// 默认（空）= 全部白名单
	got, err := c.validate(nil)
	if err != nil || len(got) != len(AllowedPrefixes()) {
		t.Fatalf("空请求应返回全部白名单: %v %v", got, err)
	}

	// 非白名单前缀拒绝
	if _, err := c.validate([]string{"user:session:"}); err == nil {
		t.Fatal("非白名单前缀应被拒绝")
	}

	// 禁止前缀优先报错
	for _, bad := range []string{"asynq:", "rl:", "oranovel:setting:", "oranovel_session"} {
		if _, err := c.validate([]string{bad}); err == nil {
			t.Fatalf("%q 应被保护名单拒绝", bad)
		}
	}

	// 合法子集
	got, err = c.validate([]string{"lb:", "rec:"})
	if err != nil || len(got) != 2 {
		t.Fatalf("合法子集被拒绝: %v %v", got, err)
	}
}

func TestCacheCleanerWhitelistDoesNotContainCritical(t *testing.T) {
	for _, p := range AllowedPrefixes() {
		for _, bad := range forbiddenPrefixes {
			if strings.HasPrefix(p, bad) {
				t.Fatalf("白名单前缀 %q 与保护名单 %q 冲突", p, bad)
			}
		}
	}
}

func TestCacheCleanerPreviewAndClean(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	ctx := context.Background()

	rdb.Set(ctx, "lb:hot:1", "x", 0)
	rdb.Set(ctx, "lb:hot:2", "x", 0)
	rdb.Set(ctx, "rec:pool:cand:1", "x", 0)
	rdb.Set(ctx, "asynq:{default}:pending", "x", 0)
	rdb.Set(ctx, "rl:admin:1:2", "x", 0)

	c := NewCacheCleaner(rdb)
	preview, err := c.Preview(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Total != 3 {
		t.Fatalf("预览应只统计白名单键（3），实际 %d: %+v", preview.Total, preview.Prefixes)
	}

	res, err := c.Clean(ctx, []string{"lb:"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 2 {
		t.Fatalf("应删除 2 个 lb: 键，实际 %d", res.Total)
	}
	// 受保护键必须存活
	if n := mr.Exists("asynq:{default}:pending"); !n {
		t.Fatal("asynq 键被误删")
	}
	if n := mr.Exists("rl:admin:1:2"); !n {
		t.Fatal("限流键被误删")
	}
	if n := mr.Exists("rec:pool:cand:1"); !n {
		t.Fatal("未请求的前缀被误删")
	}
}

func TestExporterValidateLimits(t *testing.T) {
	e := NewExporter(nil, ExportLimits{MaxDays: 7, MaxRows: 100})
	now := time.Now()
	f, err := e.Validate(LogFilter{From: now.Add(-3 * 24 * time.Hour), To: now})
	if err != nil {
		t.Fatalf("范围内应通过: %v", err)
	}
	if f.From.IsZero() || f.To.IsZero() {
		t.Fatal("Validate 应补齐边界")
	}

	if _, err := e.Validate(LogFilter{From: now.Add(-30 * 24 * time.Hour), To: now}); err != ErrExportTooLarge {
		t.Fatalf("超范围应拒绝，实际 %v", err)
	}

	// 缺省边界应回落到最近 24h
	f, err = e.Validate(LogFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if f.To.Sub(f.From) > 25*time.Hour {
		t.Fatalf("默认窗口应约 24h，实际 %v", f.To.Sub(f.From))
	}
}

func TestExporterCSVFromRing(t *testing.T) {
	ring := NewRing(50)
	handleRecord(ring, newRecord("warn", "磁盘空间不足, 请处理"))
	q := NewLogQuerier(nil, ring, nil)
	e := NewExporter(q, ExportLimits{MaxDays: 7, MaxRows: 100})

	var buf bytes.Buffer
	now := time.Now()
	n, err := e.Export(context.Background(), &buf, LogFilter{
		Category: CategorySystem, From: now.Add(-time.Minute), To: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("应导出 1 行，实际 %d", n)
	}

	rows, err := csv.NewReader(bytes.NewReader(buf.Bytes())).ReadAll()
	if err != nil {
		t.Fatalf("生成的不是合法 CSV: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("应有表头+1 行，实际 %d", len(rows))
	}
	if strings.Join(rows[0], ",") != strings.Join(csvHeader, ",") {
		t.Fatalf("表头不符: %v", rows[0])
	}
	// 含逗号的消息必须被正确引用并原样还原
	if rows[1][9] != "磁盘空间不足, 请处理" {
		t.Fatalf("CSV 转义失败: %q", rows[1][9])
	}
}

func TestExporterRowCap(t *testing.T) {
	ring := NewRing(50)
	for i := 0; i < 10; i++ {
		handleRecord(ring, newRecord("info", "x"))
	}
	q := NewLogQuerier(nil, ring, nil)
	e := NewExporter(q, ExportLimits{MaxDays: 7, MaxRows: 3})

	now := time.Now()
	var buf bytes.Buffer
	_, err := e.Export(context.Background(), &buf, LogFilter{
		Category: CategorySystem, From: now.Add(-time.Minute), To: now.Add(time.Minute),
	})
	if err != ErrExportTooLarge {
		t.Fatalf("超过行数上限应报错，实际 %v", err)
	}
}

func TestExporterNilSafety(t *testing.T) {
	var e *Exporter
	if _, err := e.Export(context.Background(), &bytes.Buffer{}, LogFilter{}); err == nil {
		t.Fatal("nil exporter 应报错")
	}
}
