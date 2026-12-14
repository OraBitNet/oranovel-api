package level

import "testing"

func TestLevelForExp(t *testing.T) {
	th := DefaultThresholds(5) // (N-1)×500×N → 0, 1000, 3000, 6000, 10000
	cases := []struct {
		exp  int64
		want int
	}{
		{0, 1}, {999, 1}, {1000, 2}, {2999, 2}, {3000, 3}, {5999, 3}, {6000, 4}, {99999, 5},
	}
	for _, c := range cases {
		if got := LevelForExp(c.exp, th); got != c.want {
			t.Fatalf("LevelForExp(%d) = %d, want %d", c.exp, got, c.want)
		}
	}
	if LevelForExp(100, nil) != 1 {
		t.Fatal("empty thresholds should be level 1")
	}
}

func TestParseThresholds(t *testing.T) {
	got := ParseThresholds("2:100\n3:300\n4:600", 4)
	want := []int64{0, 100, 300, 600}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("threshold[%d] = %d, want %d", i, got[i], want[i])
		}
	}
	// 非法行被忽略，缺失等级回落默认值并保持单调：
	// 2 级回落默认 1000，4 级给定 200 但低于前值，被抬到 3000。
	got = ParseThresholds("2:abc\n4:200", 4)
	if got[0] != 0 || got[1] != 1000 || got[3] != 3000 {
		t.Fatalf("fallback thresholds = %v", got)
	}
	if got[1] < got[0] || got[2] < got[1] || got[3] < got[2] {
		t.Fatalf("thresholds not monotonic: %v", got)
	}
	// 倒序输入被纠正为不减。
	got = ParseThresholds("2:900\n3:100", 3)
	if got[2] < got[1] {
		t.Fatalf("thresholds should be non-decreasing: %v", got)
	}
}

func TestSanitizeReason(t *testing.T) {
	cases := map[string]string{
		"forum_topic": "forum_topic",
		"Forum-Topic": "forum_topic",
		"  奖励 经验 ":    "reward",
		"":            "reward",
	}
	for in, want := range cases {
		if got := sanitizeReason(in); got != want {
			t.Fatalf("sanitizeReason(%q) = %q, want %q", in, got, want)
		}
	}
	if len(sanitizeReason(string(make([]byte, 200))+"x")) > 64 {
		t.Fatal("reason should be truncated to 64 chars")
	}
}
