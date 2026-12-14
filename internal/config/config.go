// Package config 负责加载服务配置。
//
// 优先级：环境变量 > 配置文件 > 内置默认值。容器交付时客户只改 .env，
// 本地开发才用 config.yaml，两者共用同一份结构体。
package config

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// Config 是全量运行配置。最小生产模板见 deploy/.env.example, 完整变量参考见 deploy/ENV.md。
type Config struct {
	Env        string // dev | production
	Version    string // 构建时注入
	SiteURL    string // 前端站点地址（Next），必须带协议
	APIURL     string // 本 API 的对外地址，例如 https://api.example.com
	SiteName   string // 站点名称
	Timezone   string // 站点时区，默认 Asia/Shanghai
	SecretKey  string // 签名密钥，至少 32 字节
	ListenAddr string // HTTP 监听地址
	// FrontendURL 是前端站点地址，用于安装未完成时的提示与支付回跳兜底。
	FrontendURL    string
	TrustedProxies []string // 反向代理地址，Caddy 部署时填容器网段
	AutoMigrate    bool     // 启动时是否自动执行迁移
	// NodeType 区分主/应用机器，只影响「谁该做独占地工作」：
	//   - "master"（默认）：跑迁移、跑 worker/定时任务、跑 HTTP；
	//   - "slave"：只跑 HTTP，拒绝执行迁移与 worker。
	//
	// 定时任务另有 advisory lock 兜底：即使多台误配成 master，也只有一台真正跑。
	NodeType string
	DB       DBConfig
	Redis    RedisConfig
	Storage  StorageConfig
	Search   SearchConfig
	Payment  PaymentConfig
	Update   UpdateConfig
	Ops      OpsConfig
	// CORS 是跨域策略；前端与 API 分域部署时必填。
	CORS CORSConfig
	// Cookie 是会话与刷新令牌 Cookie 的公共属性。
	Cookie CookieConfig
	// AdminRoles 是允许进入 /api/v1/admin 的角色集合。
	AdminRoles []string
}

// CORSConfig 是跨域白名单。AllowCredentials 为真时 Origins 必须是精确 Origin，
// 不能是 "*"（Fetch 规范禁止通配符与凭据同时出现）。
type CORSConfig struct {
	AllowedOrigins   []string
	AllowCredentials bool
	MaxAge           time.Duration
}

// CookieConfig 是所有 Cookie 的公共属性。
//
// 前端与 API 同属一个注册域（www.example.com 与 api.example.com）时，
// SameSite=Lax 已足够：二者属于 same-site。只有跨注册域才需要 None + Secure。
type CookieConfig struct {
	Domain   string // 生产 .example.com；本地留空（host-only）
	Secure   bool   // 生产 true；None 时浏览器强制要求
	SameSite string // lax | none | strict
}

// SetCookie 是写 Cookie 的唯一入口，保证 Domain/Secure/SameSite 三处一致。
//
// 原实现用 c.Request.TLS != nil 判断 Secure，在 Caddy 终止 TLS 的部署里恒为
// false，导致生产环境下发的是非 Secure Cookie。
func (c *Config) SetCookie(ctx *gin.Context, name, value string, maxAge int, path string, httpOnly bool) {
	sameSite := http.SameSiteLaxMode
	switch strings.ToLower(strings.TrimSpace(c.Cookie.SameSite)) {
	case "none":
		sameSite = http.SameSiteNoneMode
	case "strict":
		sameSite = http.SameSiteStrictMode
	}
	ctx.SetSameSite(sameSite)
	ctx.SetCookie(name, value, maxAge, path, c.Cookie.Domain, c.Cookie.Secure, httpOnly)
}

// 节点类型取值。
const (
	NodeMaster = "master"
	NodeSlave  = "slave"
)

// IsMaster 报告本节点是否承担独占工作（迁移、定时任务）。
func (c *Config) IsMaster() bool { return c.NodeType != NodeSlave }

// ValidNodeType 判断取值是否合法（空串表示未设置，Load 会补默认）。
func ValidNodeType(v string) bool {
	switch v {
	case "", NodeMaster, NodeSlave:
		return true
	}
	return false
}

// DBConfig PostgreSQL 连接参数。
type DBConfig struct {
	DSN             string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	// ConnectTimeout 是启动时等待数据库就绪的总时长。
	//
	// Docker Desktop 重启后会把上次运行的容器一起拉起来，postgres 与应用
	// 几乎同时启动，compose 的 depends_on 健康检查这时不生效。这个窗口内
	// 进程会持续重试连接，而不是一次失败就退出。设为 0 关闭（本地开发改代码更快）。
	ConnectTimeout time.Duration
}

// RedisConfig 缓存与队列。
type RedisConfig struct {
	Addr     string
	Password string
	DB       int
}

// StorageConfig 文件存储。Driver 为 local 或 s3。
type StorageConfig struct {
	Driver      string
	LocalRoot   string // 公开上传目录
	PrivateRoot string // 私有附件目录，必须在 web 根之外
	// PublicBaseURL 是公开文件的外部访问前缀（S3/OSS 的 CDN 域名）。
	// 为空时公开文件一律落 LocalRoot，由本站 /uploads 直出。
	PublicBaseURL string
	S3Endpoint    string
	// S3Bucket 是私有桶，绝不设为匿名可读。
	S3Bucket string
	// S3PublicBucket 是公开桶（封面等）。为空时与 S3Bucket 共用，此时公开桶
	// 必须匿名可读，私有对象也会跟着可读——因此推荐显式拆成两个桶。
	S3PublicBucket   string
	S3Region         string
	S3AccessKey      string
	S3SecretKey      string
	S3ForcePathStyle bool
}

// SearchConfig 是 Meilisearch 的默认配置。
//
// 与 Storage 同一套优先级：这里只提供**默认值**，后台「全局&功能 → 站内搜索
// → MeiliSearch 引擎」里填过的字段以设置为准。两者都为空时搜索回落到
// PostgreSQL 全文检索，不影响任何功能。
//
// 变量名沿用 ORANOVEL_ 前缀，与库内其它配置一致（镜像自带的 MEILI_* 是
// Meilisearch 自己的运行时变量，不要混用）。
type SearchConfig struct {
	// Enabled 为真且 Host 非空时才启用。
	Enabled bool
	// Host 是引擎地址，例如 http://meilisearch:7700 或 https://search.example.com。
	Host string
	// APIKey 需要索引与搜索权限（Meilisearch 的 Master Key 或对应的 API Key）。
	APIKey string
	// IndexPrefix 用于多站点共用一个实例时隔离索引。
	IndexPrefix string
}

// PaymentConfig 支付网关凭据。
type PaymentConfig struct {
	DefaultGateway string // mock | alipay | wechat
	AutoRefund     bool
	Alipay         AlipayConfig
	Wechat         WechatConfig
}

// AlipayConfig 支付宝开放平台参数。
type AlipayConfig struct {
	AppID      string
	PrivateKey string
	PublicKey  string
	NotifyURL  string
}

// WechatConfig 微信支付 v3 参数。
type WechatConfig struct {
	MchID      string
	AppID      string
	APIv3Key   string
	SerialNo   string
	PrivateKey string
	NotifyURL  string
}

// UpdateConfig 版本更新检查与安装包下载。
//
// 数据源是 Gitea 仓库的 Release：tag 即版本，附件即安装包。
// 仓库为空则关闭检查（后台仍可看当前版本，只是不提示新版本）。
type UpdateConfig struct {
	// Server 是 Gitea 站点根地址，例如 https://git.example.com。
	Server string
	// Repo 是仓库，形如 owner/repo。
	Repo string
	// Token 用于私有仓库（可选）。
	Token string
	// Check 为 false 时不在 worker 中每日检查（后台仍可手动查询）。
	Check bool
}

// OpsConfig 是系统运维中心的运行参数。
//
// 采集间隔、历史保留、缓冲区容量这类参数只通过环境变量配置：它们几乎不会被
// 站长在后台调整，走设置表反而会引入缓存失效与多节点广播的开销。
// 后台可调的保留天数/导出上限来自 schema 域的 "ops" 设置。
type OpsConfig struct {
	// LogRingSize 是进程日志内存环容量（条）。0 表示不启用内存环。
	LogRingSize int
	// SampleInterval 是性能指标采样间隔。
	SampleInterval time.Duration
	// HistoryMinutes 是趋势历史保留时长（分钟粒度）。
	HistoryMinutes int
	// TaskLogSize 是 Redis 中保留的任务执行记录条数。
	TaskLogSize int
	// EnablePprof 控制是否挂载 /admin/ops/pprof（仍需 ops.performance.manage 权限）。
	EnablePprof bool
	// ExportMaxDays / ExportMaxRows 是导出接口的兜底上限；
	// 后台设置里的值可以更严格，但不能超过这里的硬上限。
	ExportMaxDays int
	ExportMaxRows int
	// AuditRetainDays 是审计日志保留天数（默认 180）。
	AuditRetainDays int
	// TaskRunRetainDays 是任务执行历史（ops_task_runs）保留天数（默认 30）。
	TaskRunRetainDays int
	// QueueConcurrency 是 worker 同时执行的任务数（默认 4）。
	// 队列只有一个 default，慢任务（TTS、AI 审核）会与 30 秒级的落库任务
	// 抢同一个池子，所以要按实际负载可调，而不是写死在代码里。
	QueueConcurrency int
	// QueueWeights 是各队列的相对消费权重。
	// 策略涉及的队列一定会被订阅（worker 会补上缺失项），这里只调相对吞吐。
	QueueWeights map[string]int
	// WorkerQueues 是本节点要消费的队列分片（ORANOVEL_WORKER_QUEUES）。
	// 空表示订阅全部队列。多实例部署时可以让部分节点只消费 io 队列，
	// 把并发槽位让给秒级落库；名字是否被任务使用由 worker 校验。
	WorkerQueues []string
	// ArchiveRetainDays 是 Asynq 归档任务的默认保留天数（默认 7）。
	// 后台 ops/performance 里可以覆盖；归档任务本身永久留在 Redis，
	// 没有这个清理周期就只会涨。
	ArchiveRetainDays int
}

// Load 读取环境变量并填充默认值。dbDSN 为空表示尚未安装，服务仍可启动并进入安装向导。
func Load(version string) (*Config, error) {
	// 队列消费权重。格式非法直接启动失败：静默忽略会让一半任务排队却没人消费，
	// 这种错应该在最显眼的位置暴露，而不是等运维去翻日志。
	queueWeights, err := parseQueueWeights(env("ORANOVEL_QUEUE_WEIGHTS", "default=6,io=2"))
	if err != nil {
		return nil, err
	}
	// worker 队列分片。名字语法在这里校验；是否是策略已知的队列由
	// worker 校验（config 不能反向依赖 jobs 包）。
	workerQueues, err := parseWorkerQueues(env("ORANOVEL_WORKER_QUEUES", ""))
	if err != nil {
		return nil, err
	}
	cfg := &Config{
		Env:            env("ORANOVEL_ENV", "dev"),
		Version:        version,
		SiteURL:        strings.TrimRight(env("ORANOVEL_SITE_URL", ""), "/"),
		SiteName:       env("ORANOVEL_SITE_NAME", "OraBit"),
		Timezone:       env("ORANOVEL_TZ", "Asia/Shanghai"),
		SecretKey:      env("ORANOVEL_SECRET_KEY", ""),
		ListenAddr:     env("ORANOVEL_LISTEN", ":8080"),
		APIURL:         strings.TrimRight(env("ORANOVEL_API_URL", ""), "/"),
		FrontendURL:    strings.TrimRight(env("ORANOVEL_FRONTEND_URL", env("ORANOVEL_SITE_URL", "")), "/"),
		TrustedProxies: splitList(env("ORANOVEL_TRUSTED_PROXIES", "")),
		AutoMigrate:    envBool("ORANOVEL_AUTO_MIGRATE", false),
		NodeType:       env("ORANOVEL_NODE_TYPE", NodeMaster),
		CORS: CORSConfig{
			AllowedOrigins:   splitList(env("ORANOVEL_CORS_ORIGINS", "http://localhost:3000,http://127.0.0.1:3000")),
			AllowCredentials: envBool("ORANOVEL_CORS_ALLOW_CREDENTIALS", true),
			MaxAge:           time.Duration(envInt("ORANOVEL_CORS_MAX_AGE_MIN", 600)) * time.Minute,
		},
		Cookie: CookieConfig{
			Domain:   env("ORANOVEL_COOKIE_DOMAIN", ""),
			Secure:   envBool("ORANOVEL_COOKIE_SECURE", env("ORANOVEL_ENV", "dev") == "production"),
			SameSite: env("ORANOVEL_COOKIE_SAMESITE", "lax"),
		},
		AdminRoles: splitList(env("ORANOVEL_ADMIN_ROLES", "admin,super_admin")),
		DB: DBConfig{
			DSN:             env("ORANOVEL_DATABASE_DSN", ""),
			MaxOpenConns:    envInt("ORANOVEL_DB_MAX_OPEN", 25),
			MaxIdleConns:    envInt("ORANOVEL_DB_MAX_IDLE", 10),
			ConnMaxLifetime: time.Duration(envInt("ORANOVEL_DB_CONN_LIFETIME_MIN", 30)) * time.Minute,
			ConnectTimeout:  time.Duration(envInt("ORANOVEL_DB_CONNECT_TIMEOUT_SEC", 30)) * time.Second,
		},
		Redis: RedisConfig{
			Addr:     env("ORANOVEL_REDIS_ADDR", "127.0.0.1:6379"),
			Password: env("ORANOVEL_REDIS_PASSWORD", ""),
			DB:       envInt("ORANOVEL_REDIS_DB", 0),
		},
		Storage: StorageConfig{
			Driver:           env("ORANOVEL_STORAGE_DRIVER", "local"),
			LocalRoot:        env("ORANOVEL_STORAGE_LOCAL_ROOT", "./data/uploads"),
			PrivateRoot:      env("ORANOVEL_PRIVATE_STORAGE_ROOT", "./data/private"),
			PublicBaseURL:    env("ORANOVEL_STORAGE_PUBLIC_URL", ""),
			S3Endpoint:       env("ORANOVEL_S3_ENDPOINT", ""),
			S3Bucket:         env("ORANOVEL_S3_BUCKET", ""),
			S3PublicBucket:   env("ORANOVEL_S3_PUBLIC_BUCKET", ""),
			S3Region:         env("ORANOVEL_S3_REGION", ""),
			S3AccessKey:      env("ORANOVEL_S3_ACCESS_KEY", ""),
			S3SecretKey:      env("ORANOVEL_S3_SECRET_KEY", ""),
			S3ForcePathStyle: envBool("ORANOVEL_S3_FORCE_PATH_STYLE", true),
		},
		Search: SearchConfig{
			// 默认不启用：没配实例的站点不该在启动时连一个不存在的地址。
			Enabled:     envBool("ORANOVEL_MEILI_ENABLED", false),
			Host:        env("ORANOVEL_MEILI_HOST", ""),
			APIKey:      envSecret("ORANOVEL_MEILI_API_KEY"),
			IndexPrefix: env("ORANOVEL_MEILI_INDEX_PREFIX", "oranovel"),
		},
		Payment: PaymentConfig{
			DefaultGateway: env("ORANOVEL_PAYMENT_DEFAULT", "mock"),
			AutoRefund:     envBool("ORANOVEL_PAYMENT_AUTO_REFUND", false),
			Alipay: AlipayConfig{
				AppID:      env("ORANOVEL_ALIPAY_APP_ID", ""),
				PrivateKey: envSecret("ORANOVEL_ALIPAY_PRIVATE_KEY"),
				PublicKey:  envSecret("ORANOVEL_ALIPAY_PUBLIC_KEY"),
				NotifyURL:  env("ORANOVEL_ALIPAY_NOTIFY_URL", ""),
			},
			Wechat: WechatConfig{
				MchID:      env("ORANOVEL_WECHAT_MCH_ID", ""),
				AppID:      env("ORANOVEL_WECHAT_APP_ID", ""),
				APIv3Key:   envSecret("ORANOVEL_WECHAT_API_V3_KEY"),
				SerialNo:   env("ORANOVEL_WECHAT_SERIAL", ""),
				PrivateKey: envSecret("ORANOVEL_WECHAT_PRIVATE_KEY"),
				NotifyURL:  env("ORANOVEL_WECHAT_NOTIFY_URL", ""),
			},
		},
		Update: UpdateConfig{
			Server: env("ORANOVEL_UPDATE_SERVER", "https://git.orabit.net"),
			Repo:   env("ORANOVEL_UPDATE_REPO", "Orabit/oranovel-api"),
			Token:  envSecret("ORANOVEL_UPDATE_TOKEN"),
			Check:  envBool("ORANOVEL_UPDATE_CHECK", true),
		},
		Ops: OpsConfig{
			LogRingSize:     envInt("ORANOVEL_OPS_LOG_RING_SIZE", 5000),
			SampleInterval:  time.Duration(envInt("ORANOVEL_OPS_SAMPLE_INTERVAL_SEC", 5)) * time.Second,
			HistoryMinutes:  envInt("ORANOVEL_OPS_HISTORY_MINUTES", 1440),
			TaskLogSize:     envInt("ORANOVEL_OPS_TASKLOG_SIZE", 2000),
			EnablePprof:     envBool("ORANOVEL_OPS_ENABLE_PPROF", false),
			ExportMaxDays:   envInt("ORANOVEL_OPS_EXPORT_MAX_DAYS", 31),
			ExportMaxRows:   envInt("ORANOVEL_OPS_EXPORT_MAX_ROWS", 100000),
			AuditRetainDays: envInt("ORANOVEL_AUDIT_RETAIN_DAYS", 180),

			TaskRunRetainDays: envInt("ORANOVEL_OPS_TASKRUN_RETAIN_DAYS", 30),

			QueueConcurrency:  envInt("ORANOVEL_QUEUE_CONCURRENCY", 4),
			QueueWeights:      queueWeights,
			WorkerQueues:      workerQueues,
			ArchiveRetainDays: envInt("ORANOVEL_OPS_ARCHIVE_RETAIN_DAYS", 7),
		},
	}
	if cfg.Env == "production" && cfg.SecretKey == "" {
		return nil, errors.New("生产环境必须设置 ORANOVEL_SECRET_KEY")
	}
	if cfg.Env == "production" && cfg.DB.DSN == "" {
		return nil, errors.New("生产环境必须设置 ORANOVEL_DATABASE_DSN")
	}
	if cfg.CORS.AllowCredentials {
		for _, o := range cfg.CORS.AllowedOrigins {
			if o == "*" {
				return nil, errors.New("ORANOVEL_CORS_ORIGINS 不能包含 *：允许携带凭据时必须使用精确 Origin")
			}
		}
	}
	switch strings.ToLower(cfg.Cookie.SameSite) {
	case "lax", "none", "strict":
	default:
		return nil, errors.New("无效的 ORANOVEL_COOKIE_SAMESITE: " + cfg.Cookie.SameSite + "（可选 lax / none / strict）")
	}
	if strings.EqualFold(cfg.Cookie.SameSite, "none") && !cfg.Cookie.Secure {
		return nil, errors.New("SameSite=None 必须同时设置 ORANOVEL_COOKIE_SECURE=true")
	}
	if err := validateCookieDomain(cfg); err != nil {
		return nil, err
	}
	if len(cfg.AdminRoles) == 0 {
		cfg.AdminRoles = []string{"admin", "super_admin"}
	}
	if !ValidNodeType(cfg.NodeType) {
		return nil, errors.New("无效的 ORANOVEL_NODE_TYPE: " + cfg.NodeType + "（可选 master / slave）")
	}
	if cfg.NodeType == "" {
		cfg.NodeType = NodeMaster
	}
	// 运维参数夹取到安全区间，避免误配把进程内存或导出耗时拖爆。
	if cfg.Ops.LogRingSize < 0 {
		cfg.Ops.LogRingSize = 0
	}
	if cfg.Ops.LogRingSize > 200_000 {
		cfg.Ops.LogRingSize = 200_000
	}
	if cfg.Ops.SampleInterval < time.Second {
		cfg.Ops.SampleInterval = 5 * time.Second
	}
	if cfg.Ops.HistoryMinutes < 5 {
		cfg.Ops.HistoryMinutes = 1440
	}
	if cfg.Ops.HistoryMinutes > 43_200 { // 30 天
		cfg.Ops.HistoryMinutes = 43_200
	}
	if cfg.Ops.TaskLogSize < 0 {
		cfg.Ops.TaskLogSize = 0
	}
	if cfg.Ops.TaskLogSize > 100_000 {
		cfg.Ops.TaskLogSize = 100_000
	}
	if cfg.Ops.ExportMaxDays <= 0 {
		cfg.Ops.ExportMaxDays = 31
	}
	if cfg.Ops.ExportMaxRows <= 0 {
		cfg.Ops.ExportMaxRows = 100_000
	}
	if _, err := time.LoadLocation(cfg.Timezone); err != nil {
		return nil, errors.New("无效的 ORANOVEL_TZ: " + cfg.Timezone)
	}
	return cfg, nil
}

// IsDev 报告当前是否开发环境（信号：mock 网关、演示数据、宽松日志）。
func (c *Config) IsDev() bool { return c.Env != "production" }

func env(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

func envSecret(key string) string {
	if v, ok := os.LookupEnv(key); ok {
		return strings.ReplaceAll(v, `\n`, "\n")
	}
	return ""
}

func envInt(key string, fallback int) int {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}

func splitList(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// hostOf 取 URL 的主机名；解析失败返回空串。
func hostOf(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return u.Hostname()
}

// firstNonEmpty 返回第一个非空值。
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// validateCookieDomain 检查 Cookie Domain 是否覆盖前端站点所在域。
//
// 浏览器会静默丢弃 Domain 不匹配的 Set-Cookie，表现为「登录成功但刷新就掉线」，
// 排查成本极高，因此在启动时直接拒绝。留空表示 host-only，永远合法。
func validateCookieDomain(cfg *Config) error {
	d := strings.TrimPrefix(cfg.Cookie.Domain, ".")
	if d == "" {
		return nil
	}
	host := hostOf(firstNonEmpty(cfg.FrontendURL, cfg.SiteURL))
	if host == "" {
		return errors.New("设置了 ORANOVEL_COOKIE_DOMAIN 时必须同时配置 ORANOVEL_FRONTEND_URL 或 ORANOVEL_SITE_URL")
	}
	if !strings.EqualFold(host, d) && !strings.HasSuffix(strings.ToLower(host), "."+strings.ToLower(d)) {
		return fmt.Errorf("ORANOVEL_COOKIE_DOMAIN=%s 与前端地址 %s 不匹配：浏览器会丢弃该 Cookie", cfg.Cookie.Domain, host)
	}
	return nil
}

// queueWeightLimit 限制单个队列的权重范围：过低等于不消费，过高会挤掉其它队列。
const (
	queueWeightMin = 1
	queueWeightMax = 20
)

// queueNameRe 与 ops 包对队列名的约束保持一致（字母数字与 ._-，不超过 64 字符）。
// 这里不能用 internal/ops 的正则：ops 依赖 config，反向引用会成环。
var queueNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// parseQueueWeights 解析 ORANOVEL_QUEUE_WEIGHTS，格式 "default=6,io=2"。
//
// 只做语法与范围校验，不校验队列名是否被任务使用：worker 会把策略涉及
// 但配置里缺失的队列以兜底权重补上，这里多配一个暂时没人用的队列也无害。
func parseQueueWeights(v string) (map[string]int, error) {
	weights := map[string]int{}
	v = strings.TrimSpace(v)
	if v == "" {
		return weights, nil
	}
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, raw, ok := strings.Cut(part, "=")
		name, raw = strings.TrimSpace(name), strings.TrimSpace(raw)
		if !ok || name == "" || raw == "" {
			return nil, fmt.Errorf("ORANOVEL_QUEUE_WEIGHTS 格式错误：%q 应为 队列名=权重", part)
		}
		if !queueNameRe.MatchString(name) {
			return nil, fmt.Errorf("ORANOVEL_QUEUE_WEIGHTS 队列名 %q 含非法字符", name)
		}
		weight, err := strconv.Atoi(raw)
		if err != nil || weight < queueWeightMin || weight > queueWeightMax {
			return nil, fmt.Errorf("ORANOVEL_QUEUE_WEIGHTS 队列 %s 的权重 %q 必须是 %d..%d 的整数", name, raw, queueWeightMin, queueWeightMax)
		}
		weights[name] = weight
	}
	return weights, nil
}

// parseWorkerQueues 解析 ORANOVEL_WORKER_QUEUES（逗号分隔队列名），空值返回 nil。
//
// 只做语法校验与去重；队列是否被任务使用由 worker 在启动时校验并拒绝，
// 拼错队列名静默忽略会让那个分片永远无人消费，这种错必须最显眼地暴露。
func parseWorkerQueues(v string) ([]string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, 4)
	for _, part := range strings.Split(v, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if !queueNameRe.MatchString(name) {
			return nil, fmt.Errorf("ORANOVEL_WORKER_QUEUES 队列名 %q 含非法字符", name)
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}
