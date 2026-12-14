// Command release 组装交付发行包：
//
//	dist/oranovel-v1.0.0/
//	  oranovel-linux-amd64   单二进制 JSON API
//	  deploy/docker-compose.yml
//	  deploy/Caddyfile
//	  deploy/.env.example
//	  deploy/README.md
//	  VERSION
//	  SHA256SUMS
//
// 用法：
//
//	go run ./tools/release -version v1.0.0
//	go run ./tools/release -version v1.0.0 -skip-build   # 复用已有构建
//
// 前置条件（-skip-build 时跳过）：
//   - web/admin/dist 与 web/static/dist 已构建（make admin / make css）；
//   - internal/webassets/dist 已由 tools/copyassets 填充。
//
// 交叉编译默认 linux/amd64；-goos/-goarch 可覆盖。
package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	version := flag.String("version", "v1.0.0", "发行版本号（写入 VERSION 与二进制 ldflags）")
	outDir := flag.String("out", "dist", "输出目录")
	goos := flag.String("goos", "linux", "目标平台 GOOS")
	goarch := flag.String("goarch", "amd64", "目标平台 GOARCH")
	skipBuild := flag.Bool("skip-build", false, "跳过前端构建与 go build（复用现有产物）")
	flag.Parse()

	if !*skipBuild {
	}

	root, err := os.Getwd()
	check(err)
	pkgName := "oranovel-" + strings.TrimPrefix(*version, "v") + "-" + *goos + "-" + *goarch
	pkgDir := filepath.Join(root, *outDir, pkgName)
	binName := "oranovel"
	if *goos == "windows" {
		binName += ".exe"
	}
	// 先构建到缓存目录，再重建发行目录：
	// -skip-build 时复用缓存，避免「先删包目录再找二进制」的尴尬。
	cacheDir := filepath.Join(root, *outDir, ".build-"+*goos+"-"+*goarch)
	binPath := filepath.Join(cacheDir, binName)
	if !*skipBuild {
		check(os.MkdirAll(cacheDir, 0o750))
		env := append(os.Environ(), "CGO_ENABLED=0", "GOOS="+*goos, "GOARCH="+*goarch)
		mustRunEnv(env, "go", "build", "-trimpath",
			"-ldflags=-s -w -X main.version="+*version,
			"-o", binPath, "./cmd/oranovel")
	} else if _, err := os.Stat(binPath); err != nil {
		fail("缺少已构建的二进制 %s（去掉 -skip-build，或先跑一次完整发布构建）", binPath)
	}

	check(os.RemoveAll(pkgDir))
	check(os.MkdirAll(filepath.Join(pkgDir, "deploy"), 0o750))
	copyFile(binPath, filepath.Join(pkgDir, binName))
	check(os.Chmod(filepath.Join(pkgDir, binName), 0o755))

	// 2) 部署文件
	for _, f := range []string{"docker-compose.yml", "Caddyfile", ".env.example", "README.md"} {
		copyFile(filepath.Join(root, "deploy", f), filepath.Join(pkgDir, "deploy", f))
	}
	// 发布包里不包含源码构建指令：compose 直接使用随包二进制。
	writeComposeForRelease(filepath.Join(pkgDir, "deploy", "docker-compose.yml"), *version)

	// 3) 元信息
	check(os.WriteFile(filepath.Join(pkgDir, "VERSION"), []byte(*version+"\n"), 0o640))
	writeFile(filepath.Join(pkgDir, "RELEASE.md"), fmt.Sprintf(`# Jio %s

- 构建时间：%s
- 目标平台：%s/%s

## 安装

1. 解压本目录到服务器；
2. `+"`cd deploy && cp .env.example .env`"+`，按注释修改域名、数据库密码与 ORANOVEL_SECRET_KEY；
3. `+"`docker compose up -d`"+`；
4. 浏览器打开 `+"`https://你的域名/install`"+` 完成安装向导。

完整说明见 `+"`deploy/README.md`"+`。

## 校验

`+"`sha256sum -c SHA256SUMS`"+`
`, *version, time.Now().Format("2006-01-02 15:04:05"), *goos, *goarch))

	// 4) 校验和
	check(writeChecksums(pkgDir))

	// 5) Gitea Release 附件：一个平台一个 tar.gz + 同名 .sha256。
	//    `oranovel update` 按文件名里的 <os>-<arch> 挑选，因此文件名必须带平台。
	//    用 Go 自带的归档而不是外部 tar：Windows 盘符会被 GNU tar 当成远程主机。
	archive := filepath.Join(root, *outDir, pkgName+".tar.gz")
	check(packTarGz(filepath.Dir(pkgDir), pkgName, archive))
	sum, err := sha256File(archive)
	check(err)
	check(os.WriteFile(archive+".sha256", []byte(sum+"  "+filepath.Base(archive)+"\n"), 0o640))

	fmt.Printf("发行包已生成：%s\n", pkgDir)
	fmt.Printf("Release 附件：%s\n            %s.sha256\n", archive, archive)
	fmt.Println("\n发布到 Gitea（需要 token，见 deploy/README.md「发布新版本」）：")
	fmt.Printf("  python tools/publish-gitea.py --version %s --files %s %s.sha256\n",
		*version, archive, archive)
}

// writeComposeForRelease 把 compose 的 build 段改成“只拷贝二进制”的发行镜像。
//
// 发行包不含源码，因此 oranovel / oranovel-worker 改用 deploy/Dockerfile.release：
// 它只把随包二进制塞进 alpine 运行时，客户无需 Go/Node，也无需联网构建源码；
// 仍然只是拉取 alpine 基础镜像（与 postgres/caddy 一样的前提）。
func writeComposeForRelease(path, version string) {
	raw, err := os.ReadFile(path)
	check(err)
	// 统一换行，避免 Windows CRLF 让逐行匹配失效。
	content := strings.ReplaceAll(string(raw), "\r\n", "\n")
	content = rewriteBuildBlocks(content, version)
	writeFile(path, content)

	dockerfile := `# 发行包运行时镜像：只包含预编译二进制，不含源码与构建工具。
FROM alpine:3.20
RUN addgroup -S oranovel && adduser -S -G oranovel oranovel \
    && apk add --no-cache ca-certificates tzdata postgresql16-client
WORKDIR /app
COPY oranovel /app/oranovel
RUN chmod +x /app/oranovel && mkdir -p /data/uploads /data/private \
    && chown -R oranovel:oranovel /data
USER oranovel
EXPOSE 8080
HEALTHCHECK --interval=15s --timeout=3s --start-period=25s --retries=5 \
  CMD if [ "$1" = "worker" ]; then kill -0 1; else wget -qO- http://127.0.0.1:8080/healthz >/dev/null; fi
ENTRYPOINT ["/app/oranovel"]
CMD ["serve"]
`
	writeFile(filepath.Join(filepath.Dir(path), "Dockerfile.release"), dockerfile)
}

// rewriteBuildBlocks 把 oranovel / oranovel-worker 服务的 build 段指向发行 Dockerfile。
// compose 里其他服务（postgres/redis/caddy）没有 build 段，保持原样。
func rewriteBuildBlocks(content, _ string) string {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	inJioService, inBuild := false, false
	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmed)
		if indent == 2 && strings.HasSuffix(trimmed, ":") {
			name := strings.TrimSuffix(trimmed, ":")
			inJioService = name == "oranovel" || name == "oranovel-worker"
		}
		if inJioService && indent == 4 && strings.HasPrefix(trimmed, "build:") {
			inBuild = true
			// 发行 Dockerfile 只拷二进制，不需要 VERSION 构建参数。
			out = append(out,
				"    build:",
				"      context: ..",
				"      dockerfile: deploy/Dockerfile.release",
			)
			continue
		}
		if inBuild {
			if trimmed == "" {
				continue
			}
			if indent > 4 {
				continue
			}
			inBuild = false
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// writeChecksums 为包内所有文件写 SHA256SUMS（不含自身）。
func writeChecksums(dir string) error {
	var entries []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		sum, err := sha256File(p)
		if err != nil {
			return err
		}
		entries = append(entries, sum+"  "+filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(strings.Join(entries, "\n")+"\n"), 0o640)
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(src, dst string) {
	check(os.MkdirAll(filepath.Dir(dst), 0o750))
	in, err := os.Open(src)
	check(err)
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	check(err)
	_, err = io.Copy(out, in)
	check(err)
	check(out.Close())
}

func writeFile(path, content string) {
	check(os.MkdirAll(filepath.Dir(path), 0o750))
	check(os.WriteFile(path, []byte(content), 0o640))
}

func mustRun(name string, args ...string) { mustRunEnv(os.Environ(), name, args...) }

func mustRunEnv(env []string, name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fail("执行 %s %s 失败: %v", name, strings.Join(args, " "), err)
	}
}

func check(err error) {
	if err != nil {
		fail("%v", err)
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "release: "+format+"\n", args...)
	os.Exit(1)
}

// packTarGz 把 baseDir/name 整个目录打成 tar.gz。
// 归档内的路径以 name 为前缀（与 `tar czf out -C baseDir name` 等价），
// 这样 `oranovel update --self` 才能在包内找到 oranovel 可执行文件。
func packTarGz(baseDir, name, out string) error {
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)

	root := filepath.Join(baseDir, name)
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(baseDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		h.Name = rel
		if d.IsDir() {
			h.Name += "/"
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		src, err := os.Open(p)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(tw, src)
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}
