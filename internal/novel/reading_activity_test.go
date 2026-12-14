package novel

import (
	"encoding/json"
	"testing"
)

// UserReadingStats 与 ReadActivityDay 是 /user/me/reading-activity 的响应体，
// 字段名由前端（oranovel-web src/lib/api/site.ts 的 ReadingActivity）直接消费。
//
// Go 默认用字段名做 JSON key，所以缺 json tag 会静默序列化成 PascalCase：
// 前端拿到 undefined，NaN 一路传进 UI，渲染期 setState 不收敛，
// React 抛 #301「Rendered more hooks than during the previous render」。
// 这个测试把契约钉住，避免日后再被「顺手」改回去。

func TestUserReadingStatsJSONKeys(t *testing.T) {
	var got map[string]any
	raw, err := json.Marshal(UserReadingStats{
		TotalChapters: 3,
		TotalBooks:    1,
		TotalSeconds:  7200,
		Last30Seconds: 3600,
		ActiveDays:    5,
		CurrentStreak: 2,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// 前端契约：全部 snake_case。
	want := []string{
		"total_chapters", "total_books", "total_seconds",
		"last30_seconds", "active_days", "current_streak",
	}
	for _, key := range want {
		value, ok := got[key]
		if !ok {
			t.Fatalf("缺少键 %q：响应体是 %s（缺 json tag 时会序列化成 PascalCase，前端会拿到 undefined）", key, raw)
		}
		if number, ok := value.(float64); !ok || number < 0 {
			t.Fatalf("键 %q 期望非负数字，得到 %v", key, value)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("键数量是 %d，期望 %d：%s", len(got), len(want), raw)
	}
}

func TestReadActivityDayJSONKeys(t *testing.T) {
	raw, err := json.Marshal(ReadActivityDay{Date: "2026-11-27", Minutes: 12})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// date/count 是前端 fillActivityDays 读取的两个键；Seconds 是 json:"-"，
	// 不该出现在响应里，否则同一份数据有两个真相。
	if got["date"] != "2026-11-27" {
		t.Fatalf("date = %v，期望 2026-11-27", got["date"])
	}
	if got["count"] != float64(12) {
		t.Fatalf("count = %v，期望 12（分钟）", got["count"])
	}
	if _, leaked := got["Seconds"]; leaked {
		t.Fatalf("Seconds 不该序列化到响应里：%s", raw)
	}
	if _, leaked := got["seconds"]; leaked {
		t.Fatalf("seconds 不该序列化到响应里：%s", raw)
	}
}
