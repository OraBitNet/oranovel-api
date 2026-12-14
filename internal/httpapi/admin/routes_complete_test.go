package admin

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestAllAdminHandlersAreRouted 防止「handler 已实现但从未挂路由」的问题再次发生。
//
// 重构期间曾出现过一整批 admin handler 存在、但 admin.go 里没有对应注册的情况，
// 表现为后台页面全部 404 且无人察觉（编译与既有测试都不会失败）。
// 这里用静态检查把这种断链挡在测试阶段。
//
// 例外：明确不对外暴露的 handler 列在 allowlist 中，附原因。
func TestAllAdminHandlersAreRouted(t *testing.T) {
	var unexposed = map[string]string{
		// 页面布局/区块装修接口：前端尚未接入对应的编辑页面，
		// 需要时再连同 UI 一起开放，避免暴露无界面的写接口。
		"AdminListBlocks":        "前端未接入",
		"AdminListPageLayouts":   "前端未接入",
		"AdminGetPageLayout":     "前端未接入",
		"AdminSavePageLayout":    "前端未接入",
		"AdminPreviewPageLayout": "前端未接入",
	}

	handlers := scanAdminHandlers(t)
	if len(handlers) == 0 {
		t.Fatal("未扫描到任何 admin handler，检查测试本身")
	}

	routes := readFile(t, "admin.go")

	var missing []string
	for _, h := range handlers {
		if _, ok := unexposed[h]; ok {
			continue
		}
		if !strings.Contains(routes, "d."+h+"") {
			missing = append(missing, h)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("以下 admin handler 已实现但 admin.go 未注册路由：\n  %s",
			strings.Join(missing, "\n  "))
	}
}

var adminHandlerRe = regexp.MustCompile(`func \(d \*Deps\) (Admin[A-Za-z0-9]+)\(`)

func scanAdminHandlers(t *testing.T) []string {
	t.Helper()
	dir := "../api"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", dir, err)
	}
	seen := map[string]bool{}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		b, err := os.ReadFile(dir + "/" + e.Name())
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", e.Name(), err)
		}
		for _, m := range adminHandlerRe.FindAllStringSubmatch(string(b), -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				out = append(out, m[1])
			}
		}
	}
	return out
}

func readFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", name, err)
	}
	return string(b)
}
