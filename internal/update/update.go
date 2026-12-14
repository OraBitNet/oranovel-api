// Package update 通过 Gitea 的 Release 接口做版本检查与安装包下载。
//
// 数据来源只有一个：仓库的 Release。
//
//	GET {base}/api/v1/repos/{owner}/{repo}/releases/latest   ← 最新发布
//	GET {base}/api/v1/repos/{owner}/{repo}/releases          ← 回退（最新不是可用版本时）
//
// 约定：
//   - Release 的 tag 名（去掉 v 前缀）即版本号，例如 v1.1.0；
//   - Release 正文（body）即更新说明；正文里形如 `最低版本: 1.0.0` 的行会被识别，
//     低于它时视为必须升级；
//   - Release 附件（assets）即安装包，按文件名里的平台/架构挑选；
//     同名 `.sha256` 附件或正文里的 `<文件名>  <sha256>` 行用于校验。
//
// 私有仓库可用 Token 访问；token 只用于请求头，不写入任何日志或状态文件。
package update

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Asset 是 Release 附件。
type Asset struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	DownloadURL string `json:"download_url"`
	// SHA256 来自同名 .sha256 附件（下载后填充），可能为空。
	SHA256 string `json:"sha256,omitempty"`
	// Local 是已下载到本地的路径（仅 self-update 时填充）。
	Local string `json:"local,omitempty"`
}

// Release 是一次发布的完整信息。
type Release struct {
	Tag       string    `json:"tag"`
	Version   string    `json:"version"` // tag 去掉 v 前缀
	Name      string    `json:"name"`
	Notes     string    `json:"notes"`
	MinVer    string    `json:"min_version,omitempty"`
	URL       string    `json:"url"`
	Published time.Time `json:"published_at"`
	Assets    []Asset   `json:"assets"`
	// Selected 是按当前平台挑选出的安装包（可能为空）。
	Selected *Asset `json:"selected,omitempty"`
	// Matched 表示找到了与当前平台匹配的安装包。
	Matched bool `json:"matched"`
}

// Status 是给前端展示的更新状态。
type Status struct {
	Configured bool `json:"configured"`
	// Repo 是读取 Release 的仓库（owner/repo）。
	Repo string `json:"repo"`
	// CurrentVersion 是当前运行版本（已去掉 v 前缀）。
	CurrentVersion string `json:"current_version"`
	// Platform 是当前平台标识（用于挑选安装包），如 linux-amd64。
	Platform string `json:"platform"`

	LatestVersion   string `json:"latest_version,omitempty"`
	UpdateAvailable bool   `json:"update_available"`
	// Required 表示必须升级（低于 Release 声明的最低版本）。
	Required   bool   `json:"required"`
	MinVer     string `json:"min_version,omitempty"`
	Changelog  string `json:"changelog,omitempty"`
	ReleaseURL string `json:"release_url,omitempty"`
	// Package 是当前平台的安装包信息。
	Package   *Asset     `json:"package,omitempty"`
	Published *time.Time `json:"published_at,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	// Error 是最近一次查询失败的原因（不影响本站运行）。
	Error string `json:"error,omitempty"`
}

// Checker 是 Gitea Release 检查器。
type Checker struct {
	// BaseURL 是 Gitea 站点根地址（如 https://git.example.com）。
	BaseURL string
	// Owner/Repo 定位仓库。
	Owner string
	Repo  string
	// Token 用于私有仓库，可为空。
	Token string
	// Version 是当前运行版本，可带 v 前缀。
	Version string
	// HTTP 允许覆盖（默认 15 秒超时）。
	HTTP *http.Client
}

// New 解析 repo（owner/repo）并构造检查器。
// BaseURL 为空或 repo 不含 “/” 时处于未配置状态。
func New(baseURL, repo, token, version string) *Checker {
	c := &Checker{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Token:   strings.TrimSpace(token),
		Version: strings.TrimSpace(version),
		HTTP:    &http.Client{Timeout: 15 * time.Second},
	}
	owner, name, ok := splitRepo(repo)
	if ok {
		c.Owner, c.Repo = owner, name
	}
	return c
}

func splitRepo(s string) (owner, repo string, ok bool) {
	s = strings.Trim(strings.TrimSpace(s), "/")
	if i := strings.IndexByte(s, '/'); i > 0 && i < len(s)-1 {
		owner, repo = s[:i], s[i+1:]
		if strings.HasSuffix(repo, ".git") {
			repo = strings.TrimSuffix(repo, ".git")
		}
		return owner, repo, true
	}
	return "", "", false
}

// Configured 报告是否配置完整。
func (c *Checker) Configured() bool {
	return c != nil && c.BaseURL != "" && c.Owner != "" && c.Repo != ""
}

// RepoPath 返回 owner/repo。
func (c *Checker) RepoPath() string {
	if c == nil {
		return ""
	}
	return c.Owner + "/" + c.Repo
}

// Current 返回去掉 v 前缀的当前版本。
func (c *Checker) Current() string {
	if c == nil {
		return ""
	}
	return strings.TrimPrefix(c.Version, "v")
}

// Platform 返回当前平台标识（如 linux-amd64）。
func Platform() string {
	return runtime.GOOS + "-" + runtime.GOARCH
}

// Check 查询最新 Release。失败写进 Status.Error，不返回错误。
func (c *Checker) Check(ctx context.Context) Status {
	st := Status{Configured: c.Configured(), CurrentVersion: c.Current(), Platform: Platform()}
	if c == nil {
		return st
	}
	st.Repo = c.RepoPath()
	if !st.Configured {
		return st
	}
	now := time.Now().UTC()
	st.CheckedAt = &now

	rel, err := c.LatestRelease(ctx)
	if err != nil {
		st.Error = err.Error()
		return st
	}
	if rel == nil {
		return st
	}
	st.LatestVersion = rel.Version
	st.MinVer = rel.MinVer
	st.Changelog = rel.Notes
	st.ReleaseURL = rel.URL
	if !rel.Published.IsZero() {
		t := rel.Published
		st.Published = &t
	}
	if rel.Selected != nil {
		pkg := *rel.Selected
		st.Package = &pkg
	}
	if cmp, ok := CompareVersions(st.CurrentVersion, rel.Version); ok && cmp < 0 {
		st.UpdateAvailable = true
	}
	if rel.MinVer != "" {
		if cmp, ok := CompareVersions(st.CurrentVersion, rel.MinVer); ok && cmp < 0 {
			st.Required = true
		}
	}
	return st
}

// LatestRelease 拉取最新 Release；最新一条没有可用安装包时回退到列表里找第一条可用。
func (c *Checker) LatestRelease(ctx context.Context) (*Release, error) {
	if !c.Configured() {
		return nil, errors.New("未配置 Gitea 仓库")
	}
	fmtPlatform := Platform()

	latest, latestErr := c.fetchRelease(ctx, "latest")
	if latestErr == nil && latest != nil {
		prepared := c.prepare(latest, fmtPlatform)
		// 最新发布没有当前平台的包时，继续找列表里更早但可用的发布。
		if prepared.Matched {
			return prepared, nil
		}
	} else if errors.Is(latestErr, ErrNoRelease) {
		// 仓库确实还没有任何 Release。
		return nil, nil
	} else if latestErr != nil {
		return nil, latestErr
	}

	// 回退：列表里挑第一条「有当前平台包」的发布。
	list, err := c.fetchReleases(ctx)
	if err != nil {
		// 列表接口失败但 /latest 成功时，仍返回最新发布（只是没有匹配的安装包），
		// 让上层能显示版本信息而不是一个语焉不详的错误。
		if latest != nil {
			return c.prepare(latest, fmtPlatform), nil
		}
		return nil, err
	}
	if len(list) == 0 {
		if latest != nil {
			return c.prepare(latest, fmtPlatform), nil
		}
		return nil, nil
	}
	var fallback *Release
	for i := range list {
		prepared := c.prepare(&list[i], fmtPlatform)
		if fallback == nil {
			fallback = prepared
		}
		if prepared.Matched {
			return prepared, nil
		}
	}
	if latest != nil {
		return c.prepare(latest, fmtPlatform), nil
	}
	return fallback, nil
}

// prepare 规范化版本号、解析最低版本、挑选安装包并补齐 SHA256。
func (c *Checker) prepare(rel *Release, platform string) *Release {
	out := *rel
	out.Version = strings.TrimPrefix(strings.TrimSpace(out.Tag), "v")
	out.MinVer = parseMinVersion(out.Notes)
	out.Notes = stripMinVersionLine(out.Notes)
	for i := range out.Assets {
		if out.Assets[i].DownloadURL == "" {
			out.Assets[i].DownloadURL = c.assetURL(out.Assets[i].Name)
		}
	}
	out.Selected, out.Matched = pickAsset(out.Assets, platform, c.Current())
	// 保留附件列表：AssetSHA256 需要找同名 .sha256 附件；前端只读 Selected。
	return &out
}

// giteaRelease 是 Gitea API 的原始结构。
type giteaRelease struct {
	TagName     string    `json:"tag_name"`
	Name        string    `json:"name"`
	Body        string    `json:"body"`
	HTMLURL     string    `json:"html_url"`
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	CreatedAt   time.Time `json:"created_at"`
	PublishedAt time.Time `json:"published_at"`
	Assets      []struct {
		Name               string `json:"name"`
		Size               int64  `json:"size"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

func (c *Checker) fetchRelease(ctx context.Context, which string) (*Release, error) {
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/releases/%s",
		c.BaseURL, url.PathEscape(c.Owner), url.PathEscape(c.Repo), which)
	var raw giteaRelease
	if err := c.getJSON(ctx, endpoint, &raw); err != nil {
		return nil, err
	}
	return c.toRelease(raw), nil
}

func (c *Checker) fetchReleases(ctx context.Context) ([]Release, error) {
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/releases?limit=30",
		c.BaseURL, url.PathEscape(c.Owner), url.PathEscape(c.Repo))
	var raw []giteaRelease
	if err := c.getJSON(ctx, endpoint, &raw); err != nil {
		return nil, err
	}
	out := make([]Release, 0, len(raw))
	for _, r := range raw {
		if r.Draft {
			continue
		}
		out = append(out, *c.toRelease(r))
	}
	return out, nil
}

func (c *Checker) toRelease(raw giteaRelease) *Release {
	rel := &Release{
		Tag:     strings.TrimSpace(raw.TagName),
		Name:    raw.Name,
		Notes:   raw.Body,
		URL:     raw.HTMLURL,
		Version: strings.TrimPrefix(strings.TrimSpace(raw.TagName), "v"),
	}
	if !raw.PublishedAt.IsZero() {
		rel.Published = raw.PublishedAt
	} else {
		rel.Published = raw.CreatedAt
	}
	for _, a := range raw.Assets {
		rel.Assets = append(rel.Assets, Asset{
			Name:        a.Name,
			Size:        a.Size,
			DownloadURL: a.BrowserDownloadURL,
		})
	}
	return rel
}

func (c *Checker) getJSON(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "token "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("连接 Gitea 失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return ErrNoRelease
	case http.StatusUnauthorized, http.StatusForbidden:
		return errors.New("Gitea 拒绝访问（仓库可能为私有，请配置 ORANOVEL_UPDATE_TOKEN）")
	default:
		return fmt.Errorf("Gitea 返回 %d", resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}

// ErrNoRelease 表示仓库还没有发布记录。
var ErrNoRelease = errors.New("仓库尚无 Release")

// assetURL 在 API 未给出下载地址时按 Gitea 约定拼接。
func (c *Checker) assetURL(name string) string {
	return fmt.Sprintf("%s/api/v1/repos/%s/%s/releases/assets/%s",
		c.BaseURL, url.PathEscape(c.Owner), url.PathEscape(c.Repo), url.PathEscape(name))
}

// pickAsset 按平台挑安装包。
//
// 规则（从强到弱）：
//  1. 文件名含 `<os>-<arch>`（如 linux-amd64）；
//  2. 文件名含 `<os>_<arch>`（如 linux_amd64）；
//  3. 文件名同时含当前 os 与当前 arch，且不含其他平台的 os/arch 标记
//     （如 jio_amd64_linux；避免把 windows-amd64 误判为当前平台）；
//  4. 没有任何平台/架构标记的通用包（如 jio.tar.gz）作为兜底。
func pickAsset(assets []Asset, platform, currentVersion string) (*Asset, bool) {
	if len(assets) == 0 {
		return nil, false
	}
	osName, arch, _ := strings.Cut(platform, "-")
	osName, arch = strings.ToLower(osName), strings.ToLower(arch)

	candidates := make([]Asset, 0, len(assets))
	for _, a := range assets {
		if isInstallable(a.Name) {
			candidates = append(candidates, a)
		}
	}
	if len(candidates) == 0 {
		return nil, false
	}

	strong := [][]string{
		{osName + "-" + arch},
		{osName + "_" + arch},
	}
	for _, pats := range strong {
		for i := range candidates {
			name := strings.ToLower(candidates[i].Name)
			ok := true
			for _, p := range pats {
				if !strings.Contains(name, p) {
					ok = false
					break
				}
			}
			if ok {
				a := candidates[i]
				return &a, true
			}
		}
	}

	// 宽松匹配：含当前 os 与 arch，且不含其他平台的标记。
	for i := range candidates {
		name := strings.ToLower(candidates[i].Name)
		if !strings.Contains(name, osName) || !strings.Contains(name, arch) {
			continue
		}
		if hasForeignPlatform(name, osName, arch) {
			continue
		}
		a := candidates[i]
		return &a, true
	}

	// 兜底：唯一的通用包（无任何平台/架构标记）。
	var generic []Asset
	for _, a := range candidates {
		if !hasPlatformToken(a.Name) {
			generic = append(generic, a)
		}
	}
	if len(generic) == 1 {
		a := generic[0]
		return &a, true
	}
	_ = currentVersion
	return nil, false
}

// hasForeignPlatform 判断文件名里是否出现“其他平台/架构”的标记。
func hasForeignPlatform(name, osName, arch string) bool {
	for _, tok := range platformTokens {
		if tok == osName || tok == arch {
			continue
		}
		if strings.Contains(name, tok) {
			return true
		}
	}
	return false
}

// platformTokens 是判定“包是否绑定特定平台”的关键词。
var platformTokens = []string{
	"linux", "windows", "darwin", "freebsd", "openbsd", "netbsd",
	"amd64", "arm64", "386", "armv7", "armv6", "riscv64", "ppc64", "s390x", "loong64",
}

func hasPlatformToken(name string) bool {
	n := strings.ToLower(name)
	for _, tok := range platformTokens {
		if strings.Contains(n, tok) {
			return true
		}
	}
	return false
}

func isInstallable(name string) bool {
	n := strings.ToLower(name)
	if strings.HasSuffix(n, ".sha256") || strings.HasSuffix(n, ".txt") ||
		strings.HasSuffix(n, ".md") || strings.HasSuffix(n, ".json") {
		return false
	}
	return strings.HasSuffix(n, ".tar.gz") || strings.HasSuffix(n, ".tgz") ||
		strings.HasSuffix(n, ".zip") || strings.HasSuffix(n, ".exe") ||
		!strings.Contains(path.Base(n), ".")
}

var minVersionRe = regexp.MustCompile(`(?im)^\s*(?:-\s*)?(?:最低版本|min(?:imum)?[ _-]?version)\s*[:：]\s*v?([0-9][0-9A-Za-z.\-+]*)\s*$`)

// parseMinVersion 从 Release 正文里读「最低版本」。
func parseMinVersion(body string) string {
	if m := minVersionRe.FindStringSubmatch(body); len(m) == 2 {
		return m[1]
	}
	return ""
}

// stripMinVersionLine 把正文里的最低版本行去掉，避免前端重复展示。
func stripMinVersionLine(body string) string {
	lines := strings.Split(body, "\n")
	out := lines[:0]
	for _, l := range lines {
		if minVersionRe.MatchString(l) {
			continue
		}
		out = append(out, l)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// AssetSHA256 读取同名 .sha256 附件或正文里的校验和。
func (c *Checker) AssetSHA256(ctx context.Context, rel *Release) string {
	if rel == nil || rel.Selected == nil {
		return ""
	}
	name := rel.Selected.Name
	// 1) 正文里 `sha256  filename`
	sc := bufio.NewScanner(strings.NewReader(rel.Notes))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && strings.EqualFold(fields[1], name) && isHex64(fields[0]) {
			return strings.ToLower(fields[0])
		}
	}
	// 2) 同名 .sha256 附件
	suffixes := []string{".sha256", ".sha256sum"}
	for _, sfx := range suffixes {
		for _, a := range rel.Assets {
			if strings.EqualFold(a.Name, name+sfx) {
				sum, err := c.fetchSmall(ctx, a.DownloadURL)
				if err != nil {
					return ""
				}
				if f := strings.Fields(strings.TrimSpace(sum)); len(f) > 0 && isHex64(f[0]) {
					return strings.ToLower(f[0])
				}
			}
		}
	}
	return ""
}

func (c *Checker) fetchSmall(ctx context.Context, endpoint string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "token "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载校验和失败: %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return string(b), err
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Download 把安装包下载到 dir，返回本地路径与实测 SHA256。
// expectSHA 非空时校验，不匹配则删除文件并报错。
func (c *Checker) Download(ctx context.Context, a Asset, dir, expectSHA string) (string, string, error) {
	if a.DownloadURL == "" {
		return "", "", errors.New("安装包缺少下载地址")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.DownloadURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", "*/*")
	if c.Token != "" {
		req.Header.Set("Authorization", "token "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("下载安装包失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("下载安装包失败: HTTP %d", resp.StatusCode)
	}

	name := sanitizeFileName(a.Name)
	if name == "" {
		if cd := resp.Header.Get("Content-Disposition"); cd != "" {
			if _, params, err := mime.ParseMediaType(cd); err == nil {
				name = sanitizeFileName(params["filename"])
			}
		}
	}
	if name == "" {
		name = "oranovel-package"
	}
	dst := filepath.Join(dir, name)
	f, err := os.Create(dst)
	if err != nil {
		return "", "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		f.Close()
		_ = os.Remove(dst)
		return "", "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(dst)
		return "", "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if expectSHA != "" && !strings.EqualFold(sum, expectSHA) {
		_ = os.Remove(dst)
		return "", "", fmt.Errorf("安装包校验失败（期望 %s，实际 %s）", expectSHA, sum)
	}
	return dst, sum, nil
}

// sanitizeFileName 只保留文件名部分，拒绝路径分隔符与 ..。
func sanitizeFileName(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\\", "/"))
	s = path.Base(s)
	if s == "." || s == ".." || s == "/" || strings.ContainsAny(s, "\x00\r\n") {
		return ""
	}
	if len(s) > 200 {
		s = s[len(s)-200:]
	}
	return s
}

// IsNewer 报告 candidate 是否比 current 新。
func IsNewer(candidate, current string) bool {
	c, ok := CompareVersions(candidate, current)
	return ok && c > 0
}

// CompareVersions 比较点分版本号（1.0.0 / 1.0.0-beta / 0.1.0-dev）。
//
// 规则：
//   - 先按数字段逐个比较，缺失段视为 0；
//   - 数字段相同时，带预发布后缀（-dev/-beta）的低于正式版；
//   - 两个都有后缀时按字符串比较。
func CompareVersions(a, b string) (int, bool) {
	coreA, preA := splitPre(strings.TrimPrefix(a, "v"))
	coreB, preB := splitPre(strings.TrimPrefix(b, "v"))
	pa, pb := splitVersion(coreA), splitVersion(coreB)
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y string
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		nx, ex := atoiOrZero(x)
		ny, ey := atoiOrZero(y)
		if !ex || !ey {
			if x != y {
				if x < y {
					return -1, true
				}
				return 1, true
			}
			continue
		}
		if nx != ny {
			if nx < ny {
				return -1, true
			}
			return 1, true
		}
	}
	switch {
	case preA == "" && preB == "":
		return 0, true
	case preA == "":
		return 1, true
	case preB == "":
		return -1, true
	case preA == preB:
		return 0, true
	case preA < preB:
		return -1, true
	default:
		return 1, true
	}
}

func splitPre(v string) (core, pre string) {
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		return v[:i], v[i+1:]
	}
	return v, ""
}

func splitVersion(v string) []string {
	if v == "" {
		return nil
	}
	return strings.Split(v, ".")
}

func atoiOrZero(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}
