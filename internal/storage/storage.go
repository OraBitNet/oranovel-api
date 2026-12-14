// Package storage 抽象文件存储。
//
// 两类文件严格分离：
//   - 公开文件（图片、附件）：写入公开根目录，可由 /static 或对象存储直接访问；
//   - 私有文件（付费资源）：只存 storage_key，绝不暴露直链，必须经令牌下载。
//
// 私有文件的 key 是随机串，不是用户可控路径；写入权限 0600。
package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/refresh"
)

// ErrNotFound 表示对象不存在。
var ErrNotFound = errors.New("storage_not_found")

// Driver 是存储驱动接口。
type Driver interface {
	// Put 写入对象并返回存储 key。
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error
	// Open 读取对象流。调用方负责 Close。
	Open(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error)
	// Delete 删除对象（不存在不报错）。
	Delete(ctx context.Context, key string) error
	// Exists 判断对象是否存在。
	Exists(ctx context.Context, key string) bool
	// Name 返回驱动名（local / s3）。
	Name() string
}

// ObjectInfo 描述一个对象。
type ObjectInfo struct {
	Size        int64
	ContentType string
	ModTime     time.Time
}

// Prober 是可选的主动探测：S3 检查桶是否可达且凭据有效，本地驱动检查目录可写。
//
// 只做轻量探测（HeadBucket / 建一个临时文件后立即删除），不读写业务对象。
type Prober interface {
	Probe(ctx context.Context) error
}

// Probe 对驱动做一次主动探测；驱动未实现 Prober 时视为无需探测。
func Probe(ctx context.Context, drv Driver) error {
	if p, ok := drv.(Prober); ok {
		return p.Probe(ctx)
	}
	return nil
}

// Resolver 在配置变化后重建存储驱动。
//
// 后台「对象存储」设置改完后调用 Reload，下一次取驱动会用新配置；
// 构造失败时保留上一组可用驱动，避免一次笔误把封面能力整个打挂。
//
// 驱动的持有方（HTTP 层、模块服务）在每次请求时取当前驱动，因此设置保存后
// 无需重启进程即可生效。「保存时 Reload」只覆盖处理该请求的进程，serve 与
// worker 是独立进程，因此取驱动时额外走 refresh.Policy 的 TTL 自愈。
type Resolver struct {
	mu       sync.RWMutex
	cfgFn    func() PrivateConfig
	publicFn func(PrivateConfig) (Driver, string, error)
	build    func(PrivateConfig) (Driver, error)
	private  Driver
	public   Driver
	prefix   string

	// appliedCfg 记录当前驱动对应的配置，配置没变时跳过重建。
	appliedCfg PrivateConfig
	applied    bool

	policy *refresh.Policy
}

// storageReloadTTL 是跨进程配置生效的最大延迟。
const storageReloadTTL = 30 * time.Second

// NewResolver 构造解析器。
//
// cfgFn 每次返回当前期望配置；具体构建函数由 SetBuilders 注入（nil 表示
// 该侧不参与重建），启动时已构造好的驱动用 Seed 注入。
func NewResolver(cfgFn func() PrivateConfig) *Resolver {
	r := &Resolver{cfgFn: cfgFn}
	r.policy = refresh.New(storageReloadTTL, r.refreshFromConfig)
	return r
}

// SetBuilders 设置重建函数。private 构建私有驱动，public 构建公开驱动与访问前缀。
func (r *Resolver) SetBuilders(private func(PrivateConfig) (Driver, error),
	public func(PrivateConfig) (Driver, string, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.build = private
	r.publicFn = public
}

// Seed 写入启动时已构造好的驱动。
//
// 同时打点，否则首次取驱动会误判为过期而立刻重读一次设置。
func (r *Resolver) Seed(private, public Driver, prefix string) {
	r.mu.Lock()
	r.private, r.public, r.prefix = private, public, prefix
	r.mu.Unlock()
	r.policy.Mark()
}

// Reload 按当前配置重建驱动。返回私有驱动的错误（公开驱动失败只记日志）。
func (r *Resolver) Reload() error {
	if r == nil {
		return nil
	}
	return r.policy.Run()
}

// refreshFromConfig 读当前配置，变化时才重建；由 policy 串行调用。
//
// 配置未变直接返回：policy 仍会顺延检查时间，这里不必重复构造 S3 客户端。
func (r *Resolver) refreshFromConfig() error {
	if r.cfgFn == nil {
		return nil
	}
	cfg := r.cfgFn()
	r.mu.RLock()
	applied, known := r.appliedCfg, r.applied
	r.mu.RUnlock()
	if known && cfg == applied {
		return nil
	}
	return r.rebuild(cfg)
}

// rebuild 用给定配置重建并替换驱动；调用方（policy）保证串行。
func (r *Resolver) rebuild(cfg PrivateConfig) error {
	r.mu.RLock()
	build, publicFn := r.build, r.publicFn
	r.mu.RUnlock()

	var privErr error
	var priv, pub Driver
	var prefix string
	if build != nil {
		priv, privErr = build(cfg)
	}
	if publicFn != nil {
		var err error
		pub, prefix, err = publicFn(cfg)
		if err != nil {
			// 公开驱动失败不阻断私有重建：封面与付费附件互不影响。
			pub, prefix = nil, ""
		}
	}
	if privErr != nil {
		return privErr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.private, r.public, r.prefix = priv, pub, prefix
	r.appliedCfg, r.applied = cfg, true
	return nil
}

// Private 返回当前私有驱动（可能为 nil）。
//
// 过期时先在读路径上自愈；失败不向调用方报错，沿用上一份驱动比让读写
// 整体不可用更好，真实原因会由出错的那次读写暴露出来。
func (r *Resolver) Private() Driver {
	if r == nil {
		return nil
	}
	_ = r.policy.RunIfStale()
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.private
}

// Public 返回当前公开驱动与访问前缀（可能为 nil / 空串）。
func (r *Resolver) Public() (Driver, string) {
	if r == nil {
		return nil, ""
	}
	_ = r.policy.RunIfStale()
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.public, r.prefix
}

// OpenPublic 构造公开存储驱动：封面、头像等需要直链访问的图片。
//
// 返回的 urlPrefix 是可直接拼到存储 key 前面的访问前缀：
//   - 本地驱动固定为 /uploads，由 http 层流式输出；
//   - S3 驱动使用配置的公开域名（publicBaseURL），通常接 CDN。
//
// S3 已配置但没有公开域名时回落本地：把文件写进私有桶却不给访问前缀，
// 前端只会拿到一个 404 的封面。
func OpenPublic(ctx context.Context, cfg PrivateConfig) (Driver, string, error) {
	publicBaseURL := strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	bucket := cfg.S3PublicBucket
	if bucket == "" {
		bucket = cfg.S3Bucket
	}
	if cfg.Driver == "s3" && bucket != "" {
		if publicBaseURL != "" {
			drv, err := NewS3(ctx, S3Config{
				Endpoint: cfg.S3Endpoint, Bucket: bucket, Region: cfg.S3Region,
				AccessKey: cfg.S3AccessKey, SecretKey: cfg.S3SecretKey,
				ForcePathStyle: cfg.S3ForcePathStyle,
			})
			if err != nil {
				return nil, "", err
			}
			return drv, publicBaseURL, nil
		}
	}
	if cfg.PublicRoot == "" {
		return nil, "", nil
	}
	drv, err := NewLocal(cfg.PublicRoot)
	if err != nil {
		return nil, "", err
	}
	return drv, "/uploads", nil
}

// NewPublicKey 生成公开文件的存储 key，按日期分目录便于运维清理。
func NewPublicKey(prefix, ext string) string {
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		prefix = "public"
	}
	return prefix + "/" + time.Now().UTC().Format("2006/01") + "/" + NewPrivateKey(ext)
}

// PrivateConfig 是构造存储驱动所需的配置（避免 storage 依赖 config 包）。
type PrivateConfig struct {
	Driver      string
	PrivateRoot string
	// PublicRoot 是公开上传目录；与 PrivateRoot 分离，公开文件可以直链访问。
	PublicRoot string
	S3Endpoint string
	// S3Bucket 是私有对象的桶，绝不能被设为匿名可读。
	S3Bucket string
	// S3PublicBucket 是公开对象的桶（封面等），通常设为匿名可读并接 CDN。
	//
	// 为空时公开文件回落 S3Bucket，与拆分前的行为一致；但两者共用一个桶意味着
	// 要让封面可直链就得把桶开成匿名可读，私有对象也会跟着可读，新部署应拆开。
	S3PublicBucket   string
	S3Region         string
	S3AccessKey      string
	S3SecretKey      string
	S3ForcePathStyle bool
	// PublicBaseURL 是公开对象的访问前缀；为空时本地驱动走 /uploads，
	// S3 驱动回落本地目录（见 OpenPublic）。
	PublicBaseURL string
}

// OpenPrivate 构造私有存储驱动：S3 已配置时用 S3，否则回落到本地私有目录。
// 返回 (nil, nil) 表示两种驱动都不可用，调用方应把私有文件能力降级为不可用。
//
// 装配层只调用一次并把结果传给模块（module.Context.Private），避免每个模块重复初始化。
func OpenPrivate(ctx context.Context, cfg PrivateConfig) (Driver, error) {
	if cfg.Driver == "s3" && cfg.S3Bucket != "" {
		drv, err := NewS3(ctx, S3Config{
			Endpoint: cfg.S3Endpoint, Bucket: cfg.S3Bucket, Region: cfg.S3Region,
			AccessKey: cfg.S3AccessKey, SecretKey: cfg.S3SecretKey,
			ForcePathStyle: cfg.S3ForcePathStyle,
		})
		if err != nil {
			return nil, err
		}
		return drv, nil
	}
	if cfg.PrivateRoot == "" {
		return nil, nil
	}
	return NewLocal(cfg.PrivateRoot)
}

// NewPrivateKey 生成随机存储 key，带扩展名便于运维辨认。
func NewPrivateKey(ext string) string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	ext = strings.ToLower(strings.TrimSpace(ext))
	if ext != "" && !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	// 分两级目录，避免单目录文件过多。
	h := hex.EncodeToString(b)
	return h[:2] + "/" + h[2:4] + "/" + h + safeExt(ext)
}

func safeExt(ext string) string {
	if len(ext) > 12 {
		return ""
	}
	for _, r := range ext {
		if !(r == '.' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return ""
		}
	}
	return ext
}

// NewAssetKey 生成 48 位十六进制附件标识（与 content.asset_key 约定一致）。
func NewAssetKey() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// HashReader 计算内容的 SHA-256，用于去重与完整性校验。
func HashReader(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// LocalDriver 本地磁盘驱动。root 是根目录。
type LocalDriver struct {
	root string
}

// NewLocal 构造本地驱动，并确保根目录存在且权限收紧。
func NewLocal(root string) (*LocalDriver, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("存储根目录为空")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("创建存储目录失败: %w", err)
	}
	return &LocalDriver{root: root}, nil
}

// Name 实现 Driver。
func (d *LocalDriver) Name() string { return "local" }

// resolve 把 key 解析为绝对路径，并阻止路径穿越。
func (d *LocalDriver) resolve(key string) (string, error) {
	key = strings.TrimPrefix(filepath.ToSlash(key), "/")
	if key == "" || strings.Contains(key, "..") {
		return "", errors.New("非法存储 key")
	}
	full := filepath.Join(d.root, filepath.FromSlash(key))
	rel, err := filepath.Rel(d.root, full)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", errors.New("非法存储 key")
	}
	return full, nil
}

// Put 实现 Driver。
func (d *LocalDriver) Put(_ context.Context, key string, r io.Reader, _ int64, _ string) error {
	full, err := d.resolve(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(full, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(f, r); err != nil {
		return err
	}
	return f.Close()
}

// Open 实现 Driver。
func (d *LocalDriver) Open(_ context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	full, err := d.resolve(key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	f, err := os.Open(full)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ObjectInfo{}, ErrNotFound
		}
		return nil, ObjectInfo{}, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, ObjectInfo{}, err
	}
	return f, ObjectInfo{Size: st.Size(), ModTime: st.ModTime()}, nil
}

// Delete 实现 Driver。
func (d *LocalDriver) Delete(_ context.Context, key string) error {
	full, err := d.resolve(key)
	if err != nil {
		return err
	}
	if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Exists 实现 Driver。
func (d *LocalDriver) Exists(_ context.Context, key string) bool {
	full, err := d.resolve(key)
	if err != nil {
		return false
	}
	_, err = os.Stat(full)
	return err == nil
}

// Path 返回本地绝对路径（仅 local 驱动；供 sendfile 使用）。
func (d *LocalDriver) Path(key string) (string, bool) {
	full, err := d.resolve(key)
	if err != nil {
		return "", false
	}
	return full, true
}

// Probe 实现 Prober：建一个临时文件再删除，确认目录可写。
func (d *LocalDriver) Probe(_ context.Context) error {
	f, err := os.CreateTemp(d.root, ".probe-")
	if err != nil {
		return fmt.Errorf("存储目录不可写: %w", err)
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}
