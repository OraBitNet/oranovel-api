package campaign

import (
	"testing"
	"time"
)

// fixedCST 用固定偏移的时区，避免依赖系统 tzdata，保证边界测试可复现。
var fixedCST = time.FixedZone("CST", 8*3600)

func TestCycleSpecNormalize(t *testing.T) {
	t.Run("空 Kind 默认 daily 且补齐时区", func(t *testing.T) {
		got, err := CycleSpec{}.Normalize(fixedCST)
		if err != nil {
			t.Fatalf("不应报错: %v", err)
		}
		if got.Kind != CycleDaily {
			t.Fatalf("Kind = %q, want %q", got.Kind, CycleDaily)
		}
		if got.Timezone != fixedCST.String() {
			t.Fatalf("Timezone = %q, want %q", got.Timezone, fixedCST.String())
		}
	})

	t.Run("四种合法周期均通过", func(t *testing.T) {
		for _, kind := range []string{CycleOnce, CycleDaily, CycleWeekly, CycleMonthly} {
			if _, err := (CycleSpec{Kind: kind}).Normalize(fixedCST); err != nil {
				t.Fatalf("周期 %s 应合法: %v", kind, err)
			}
		}
	})

	t.Run("非法周期类型报错", func(t *testing.T) {
		if _, err := (CycleSpec{Kind: "yearly"}).Normalize(fixedCST); err == nil {
			t.Fatal("非法周期类型应报错")
		}
	})

	t.Run("非法时区报错", func(t *testing.T) {
		if _, err := (CycleSpec{Kind: CycleDaily, Timezone: "Mars/Phobos"}).Normalize(fixedCST); err == nil {
			t.Fatal("非法时区应报错")
		}
	})

	t.Run("显式合法时区保留", func(t *testing.T) {
		got, err := (CycleSpec{Kind: CycleDaily, Timezone: "UTC"}).Normalize(fixedCST)
		if err != nil {
			t.Fatalf("不应报错: %v", err)
		}
		if got.Timezone != "UTC" {
			t.Fatalf("Timezone = %q, want UTC", got.Timezone)
		}
	})
}

func TestCycleSpecKey(t *testing.T) {
	t.Run("once 恒为 all", func(t *testing.T) {
		got, err := (CycleSpec{Kind: CycleOnce}).Key(time.Date(2026, 1, 1, 0, 0, 0, 0, fixedCST), fixedCST)
		if err != nil {
			t.Fatalf("不应报错: %v", err)
		}
		if got != "all" {
			t.Fatalf("once 周期键 = %q, want all", got)
		}
	})

	t.Run("daily 跨零点切分", func(t *testing.T) {
		before := time.Date(2026, 1, 1, 23, 59, 0, 0, fixedCST)
		after := time.Date(2026, 1, 2, 0, 1, 0, 0, fixedCST)
		k1, err := (CycleSpec{Kind: CycleDaily}).Key(before, fixedCST)
		if err != nil {
			t.Fatalf("不应报错: %v", err)
		}
		k2, err := (CycleSpec{Kind: CycleDaily}).Key(after, fixedCST)
		if err != nil {
			t.Fatalf("不应报错: %v", err)
		}
		if k1 != "20260101" || k2 != "20260102" {
			t.Fatalf("daily 周期键 = %q / %q, want 20260101 / 20260102", k1, k2)
		}
		if k1 == k2 {
			t.Fatal("跨零点应属于不同周期键")
		}
	})

	t.Run("weekly 按 ISO 周以周一为起点", func(t *testing.T) {
		// 2026-01-04 是周日（属于 ISO 2026-W01），2026-01-05 是周一（W02）。
		sunday := time.Date(2026, 1, 4, 23, 59, 0, 0, fixedCST)
		monday := time.Date(2026, 1, 5, 0, 1, 0, 0, fixedCST)
		k1, err := (CycleSpec{Kind: CycleWeekly}).Key(sunday, fixedCST)
		if err != nil {
			t.Fatalf("不应报错: %v", err)
		}
		k2, err := (CycleSpec{Kind: CycleWeekly}).Key(monday, fixedCST)
		if err != nil {
			t.Fatalf("不应报错: %v", err)
		}
		if k1 != "2026W01" || k2 != "2026W02" {
			t.Fatalf("weekly 周期键 = %q / %q, want 2026W01 / 2026W02", k1, k2)
		}
	})

	t.Run("monthly 跨月切分", func(t *testing.T) {
		endJan := time.Date(2026, 1, 31, 23, 59, 0, 0, fixedCST)
		startFeb := time.Date(2026, 2, 1, 0, 1, 0, 0, fixedCST)
		k1, err := (CycleSpec{Kind: CycleMonthly}).Key(endJan, fixedCST)
		if err != nil {
			t.Fatalf("不应报错: %v", err)
		}
		k2, err := (CycleSpec{Kind: CycleMonthly}).Key(startFeb, fixedCST)
		if err != nil {
			t.Fatalf("不应报错: %v", err)
		}
		if k1 != "202601" || k2 != "202602" {
			t.Fatalf("monthly 周期键 = %q / %q, want 202601 / 202602", k1, k2)
		}
	})

	t.Run("非法周期类型报错", func(t *testing.T) {
		if _, err := (CycleSpec{Kind: "yearly"}).Key(time.Now(), fixedCST); err == nil {
			t.Fatal("非法周期类型应报错")
		}
	})

	t.Run("非法时区报错", func(t *testing.T) {
		if _, err := (CycleSpec{Kind: CycleDaily, Timezone: "Mars/Phobos"}).Key(time.Now(), fixedCST); err == nil {
			t.Fatal("非法时区应报错")
		}
	})
}
