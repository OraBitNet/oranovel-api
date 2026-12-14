package novel

import "testing"

func TestBuildPath(t *testing.T) {
	cases := []struct {
		parent string
		id     int64
		want   string
	}{
		{"", 1, "/1/"},
		{"/", 1, "/1/"},
		{"/1/", 5, "/1/5/"},
		{"/1/5/", 12, "/1/5/12/"},
		{"/1/5", 12, "/1/5/12/"}, // 父路径缺尾斜杠也要纠正
		{"/", 999999, "/999999/"},
	}
	for _, c := range cases {
		if got := buildPath(c.parent, c.id); got != c.want {
			t.Errorf("buildPath(%q, %d) = %q, 期望 %q", c.parent, c.id, got, c.want)
		}
	}
}

func TestRebasePath(t *testing.T) {
	cases := []struct {
		name           string
		path, old, new string
		want           string
	}{
		{"自身", "/1/5/", "/1/5/", "/2/", "/2/"},
		{"直接子节点", "/1/5/12/", "/1/5/", "/2/", "/2/12/"},
		{"深层后代", "/1/5/12/33/", "/1/5/", "/2/", "/2/12/33/"},
		{"非后代", "/9/5/", "/1/5/", "/2/", "/9/5/"},
		{"移动到根", "/1/5/", "/1/5/", "/7/", "/7/"},
	}
	for _, c := range cases {
		if got := rebasePath(c.path, c.old, c.new); got != c.want {
			t.Errorf("%s: rebasePath(%q,%q,%q) = %q, 期望 %q", c.name, c.path, c.old, c.new, got, c.want)
		}
	}
}

func TestIsDescendant(t *testing.T) {
	if !isDescendant("/1/5/12/", "/1/5/") {
		t.Fatal("深层节点应判定为后代")
	}
	if isDescendant("/1/5/", "/1/5/") {
		t.Fatal("节点自身不是自己的后代")
	}
	if isDescendant("/1/50/", "/1/5/") {
		t.Fatal("前缀字符串相同时必须按路径段判断（/1/50/ 不是 /1/5/ 的后代）")
	}
	if isDescendant("/1/", "") || isDescendant("", "/1/") {
		t.Fatal("空路径不构成后代关系")
	}
}

func TestPathDepth(t *testing.T) {
	cases := map[string]int{
		"/":           0,
		"":            0,
		"/1/":         1,
		"/1/5/":       2,
		"/1/5/12/":    3,
		"/1/5/12/33/": 4,
	}
	for p, want := range cases {
		if got := pathDepth(p); got != want {
			t.Errorf("pathDepth(%q) = %d, 期望 %d", p, got, want)
		}
	}
}

func TestNormalizeParentPath(t *testing.T) {
	if got := normalizeParentPath(""); got != "/" {
		t.Errorf("空父路径应为根，实际 %q", got)
	}
	if got := normalizeParentPath("/1/5"); got != "/1/5/" {
		t.Errorf("缺少尾斜杠应补齐，实际 %q", got)
	}
	if got := normalizeParentPath("/1/5/"); got != "/1/5/" {
		t.Errorf("已规范化的路径应保持，实际 %q", got)
	}
}
