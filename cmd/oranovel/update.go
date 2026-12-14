package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"git.orabit.net/orabit/oranovel-api/internal/config"
	"git.orabit.net/orabit/oranovel-api/internal/update"
)

// runUpdate 执行 jio update：
//
//	jio update                    只检查，不下载
//	jio update --download         下载当前平台的安装包到指定目录（默认 ./data/updates）
//	jio update --self             下载并原子替换当前二进制（需可写权限）
//
// 不做任何后台静默更新：替换文件必须由运维显式触发，且替换前会备份旧二进制。
func runUpdate(ctx context.Context, cfg *config.Config, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	server := fs.String("server", cfg.Update.Server, "Gitea 站点地址")
	repo := fs.String("repo", cfg.Update.Repo, "仓库（owner/repo）")
	token := fs.String("token", cfg.Update.Token, "私有仓库访问令牌（可选）")
	download := fs.Bool("download", false, "下载当前平台的安装包")
	self := fs.Bool("self", false, "下载并替换当前二进制（隐含 --download）")
	outDir := fs.String("out", filepath.Join("data", "updates"), "安装包下载目录")
	if err := fs.Parse(args); err != nil {
		return err
	}
	checker := update.New(*server, *repo, *token, cfg.Version)
	if !checker.Configured() {
		fmt.Println("未配置更新源（ORANOVEL_UPDATE_SERVER / ORANOVEL_UPDATE_REPO），跳过检查。")
		return nil
	}

	st := checker.Check(ctx)
	if st.Error != "" {
		return fmt.Errorf("检查更新失败: %s", st.Error)
	}
	printStatus(st)
	if st.LatestVersion == "" {
		fmt.Println("仓库尚未发布任何 Release。")
		return nil
	}
	if !st.UpdateAvailable && !*self && !*download {
		fmt.Println("已是最新版本。")
		return nil
	}
	if *self || *download {
		if st.Package == nil {
			return fmt.Errorf("Release %s 中没有适用于 %s 的安装包", st.LatestVersion, st.Platform)
		}
		rel, err := checker.LatestRelease(ctx)
		if err != nil {
			return err
		}
		sum := checker.AssetSHA256(ctx, rel)
		path, actual, err := checker.Download(ctx, *st.Package, *outDir, sum)
		if err != nil {
			return err
		}
		fmt.Printf("\n安装包已下载：%s\nSHA256：%s", path, actual)
		if sum == "" {
			fmt.Print("（发布未提供校验和，请自行核对）")
		}
		fmt.Println()
		if !*self {
			fmt.Println("替换二进制请执行：jio update --self（或手工替换后运行 jio upgrade）")
			return nil
		}
		return replaceSelf(path, cfg.Version, st.LatestVersion)
	}
	return nil
}

func printStatus(st update.Status) {
	fmt.Printf("更新源   : %s\n当前版本 : %s\n平台     : %s\n",
		st.Repo, st.CurrentVersion, st.Platform)
	switch {
	case st.UpdateAvailable:
		fmt.Printf("最新版本 : %s\n", st.LatestVersion)
		if st.Required {
			fmt.Printf("必须升级 : 是（最低要求 %s）\n", st.MinVer)
		}
		if st.Package != nil {
			fmt.Printf("安装包   : %s（%.1f MB）\n", st.Package.Name, float64(st.Package.Size)/(1<<20))
		} else {
			fmt.Println("安装包   : 无（该发布未提供当前平台的包）")
		}
		if st.ReleaseURL != "" {
			fmt.Printf("发布页   : %s\n", st.ReleaseURL)
		}
		if st.Changelog != "" {
			fmt.Printf("更新说明 :\n%s\n", st.Changelog)
		}
	case st.LatestVersion != "":
		fmt.Printf("最新版本 : %s\n已是最新版本。\n", st.LatestVersion)
	}
}

// replaceSelf 把下载到的安装包解出二进制并原子替换当前可执行文件。
//
// 步骤：解包（tar.gz/zip/裸二进制）→ 写临时文件到同目录 → 备份旧文件 → rename。
// 同目录 rename 保证原子性；失败时旧文件仍在（备份路径会打印出来）。
func replaceSelf(archive, fromVersion, toVersion string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("定位当前可执行文件失败: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	bin, cleanup, err := extractBinary(archive, filepath.Dir(exe))
	if err != nil {
		return err
	}
	defer cleanup()

	fi, err := os.Stat(exe)
	if err != nil {
		return err
	}
	backup := exe + ".bak-" + strings.TrimPrefix(fromVersion, "v")
	if err := copyFileMode(exe, backup, fi.Mode()); err != nil {
		return fmt.Errorf("备份当前二进制失败: %w", err)
	}
	tmp := filepath.Join(filepath.Dir(exe), ".jio-new-"+filepath.Base(exe))
	if err := copyFileMode(bin, tmp, 0o755); err != nil {
		return fmt.Errorf("写入新二进制失败: %w", err)
	}
	if err := os.Rename(tmp, exe); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("替换二进制失败（旧文件已备份到 %s）: %w", backup, err)
	}
	fmt.Printf("\n已替换为 %s。\n旧版本备份：%s\n", toVersion, backup)
	if runtime.GOOS != "windows" {
		fmt.Println("请重启服务，并执行 `jio upgrade` 应用数据库迁移。")
	} else {
		fmt.Println("请停止并重新启动服务（Windows 下正在运行的 exe 无法覆盖，请在服务停止后重试本命令）。")
	}
	return nil
}

// extractBinary 从安装包里取出二进制，返回路径与清理函数。
// 支持 .tar.gz/.tgz（取包内唯一的可执行文件或名为 jio 的文件）、.zip、以及裸二进制。
func extractBinary(archive, workDir string) (string, func(), error) {
	lower := strings.ToLower(archive)
	switch {
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return extractFromTarGz(archive, workDir)
	case strings.HasSuffix(lower, ".zip"):
		return extractFromZip(archive, workDir)
	case strings.HasSuffix(lower, ".exe"), !strings.Contains(filepath.Base(lower), "."):
		return archive, func() {}, nil
	default:
		return "", func() {}, fmt.Errorf("无法识别的安装包格式: %s（支持 .tar.gz/.zip/裸二进制）", filepath.Base(archive))
	}
}

func extractFromTarGz(archive, workDir string) (string, func(), error) {
	f, err := os.Open(archive)
	if err != nil {
		return "", func() {}, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", func() {}, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", func() {}, err
		}
		if h.Typeflag != tar.TypeReg || !isJioBinary(h.Name) {
			continue
		}
		out := filepath.Join(workDir, ".jio-extract-"+filepath.Base(h.Name))
		dst, err := os.OpenFile(out, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			return "", func() {}, err
		}
		if _, err := io.Copy(dst, tr); err != nil {
			dst.Close()
			_ = os.Remove(out)
			return "", func() {}, err
		}
		if err := dst.Close(); err != nil {
			_ = os.Remove(out)
			return "", func() {}, err
		}
		return out, func() { _ = os.Remove(out) }, nil
	}
	return "", func() {}, errors.New("安装包内没有找到 jio 可执行文件")
}

func extractFromZip(archive, workDir string) (string, func(), error) {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return "", func() {}, err
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() || !isJioBinary(zf.Name) {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return "", func() {}, err
		}
		out := filepath.Join(workDir, ".jio-extract-"+filepath.Base(zf.Name))
		dst, err := os.OpenFile(out, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			rc.Close()
			return "", func() {}, err
		}
		_, copyErr := io.Copy(dst, rc)
		rc.Close()
		dst.Close()
		if copyErr != nil {
			_ = os.Remove(out)
			return "", func() {}, copyErr
		}
		return out, func() { _ = os.Remove(out) }, nil
	}
	return "", func() {}, errors.New("安装包内没有找到 jio 可执行文件")
}

// isJioBinary 判断归档条目是否是可执行文件。
func isJioBinary(name string) bool {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(name, "\\", "/")))
	base = strings.TrimSuffix(base, ".exe")
	return base == "oranovel" || base == "jio"
}

func copyFileMode(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err
}
