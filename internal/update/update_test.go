package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// giteaStub 起一个最小的 Gitea 兼容服务。
func giteaStub(t *testing.T, latest any, list any, assets map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases/latest"):
			if latest == nil {
				http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
				return
			}
			writeJSON(w, latest)
		case strings.HasSuffix(r.URL.Path, "/releases"):
			if list == nil {
				writeJSON(w, []any{})
				return
			}
			writeJSON(w, list)
		case strings.Contains(r.URL.Path, "/releases/assets/"):
			name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			name = strings.TrimPrefix(name, "/")
			if body, ok := assets[name]; ok {
				_, _ = w.Write([]byte(body))
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func giteaReleaseJSON(tag, body string, assets ...map[string]any) map[string]any {
	return map[string]any{
		"tag_name": tag,
		"name":     tag,
		"body":     body,
		"html_url": "https://git.example.com/o/r/releases/tag/" + tag,
		"assets":   assets,
	}
}

func asset(name string, size int64) map[string]any {
	return map[string]any{"name": name, "size": size, "browser_download_url": "https://git.example.com/dl/" + name}
}

func currentPlatformAsset() string {
	return "jio-1.2.0-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
}

// otherPlatformAsset 返回一个与当前平台不同的包名（仅用于“不该被选中”的断言）。
func otherPlatformAsset() string {
	if runtime.GOOS == "windows" {
		return "jio-1.2.0-linux-amd64.tar.gz"
	}
	return "jio-1.2.0-windows-amd64.zip"
}

func TestCheckFindsPlatformAsset(t *testing.T) {
	assetName := currentPlatformAsset()
	srv := giteaStub(t, giteaReleaseJSON("v1.2.0", "修复若干问题\n最低版本: 1.1.0",
		asset(otherPlatformAsset(), 100),
		asset(assetName, 200)), nil, nil)
	c := New(srv.URL, "o/r", "", "v1.0.0")
	st := c.Check(context.Background())
	if st.Error != "" {
		t.Fatal(st.Error)
	}
	if st.LatestVersion != "1.2.0" || !st.UpdateAvailable || !st.Required {
		t.Fatalf("状态 = %+v", st)
	}
	if st.MinVer != "1.1.0" {
		t.Fatalf("最低版本 = %q", st.MinVer)
	}
	if strings.Contains(st.Changelog, "最低版本") {
		t.Fatalf("更新说明里不应保留最低版本行: %q", st.Changelog)
	}
	if st.Package == nil || st.Package.Name != assetName {
		t.Fatalf("选中的安装包 = %+v (platform=%s, want=%s)", st.Package, Platform(), assetName)
	}
	if st.Repo != "o/r" || st.Platform != Platform() {
		t.Fatalf("repo/platform = %q %q", st.Repo, st.Platform)
	}
}

func TestCheckUpToDate(t *testing.T) {
	srv := giteaStub(t, giteaReleaseJSON("v1.2.0", "", asset(currentPlatformAsset(), 10)), nil, nil)
	st := New(srv.URL, "o/r", "", "1.2.0").Check(context.Background())
	if st.UpdateAvailable || st.Required {
		t.Fatalf("同版本不应提示更新: %+v", st)
	}
}

func TestCheckFallsBackWhenLatestHasNoPlatformAsset(t *testing.T) {
	// /latest 指向一条只有 windows 包的发布；列表里有更早的、含当前平台的发布。
	latest := giteaReleaseJSON("v2.0.0", "", asset(otherPlatformAsset(), 10))
	older := giteaReleaseJSON("v1.5.0", "", asset(currentPlatformAsset(), 10))
	srv := giteaStub(t, latest, []any{latest, older}, nil)
	st := New(srv.URL, "o/r", "", "1.0.0").Check(context.Background())
	if st.LatestVersion != "1.5.0" {
		t.Fatalf("应回退到有本平台包的发布，得到 %q (%+v)", st.LatestVersion, st)
	}
	if st.Package == nil || st.Package.Name != currentPlatformAsset() {
		t.Fatalf("安装包 = %+v", st.Package)
	}
}

func TestCheckSingleAssetFallback(t *testing.T) {
	srv := giteaStub(t, giteaReleaseJSON("v1.3.0", "", asset("jio.tar.gz", 10)), nil, nil)
	st := New(srv.URL, "o/r", "", "1.0.0").Check(context.Background())
	if !st.UpdateAvailable || st.Package == nil || st.Package.Name != "jio.tar.gz" {
		t.Fatalf("单一安装包应被选中: %+v", st)
	}
}

func TestCheckNoReleaseYet(t *testing.T) {
	srv := giteaStub(t, nil, nil, nil)
	st := New(srv.URL, "o/r", "", "1.0.0").Check(context.Background())
	if st.Error != "" || st.UpdateAvailable || st.LatestVersion != "" {
		t.Fatalf("无发布时应为空状态: %+v", st)
	}
}

func TestCheckUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	st := New(srv.URL, "o/r", "", "1.0.0").Check(context.Background())
	if !strings.Contains(st.Error, "私有") {
		t.Fatalf("应提示配置 Token: %+v", st)
	}
}

func TestCheckUnconfigured(t *testing.T) {
	st := New("", "o/r", "", "1.0.0").Check(context.Background())
	if st.Configured || st.Error != "" {
		t.Fatalf("未配置时应静默: %+v", st)
	}
	// repo 缺少 “/” 也视为未配置。
	if New("https://git.example.com", "norepo", "", "1.0.0").Configured() {
		t.Fatal("repo 非法时应视为未配置")
	}
}

func TestSplitRepo(t *testing.T) {
	cases := []struct {
		in, owner, repo string
		ok              bool
	}{
		{"kate522/Jio-OraBit-go", "kate522", "Jio-OraBit-go", true},
		{"/o/r/", "o", "r", true},
		{"o/r.git", "o", "r", true},
		{"norepo", "", "", false},
		{"", "", "", false},
	}
	for _, c := range cases {
		owner, repo, ok := splitRepo(c.in)
		if owner != c.owner || repo != c.repo || ok != c.ok {
			t.Errorf("splitRepo(%q) = %q %q %v", c.in, owner, repo, ok)
		}
	}
}

func TestParseMinVersion(t *testing.T) {
	for _, in := range []string{"最低版本: 1.1.0", "最低版本：v1.1.0", "- 最低版本: 1.1.0", "Minimum version: 1.1.0"} {
		if got := parseMinVersion(in + "\n其余说明"); got != "1.1.0" {
			t.Errorf("parseMinVersion(%q) = %q", in, got)
		}
	}
	if parseMinVersion("没有最低版本") != "" {
		t.Error("不应误识别")
	}
}

func TestPickAsset(t *testing.T) {
	assets := []Asset{
		{Name: "jio-1.0.0-linux-arm64.tar.gz"},
		{Name: "jio-1.0.0-linux-amd64.tar.gz"},
		{Name: "jio-1.0.0-linux-amd64.tar.gz.sha256"},
		{Name: "checksums.txt"},
	}
	got, ok := pickAsset(assets, "linux-amd64", "0.9.0")
	if !ok || got.Name != "jio-1.0.0-linux-amd64.tar.gz" {
		t.Fatalf("选包 = %+v %v", got, ok)
	}
	// 下划线命名
	got, ok = pickAsset([]Asset{{Name: "jio_linux_amd64"}}, "linux-amd64", "")
	if !ok || got.Name != "jio_linux_amd64" {
		t.Fatalf("下划线命名 = %+v", got)
	}
	// 顺序颠倒
	got, ok = pickAsset([]Asset{{Name: "jio_amd64_linux.tar.gz"}}, "linux-amd64", "")
	if !ok {
		t.Fatalf("顺序不限时应匹配: %+v", got)
	}
	// 不匹配：带平台标记的包不能被当作通用包回退选中
	if _, ok := pickAsset([]Asset{{Name: "jio-windows-amd64.zip"}}, "linux-arm64", ""); ok {
		t.Fatal("不匹配的平台不应选中")
	}
	// 通用包（无平台标记）仍可回退
	if got, ok := pickAsset([]Asset{{Name: "jio.tar.gz"}}, "linux-arm64", ""); !ok || got.Name != "jio.tar.gz" {
		t.Fatalf("通用包应回退选中: %+v", got)
	}
}

func TestAssetSHA256FromNotesAndSidecar(t *testing.T) {
	const sum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	name := currentPlatformAsset()
	// 1) 正文里带校验和
	rel := &Release{Selected: &Asset{Name: name}, Notes: sum + "  " + name}
	c := New("https://git.example.com", "o/r", "", "")
	if got := c.AssetSHA256(context.Background(), rel); got != sum {
		t.Fatalf("正文校验和 = %q", got)
	}
	// 2) 同名 .sha256 附件
	srv := giteaStub(t, nil, nil, map[string]string{
		name + ".sha256": sum + "  " + name + "\n",
	})
	c2 := New(srv.URL, "o/r", "", "")
	rel2 := &Release{
		Selected: &Asset{Name: name, DownloadURL: srv.URL + "/api/v1/repos/o/r/releases/assets/" + name},
		Assets:   []Asset{{Name: name + ".sha256", DownloadURL: srv.URL + "/api/v1/repos/o/r/releases/assets/" + name + ".sha256"}},
	}
	if got := c2.AssetSHA256(context.Background(), rel2); got != sum {
		t.Fatalf("附件校验和 = %q", got)
	}
}

func TestDownloadVerifiesSHA(t *testing.T) {
	content := "pretend-binary"
	// 计算真实 SHA256
	sum := "b26f6e0a5d1e2de6c0f0f9eac8e5e5bbcdd0d0f4b0f39d5b7e5b9ce8f4d1a2b3"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(content))
	}))
	t.Cleanup(srv.Close)
	c := New("https://git.example.com", "o/r", "", "")
	dir := t.TempDir()

	// 校验和不匹配 → 报错且不留文件
	if _, _, err := c.Download(context.Background(), Asset{Name: "pkg.tar.gz", DownloadURL: srv.URL}, dir, sum); err == nil {
		t.Fatal("校验和不匹配时应失败")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("失败后不应残留文件: %v", entries)
	}

	// 不传期望值 → 返回实测值
	got, gotSum, err := c.Download(context.Background(), Asset{Name: "pkg.tar.gz", DownloadURL: srv.URL}, dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(got) != "pkg.tar.gz" || gotSum == "" {
		t.Fatalf("下载结果 = %q %q", got, gotSum)
	}
	if body, _ := os.ReadFile(got); string(body) != content {
		t.Fatalf("内容不符: %q", body)
	}
}

func TestSanitizeFileName(t *testing.T) {
	cases := map[string]string{
		"jio.tar.gz":       "jio.tar.gz",
		"../../etc/passwd": "passwd",
		`C:\tmp\x\jio.exe`: "jio.exe",
		"":                 "",
		"..":               "",
	}
	for in, want := range cases {
		if got := sanitizeFileName(in); got != want {
			t.Errorf("sanitizeFileName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.0.0", "1.0.1", -1},
		{"1.0.2", "1.0.1", 1},
		{"2.0", "1.9.9", 1},
		{"v1.0.0", "1.0.0", 0},
		{"1.0.0-dev", "1.0.0", -1},
		{"1.0.0", "1.0.0-beta", 1},
		{"0.1.0-dev", "1.0.0", -1},
	}
	for _, c := range cases {
		got, ok := CompareVersions(c.a, c.b)
		if !ok {
			t.Fatalf("CompareVersions(%q,%q) 应可比较", c.a, c.b)
		}
		if got != c.want {
			t.Errorf("CompareVersions(%q,%q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
	if !IsNewer("1.1.0", "1.0.0") || IsNewer("1.0.0", "1.0.0") {
		t.Fatal("IsNewer 语义不对")
	}
}

func TestStatusJSONShape(t *testing.T) {
	st := Status{Configured: true, Repo: "o/r", CurrentVersion: "1.0.0",
		Platform: "linux-amd64", LatestVersion: "1.2.0", UpdateAvailable: true}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"configured", "repo", "current_version", "platform", "latest_version", "update_available"} {
		if _, ok := m[k]; !ok {
			t.Errorf("缺少字段 %s: %s", k, raw)
		}
	}
}

// TestLatestFallsBackWhenListFails 覆盖一个真实踩到的坑：
// /releases/latest 正常但 /releases 返回 404 时，应返回最新发布（只是没有匹配包），
// 而不是把错误伪装成“仓库尚无 Release”。
func TestLatestFallsBackWhenListFails(t *testing.T) {
	srv := giteaStub(t, giteaReleaseJSON("v1.2.0", "", asset("jio-linux-amd64.tar.gz", 10)), nil, nil)
	c := New(srv.URL, "o/r", "", "1.0.0")
	rel, err := c.LatestRelease(context.Background())
	if err != nil {
		t.Fatalf("列表接口失败时应返回最新发布: %v", err)
	}
	if rel == nil || rel.Version != "1.2.0" {
		t.Fatalf("rel = %+v", rel)
	}
}

// TestLatestReturnsNilWhenNoReleases 仓库确实没有 Release 时返回 (nil, nil)。
func TestLatestReturnsNilWhenNoReleases(t *testing.T) {
	srv := giteaStub(t, nil, nil, nil)
	rel, err := New(srv.URL, "o/r", "", "1.0.0").LatestRelease(context.Background())
	if err != nil || rel != nil {
		t.Fatalf("rel=%+v err=%v", rel, err)
	}
}

// TestPickAndDownloadWithSidecarChecksum 串起「挑包 → 读 .sha256 附件 → 下载校验」。
// 包名用当前平台，保证在任意平台跑都能匹配。
func TestPickAndDownloadWithSidecarChecksum(t *testing.T) {
	payload := []byte("fake-tarball-bytes")
	sumBytes := sha256.Sum256(payload)
	sum := hex.EncodeToString(sumBytes[:])
	name := "jio-1.2.0-" + Platform() + ".tar.gz"

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/repos/o/r/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, giteaReleaseJSON("v1.2.0", "",
			map[string]any{"name": name, "size": len(payload),
				"browser_download_url": "SRV/dl/" + name},
			map[string]any{"name": name + ".sha256", "size": 100,
				"browser_download_url": "SRV/dl/" + name + ".sha256"}))
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/dl/") {
			if strings.HasSuffix(r.URL.Path, ".sha256") {
				_, _ = w.Write([]byte(sum + "  " + name + "\n"))
				return
			}
			_, _ = w.Write(payload)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	// 把占位地址替换成测试服务器地址。
	mux2 := http.NewServeMux()
	mux2.HandleFunc("/api/v1/repos/o/r/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, giteaReleaseJSON("v1.2.0", "",
			map[string]any{"name": name, "size": len(payload),
				"browser_download_url": srv.URL + "/dl/" + name},
			map[string]any{"name": name + ".sha256", "size": 100,
				"browser_download_url": srv.URL + "/dl/" + name + ".sha256"}))
	})
	srv2 := httptest.NewServer(mux2)
	t.Cleanup(srv2.Close)

	c := New(srv2.URL, "o/r", "", "1.0.0")
	rel, err := c.LatestRelease(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !rel.Matched || rel.Selected == nil || rel.Selected.Name != name {
		t.Fatalf("应选中当前平台的包: %+v", rel)
	}
	if got := c.AssetSHA256(context.Background(), rel); got != sum {
		t.Fatalf("sidecar 校验和 = %q, want %q", got, sum)
	}
	path, actual, err := c.Download(context.Background(), *rel.Selected, t.TempDir(), sum)
	if err != nil {
		t.Fatal(err)
	}
	if actual != sum {
		t.Fatalf("下载校验和 = %q", actual)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != string(payload) {
		t.Fatalf("下载内容不符: %q err=%v", body, err)
	}
}
