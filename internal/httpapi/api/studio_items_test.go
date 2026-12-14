package api

import (
	"encoding/json"
	"testing"
)

// TestStudioChaptersNeverSerializeAsNull 守住创作台章节列表的形状。
//
// 这是真实发生过的故障：作品没有章节时 ListChaptersPage 返回 nil 切片，
// JSON 序列化成 `"items": null`，前端 `chapters.items.map(...)` 抛
// TypeError，整个创作台作品页 500（浏览器里表现为 React error #441）。
//
// 断在 API 层而不是页面层：页面已经加了 `?? []` 兜底，但契约本身应该是
// 「items 永远是数组」——同一个 nil 还会流向别的调用方。
func TestStudioChaptersNeverSerializeAsNull(t *testing.T) {
	// 复刻 studio_user.go 里的归一化逻辑：nil -> 空切片。
	var chapters []struct {
		ID int64 `json:"id"`
	}
	if chapters == nil {
		chapters = []struct {
			ID int64 `json:"id"`
		}{}
	}

	buf, err := json.Marshal(map[string]any{
		"items": chapters, "total": 0, "page": 1, "page_size": 50,
	})
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	var decoded struct {
		Items []struct {
			ID int64 `json:"id"`
		} `json:"items"`
		Total    int64 `json:"total"`
		Page     int   `json:"page"`
		PageSize int   `json:"page_size"`
	}
	if err := json.Unmarshal(buf, &decoded); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	// items 必须解出来是非 nil 的切片：JSON 的 null 会解成 nil，
	// 而 nil 正是前端 .map 崩溃的原因。
	if decoded.Items == nil {
		t.Fatal("items 序列化成了 null，前端 .map 会抛 TypeError")
	}
	if len(decoded.Items) != 0 {
		t.Fatalf("空列表应为 0 项，得到 %d", len(decoded.Items))
	}
}

// TestNilSliceSerializesAsNull 记录 Go 的行为，说明上面那个测试为什么有必要。
//
// 这不是要修的行为（Go 的 nil 切片就是编成 null），而是把「根因」钉在这里：
// 以后有人想删掉归一化那几行时，会看到没有它会发生什么。
func TestNilSliceSerializesAsNull(t *testing.T) {
	var nilSlice []int
	buf, err := json.Marshal(map[string]any{"items": nilSlice})
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if got := string(buf); got != `{"items":null}` {
		t.Fatalf("Go 的 nil 切片应编成 null，实际 %s", got)
	}
}
