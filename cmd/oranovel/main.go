// Command oranovel 是 oranovel-api 的唯一二进制入口。
//
// 子命令：
//
//	serve     启动 HTTP 服务（前台 + API + 后台静态资源）
//	worker    启动队列 worker 与定时任务
//	migrate   执行数据库迁移
//	upgrade   升级数据库结构（失败回滚）
//	seed      写入演示数据
//	update    检查新版本（--check 为默认行为）
//	version   打印版本
//	check     进程内冒烟自检
//	reconcile 账本对账（后台接口）
//	legal-verify 校验内嵌协议文本与版本清单是否一致（CI 用，不连数据库）
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"time"

	// 内嵌 IANA 时区库：容器/Alpine 精简镜像与 Windows 本地都可能缺系统 tzdata，
	// 否则 ORANOVEL_TZ=Asia/Shanghai 会在启动时报「无效的时区」。
	_ "time/tzdata"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/app"
	"git.orabit.net/orabit/oranovel-api/internal/auth"
	"git.orabit.net/orabit/oranovel-api/internal/cache"
	"git.orabit.net/orabit/oranovel-api/internal/campaign"
	"git.orabit.net/orabit/oranovel-api/internal/campaign/mechanics/checkin"
	"git.orabit.net/orabit/oranovel-api/internal/campaign/mechanics/contest"
	"git.orabit.net/orabit/oranovel-api/internal/campaign/mechanics/flashfree"
	"git.orabit.net/orabit/oranovel-api/internal/campaign/mechanics/task"
	"git.orabit.net/orabit/oranovel-api/internal/config"
	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/core/extension"
	"git.orabit.net/orabit/oranovel-api/internal/database"
	"git.orabit.net/orabit/oranovel-api/internal/engagement"
	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/installer"
	"git.orabit.net/orabit/oranovel-api/internal/jobs"
	"git.orabit.net/orabit/oranovel-api/internal/leaderboard"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/legal"
	"git.orabit.net/orabit/oranovel-api/internal/level"
	"git.orabit.net/orabit/oranovel-api/internal/mailer"
	"git.orabit.net/orabit/oranovel-api/internal/moderation"
	"git.orabit.net/orabit/oranovel-api/internal/module"
	"git.orabit.net/orabit/oranovel-api/internal/module/forum"
	"git.orabit.net/orabit/oranovel-api/internal/notify"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/internal/ops"
	"git.orabit.net/orabit/oranovel-api/internal/page"
	"git.orabit.net/orabit/oranovel-api/internal/recommend"
	"git.orabit.net/orabit/oranovel-api/internal/schema"
	"git.orabit.net/orabit/oranovel-api/internal/search"
	"git.orabit.net/orabit/oranovel-api/internal/setting"
	"git.orabit.net/orabit/oranovel-api/internal/sms"
	"git.orabit.net/orabit/oranovel-api/internal/storage"
	"git.orabit.net/orabit/oranovel-api/internal/tts"
	"git.orabit.net/orabit/oranovel-api/internal/update"
	"git.orabit.net/orabit/oranovel-api/internal/user"
	"git.orabit.net/orabit/oranovel-api/internal/wallet"
	"git.orabit.net/orabit/oranovel-api/migrations"
)

// version 由构建时 -ldflags 注入。
var version = "0.1.0-dev"

func main() {
	cmd := "serve"
	args := []string(nil)
	if len(os.Args) > 1 {
		cmd = os.Args[1]
		args = os.Args[2:]
	}
	log, ring := newLogger()
	if err := run(cmd, args, log, ring); err != nil {
		log.Error("进程退出", "err", err)
		os.Exit(1)
	}
}

// newLogger 构造结构化 logger，并同时把记录复制到进程内存环。
//
// stdout 输出格式保持不变（JSON），内存环仅在 serve/worker 进程里由
// 运维中心读取；ring 为 nil 表示关闭内存环（ORANOVEL_OPS_LOG_RING_SIZE=0）。
func newLogger() (*slog.Logger, *ops.Ring) {
	level := slog.LevelInfo
	if os.Getenv("ORANOVEL_LOG_LEVEL") == "debug" {
		level = slog.LevelDebug
	}
	stdout := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})

	ringSize := 5000
	if v := os.Getenv("ORANOVEL_OPS_LOG_RING_SIZE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			ringSize = n
		}
	}
	if ringSize <= 0 {
		return slog.New(stdout), nil
	}
	ring := ops.NewRing(ringSize)
	ring.SetLevel(level)
	return slog.New(ops.NewMultiHandler(stdout, ring)), ring
}

func run(cmd string, args []string, log *slog.Logger, ring *ops.Ring) error {
	if cmd == "version" {
		fmt.Println(version)
		return nil
	}

	// legal-verify 只校验内嵌协议文本与清单是否一致，不读配置、不连数据库。
	// CI 在构建前跑它：改了 .md 却没同步更新 manifest.json 的 sha256 时，
	// 构建阶段就该失败，而不是等用户在页面上看到新旧混杂的协议。
	if cmd == "legal-verify" {
		if err := legal.Verify(); err != nil {
			return err
		}
		fmt.Println("协议清单校验通过")
		return nil
	}

	cfg, err := config.Load(version)
	if err != nil {
		return err
	}
	// slave 节点禁止执行独占性运维命令：这些命令会改 schema，
	// 在多机上重复执行没有意义，甚至危险（例如两台同时 upgrade）。
	if !cfg.IsMaster() {
		switch cmd {
		case "migrate", "worker", "upgrade", "seed":
			return fmt.Errorf("子命令 %q 只能在 master 节点执行（当前 ORANOVEL_NODE_TYPE=%s）", cmd, cfg.NodeType)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 尚未安装或配置缺失时，serve 仍要能起来展示安装向导；
	// 其余子命令则必须要有数据库。
	needsDB := cmd != "serve" && cmd != "update"
	if cfg.DB.DSN == "" && needsDB {
		return errors.New("未配置 ORANOVEL_DATABASE_DSN")
	}

	var db *database.DB
	// 运维采集器先于数据库构造，以便把 QueryObserver 挂到连接池上。
	// DB 句柄在 Open 返回后通过 SetDB 补挂。
	dbObserversCache := ops.NewDBStats(nil)
	if cfg.DB.DSN != "" {
		db, err = database.Open(database.Config{
			DSN:             cfg.DB.DSN,
			MaxOpenConns:    cfg.DB.MaxOpenConns,
			MaxIdleConns:    cfg.DB.MaxIdleConns,
			ConnMaxLifetime: cfg.DB.ConnMaxLifetime,
			ConnectTimeout:  connectionWait(cmd, cfg),
			Debug:           os.Getenv("ORANOVEL_DB_DEBUG") == "1",
		}, log, dbObserversCache)
		if db != nil {
			dbObserversCache.SetDB(db.SQL)
		}
		if err != nil {
			// 配置了 DSN 却连不上库，不再降级成「未安装模式」：安装向导本身就依赖
			// 数据库（db_connected=false 时只能提示检查配置），把已有数据的站点
			// 丢进 setup 页既没用又会误导。直接失败交给 restart 策略，
			// 下个周期会重新走一遍 connectionWait 给出的重试窗口。
			//
			// 真正的「未安装」是 DSN 为空的情形（不进这段），此时 serve 照常起来，
			// 引导用户填写 .env 后重启。
			return err
		}
	}

	loc, err := loadLocation(cfg.Timezone)
	if err != nil {
		return err
	}

	switch cmd {
	case "migrate":
		if db == nil {
			return errors.New("数据库未连接")
		}
		n, err := migrations.Up(ctx, db.SQL, log)
		if err != nil {
			return err
		}
		log.Info("迁移完成", "applied", n)
		return nil
	case "serve", "worker", "check":
		// 迁移在 Up 内部持有 advisory lock，多节点同时启动只有一个真正执行，
		// 其余等待后直接返回（已是最新）。因此这里不需要额外判断角色。
		//
		// 是否在启动时迁移，**只**由 ORANOVEL_AUTO_MIGRATE 决定。
		//
		// 这里曾经写成 `cfg.AutoMigrate || (serve && IsMaster())`，而默认节点
		// 类型就是 master，于是那个开关恒为真、永远关不掉：运维把
		// ORANOVEL_AUTO_MIGRATE 设成 false 之后依然会在启动时改表结构。
		// 多机部署与「先跑安装向导再迁移」这两种场景都要求它能被关掉。
		//
		// slave 节点无论如何都不迁移：schema 变更应由 master 统一执行。
		shouldMigrate := cmd == "serve" && cfg.AutoMigrate && cfg.IsMaster()
		if db != nil && shouldMigrate {
			if n, err := migrations.Up(ctx, db.SQL, log); err != nil {
				return fmt.Errorf("自动迁移失败: %w", err)
			} else if n > 0 {
				log.Info("启动时自动迁移完成", "applied", n)
			}
		}
	case "upgrade", "seed":
		// 运维命令自己控制迁移时机：这里只做前置校验。
		if db == nil {
			return errors.New("数据库未连接")
		}
	case "update":
		// 更新检查只访问公开版本接口，不依赖数据库。
	default:
		return fmt.Errorf("未知子命令: %s", cmd)
	}

	var rdb = mustRedis(cfg, log)
	var gdb *gorm.DB
	if db != nil {
		gdb = db.Gorm
	}
	var ledgerSvc *ledger.Service
	var walletSvc *wallet.Service
	var installerSvc *installer.Service
	if gdb != nil {
		ledgerSvc = ledger.NewService(gdb, loc, log)
		walletSvc = wallet.NewService(wallet.Options{DB: gdb, Ledger: ledgerSvc, Loc: loc, Log: log})
		installerSvc = installer.New(gdb, log)
	}
	upd := update.New(cfg.Update.Server, cfg.Update.Repo, cfg.Update.Token, cfg.Version)
	if cfg.Storage.Driver != "s3" {
		if err := os.MkdirAll(cfg.Storage.PrivateRoot, 0o700); err != nil {
			log.Warn("创建私有存储目录失败", "dir", cfg.Storage.PrivateRoot, "err", err)
		}
	}

	// 运维子命令：不需要 HTTP 依赖，先处理再装配 API。
	switch cmd {
	case "upgrade":
		return runUpgrade(ctx, cfg, gdb, db, log, args)
	case "seed":
		return runSeed(ctx, cfg, gdb, log, args)
	case "update":
		return runUpdate(ctx, cfg, log, args)
	}

	apiDeps := buildAPIDeps(cfg, log, gdb, rdb, ledgerSvc, walletSvc, loc)
	if apiDeps != nil {
		apiDeps.Update = upd
		// 权限拒绝的安全审计钩子依赖 Deps，必须在装配完成后注册。
		api.InstallSecurityHooks(apiDeps)
	}

	// 系统运维中心：仅在装配好 API 依赖（即有数据库）时启用。
	// 采集器的 DB 统计复用前面挂在连接池上的观察者，避免重复计数。
	var opsSvc *ops.Service
	if apiDeps != nil {
		opsSvc = ops.New(ops.Options{
			Config: cfg, Log: log, DB: gdb, Redis: rdb, Loc: loc,
			Ring:       ring,
			AsynqRedis: asynqRedisOpt(cfg, rdb),
			NodeRole:   nodeRoleFor(cmd, cfg),
			Settings:   opsSettingReader(apiDeps),
		})
		opsSvc.DBStats = dbObserversCache
		dbObserversCache.SetDB(sqlDBOfGorm(gdb))
		apiDeps.Ops = opsSvc
		apiDeps.LogQuerier = ops.NewLogQuerier(gdb, ring, opsSvc.Tasks)
		apiDeps.LogCleaner = ops.NewCleaner(gdb)
		apiDeps.Exporter = ops.NewExporter(apiDeps.LogQuerier, ops.ExportLimits{
			MaxDays: cfg.Ops.ExportMaxDays, MaxRows: cfg.Ops.ExportMaxRows,
		})
		apiDeps.CacheCleaner = ops.NewCacheCleaner(rdb)
	}

	deps := &app.Deps{Config: cfg, Log: log, DB: gdb, Redis: rdb, Ledger: ledgerSvc, Wallet: walletSvc, Loc: loc,
		Installed: installed(ctx, gdb), API: apiDeps, Installer: installerSvc, Update: upd, Ops: opsSvc}
	if apiDeps != nil {
		deps.StorageResolver = apiDeps.StorageResolver
		deps.PublicStorage, deps.PublicURL = apiDeps.StorageResolver.Public()
	}
	if apiDeps != nil {
		deps.Modules = apiDeps.Modules
	}

	switch cmd {
	case "check":
		return app.SelfCheck(ctx, deps)
	case "serve":
		return app.Run(ctx, deps)
	case "worker":
		return app.RunWorker(ctx, deps)
	}
	return nil
}

// asynqRedisOpt 返回队列连接参数；Redis 未配置时返回 nil（队列监控降级）。
func asynqRedisOpt(cfg *config.Config, rdb *redis.Client) asynq.RedisConnOpt {
	if rdb == nil || cfg == nil || cfg.Redis.Addr == "" {
		return nil
	}
	return asynq.RedisClientOpt{
		Addr: cfg.Redis.Addr, Password: cfg.Redis.Password, DB: cfg.Redis.DB,
	}
}

// opsSettingReader 把设置门面接进运维服务；未装配设置时返回 nil，
// 运维服务据此退回默认阈值与默认采样开关。
func opsSettingReader(deps *api.Deps) ops.SettingReader {
	if deps == nil || deps.Setting == nil {
		return nil
	}
	return deps.Setting.Get
}

// nodeRoleFor 标明当前进程在节点列表中的角色。
func nodeRoleFor(cmd string, cfg *config.Config) string {
	if cmd == "worker" {
		return "worker"
	}
	return "serve"
}

// sqlDBOfGorm 取出 GORM 的底层连接池；失败返回 nil。
func sqlDBOfGorm(db *gorm.DB) *sql.DB {
	if db == nil {
		return nil
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil
	}
	return sqlDB
}

// installed 判断 installs 表是否已有记录。库不可用时视为未安装。
func installed(ctx context.Context, db *gorm.DB) bool {
	if db == nil {
		return false
	}
	var count int64
	if err := db.WithContext(ctx).Raw("SELECT COUNT(*) FROM installs").Scan(&count).Error; err != nil {
		return false
	}
	return count > 0
}

// buildAPIDeps 组装 API 层依赖。数据库不可用时返回 nil，路由组整体不挂载。
func buildAPIDeps(cfg *config.Config, log *slog.Logger, db *gorm.DB, rdb *redis.Client,
	ledgerSvc *ledger.Service, walletSvc *wallet.Service, loc *time.Location) *api.Deps {
	if db == nil {
		return nil
	}
	tm, err := auth.NewTokenManager(cfg.SecretKey)
	if err != nil {
		log.Warn("JWT 密钥不可用，后台 API 不可用", "err", err)
		return nil
	}
	ctx := context.Background()

	// 模块注册表先于设置门面构造：模块自带设置域要并入 schema。
	modules := module.New()
	for _, m := range []contract.Module{
		forum.NewModule(),
		novel.NewModule(),
	} {
		if err := modules.Add(m); err != nil {
			log.Error("注册模块失败", "err", err)
			return nil
		}
	}
	if err := modules.LoadEnabled(ctx, db); err != nil {
		log.Warn("读取模块启用状态失败，按默认值处理", "err", err)
	}

	reg := schema.NewRegistry(modules.SettingsDomains()...)
	facade := setting.NewFacade(db, rdb, reg, log)

	// 存储配置可在后台「全局&功能 → 对象存储」修改。环境变量只提供默认值，
	// 设置表里填过的字段以设置为准；保存后由 apiDeps.ReloadStorage 重建驱动。
	storageCfg := func() storage.PrivateConfig {
		return storageConfigFrom(ctx, cfg, facade)
	}

	// 核心能力：事件总线、站内信（含 SMTP 邮件）、等级勋章。
	// 设置从 settings 表读取，后台改配置后立即生效。
	bus := event.New(log)
	mailerSvc := mailer.New(log, func(c context.Context) mailer.Settings {
		g := func(key string, fallback any) any {
			return facade.Get(c, "global", "email", key, fallback)
		}
		return mailer.Settings{
			Enabled:    toBool(g("enabled", false), false),
			Host:       toString(g("host", "")),
			Port:       toInt(g("port", int64(465)), 465),
			Username:   toString(g("username", "")),
			Password:   toString(g("password", "")),
			From:       toString(g("from", "")),
			FromName:   toString(g("from_name", "OraBit")),
			Encryption: toString(g("encryption", "ssl")),
		}
	})
	// 短信服务：与邮件同一套装配方式，设置按请求现读。
	// 未配置服务商时 dev 环境把验证码写日志，生产环境入口不出现。
	smsSvc := sms.New(log, cfg.IsDev(), func(c context.Context) sms.Settings {
		g := func(key string, fallback any) any {
			return facade.Get(c, "users", "sms", key, fallback)
		}
		return sms.Settings{
			Provider:     toString(g("provider", "none")),
			SignName:     toString(g("sign_name", "")),
			TemplateCode: toString(g("template_code", "")),
			AppID:        toString(g("app_id", "")),
			Region:       toString(g("region", "ap-guangzhou")),
			AccessKey:    toString(g("access_key", "")),
			AccessSecret: toString(g("access_secret", "")),
		}
	})
	// 搜索配置与存储同一套优先级：环境变量给默认值，后台设置覆盖。
	// 这样「实例地址放在 compose 里、开关留给运营」和「全部在后台填」都成立。
	searchSvc := search.New(log, func(c context.Context) search.Settings {
		return searchSettingsFrom(c, cfg, facade)
	})
	// 索引在后台启动时异步建立，未配置时是 no-op（查询回落 PostgreSQL）。
	go func() {
		if err := searchSvc.EnsureIndexes(context.Background()); err != nil {
			log.Warn("MeiliSearch 索引初始化失败（搜索回落数据库）", "err", err)
		}
	}()

	notifySvc := notify.New(notify.Options{
		DB: db, Mail: mailerSvc,
		SiteName: cfg.SiteName, SiteURL: cfg.SiteURL,
		SettingsFn: func(c context.Context) notify.Settings {
			g := func(section, key string, fallback any) any {
				return facade.Get(c, "users", section, key, fallback)
			}
			return notify.Settings{
				InboxEnabled: toBool(g("notifications", "inbox_enabled", true), true),
				EmailEnabled: toBool(g("notifications", "email_enabled", false), false),
			}
		},
	})
	levelSvc := level.NewService(level.Options{
		DB: db, Ledger: ledgerSvc, Notify: notifySvc, Log: log, Loc: loc,
		SettingsFn: func(c context.Context) level.Settings {
			enabled := facade.Get(c, "users", "level", "enabled", true)
			maxLevel := toInt(facade.Get(c, "users", "level", "max_level", int64(level.DefaultMaxLevel)), level.DefaultMaxLevel)
			thresholds := level.ParseThresholds(
				toString(facade.Get(c, "users", "level", "thresholds", "")), maxLevel)
			st := level.DefaultSettings()
			st.Enabled = toBool(enabled, true)
			st.MaxLevel = maxLevel
			st.Thresholds = thresholds
			st.DailyExpCap = toInt64(facade.Get(c, "users", "level", "daily_exp_cap", int64(level.DefaultDailyExpCap)))
			st.DailyPointsCap = toInt64(facade.Get(c, "users", "level", "daily_points_cap", int64(level.DefaultDailyPointCap)))
			st.AutoUpgrade = toBool(facade.Get(c, "users", "level", "auto_upgrade", true), true)
			return st
		},
	})

	// 协议文本随二进制发布。清单与正文不一致时加载失败：记 Error 但继续启动，
	// /user/legal 返回 503——协议不可用不该让整个站点起不来。
	legalBundle, legalErr := legal.Load()
	if legalErr != nil {
		log.Error("协议文本加载失败，/user/legal 将返回 503", "err", legalErr)
	}

	d := &api.Deps{
		Config: cfg, Log: log, DB: db, Redis: rdb, Ledger: ledgerSvc, Wallet: walletSvc, Loc: loc,
		Schema: reg, Setting: facade, Users: user.NewService(db, nil), Tokens: tm,
		Modules: modules, Events: bus, Notifications: notifySvc, Mail: mailerSvc, SMS: smsSvc,
		Levels: levelSvc, Search: searchSvc,
		Pages: page.NewService(db), Legal: legalBundle,
	}
	// 先装配订单/网关/会员/变现（模块履约器依赖订单服务）。
	d.Wire(loc)

	// 听书合成：OpenAI 兼容接口。配置在后台「全局&功能 → 听书合成」，
	// 保存后由 apiDeps.TTSResolver 重建驱动；未启用时 Current 为 nil，
	// 小说模块据此把听书链路整体关闭（生成接口返回 503）。
	ttsResolver := tts.NewResolver(func() tts.Config {
		return ttsConfigFrom(ctx, facade)
	})
	if err := ttsResolver.Reload(); err != nil {
		log.Warn("听书驱动初始化失败，听书功能关闭", "err", err)
	}
	d.TTSResolver = ttsResolver

	// 再装配启用模块，并把它们声明的服务句柄接回 API 层。
	//
	// 业务服务统一放进 contract.Container 的字符串定位器：contract 包不 import
	// 任何业务包（零业务依赖红线），模块用 internal/module 的类型化取值器读取。
	// 存储驱动由 Resolver 持有：后台改完「对象存储」设置后重建，
	// 各处每次都取当前实例，因此不需要重启进程。
	resolver := storage.NewResolver(storageCfg)
	resolver.SetBuilders(
		func(c storage.PrivateConfig) (storage.Driver, error) {
			return storage.OpenPrivate(context.Background(), c)
		},
		func(c storage.PrivateConfig) (storage.Driver, string, error) {
			return storage.OpenPublic(context.Background(), c)
		},
	)
	private, _ := privateDriver(storageCfg(), log)
	drv, prefix, _ := publicDriver(storageCfg(), log)
	resolver.Seed(private, drv, prefix)
	d.StorageResolver = resolver
	d.Storage = private

	// 通行密钥与第三方登录共用同一份挑战缓存：两者都只在几秒到几分钟内
	// 有效，且都只取一次。Redis 不可用时退化为进程内存。
	challengeStore := api.NewRedisChallengeStore(rdb)
	// OAuth 同意凭证复用同一份存储：它同样是一次性、短期、只取一次。
	d.OAuthTokens = challengeStore
	// RPID 与 Origin 按请求现取：后台「通行密钥」设置改完立即生效，
	// 不需要重启进程。未配置时按请求的 Origin 推导，本地开发零配置可用。
	d.Passkey = api.NewPasskeyService(db, challengeStore,
		func(ctx context.Context) api.PasskeyConfig {
			g := func(key string, fallback any) any {
				return facade.Get(ctx, "users", "passkey", key, fallback)
			}
			return api.PasskeyConfig{
				Enabled:              toBool(g("enabled", false), false),
				RPDisplayName:        toString(g("rp_display_name", "")),
				RPID:                 toString(g("rp_id", "")),
				Origins:              toString(g("origins", "")),
				AllowInsecureOrigin:  toBool(g("allow_insecure_origin", false), false),
				UserVerification:     toString(g("user_verification", "preferred")),
				AttachmentPreference: toString(g("attachment_preference", "")),
			}
		},
		func(ctx context.Context) string {
			if v := strings.TrimSpace(cfg.FrontendURL); v != "" {
				return strings.TrimRight(v, "/")
			}
			return strings.TrimRight(cfg.SiteURL, "/")
		},
		func(ctx context.Context) string { return cfg.SiteName },
	)
	// 第三方登录的回调必须打在 API 自己的对外地址上。为空时授权请求会
	// 缺少 redirect_uri，用户在第三方授权页看到的是「redirect_uri 不匹配」，
	// 而后台看不出任何异常——因此在启用任何平台前先提示。
	oauthBase := strings.TrimRight(cfg.APIURL, "/")
	if oauthBase == "" {
		log.Warn("ORANOVEL_API_URL 未设置：第三方登录回调地址将为空，授权会被平台拒绝",
			"hint", "设为本站 API 的对外地址，例如 https://api.example.com")
	}
	d.OAuth = api.NewOAuthService(challengeStore, func(ctx context.Context) api.OAuthProviders {
		g := func(key string, fallback any) any {
			return facade.Get(ctx, "users", "oauth", key, fallback)
		}
		return api.OAuthProviders{
			GitHub: &api.OAuthProvider{
				Enabled:      toBool(g("github_enabled", false), false),
				ClientID:     toString(g("github_client_id", "")),
				ClientSecret: toString(g("github_client_secret", "")),
			},
			Gitee: &api.OAuthProvider{
				Enabled:      toBool(g("gitee_enabled", false), false),
				ClientID:     toString(g("gitee_client_id", "")),
				ClientSecret: toString(g("gitee_client_secret", "")),
			},
			Google: &api.OAuthProvider{
				Enabled:      toBool(g("google_enabled", false), false),
				ClientID:     toString(g("google_client_id", "")),
				ClientSecret: toString(g("google_client_secret", "")),
			},
			QQ: &api.OAuthProvider{
				Enabled:      toBool(g("qq_enabled", false), false),
				ClientID:     toString(g("qq_app_id", "")),
				ClientSecret: toString(g("qq_app_key", "")),
			},
			// 只认 API 自己的对外地址；为空时回调地址留空，
			// 由 oauth2 客户端按请求推断（本地开发即 localhost:8080）。
			RedirectBase: cfg.APIURL,
		}
	})

	drivers := extension.NewDriverRegistry()
	if private != nil {
		drivers.Replace(extension.DriverStorage, private.Name(), extension.NewStorageAdapter(private.Name(), private))
	}

	mctx := &contract.Container{
		Config: cfg, Log: log, DB: db, Redis: rdb, Loc: loc,
	}
	mctx.Set(contract.ServiceLedger, ledgerSvc)
	mctx.Set(contract.ServiceOrders, d.Orders)
	mctx.Set(contract.ServiceGateways, d.Gateways)
	mctx.Set(contract.ServiceUsers, d.Users)
	mctx.Set(contract.ServiceSetting, facade)
	mctx.Set(contract.ServiceEvents, bus)
	mctx.Set(contract.ServiceNotify, notifySvc)
	mctx.Set(contract.ServiceLevels, levelSvc)
	mctx.Set(contract.ServiceReports, d.Reports)
	mctx.Set(contract.ServiceSearch, searchSvc)
	mctx.Set(contract.ServiceIdentity, d.Identity)
	mctx.Set(contract.ServicePrivateStore, private)
	mctx.Set(contract.ServiceDrivers, drivers)

	// 互动服务是核心能力（不属任何模块）：它在 RegisterAll 之前装配，
	// 这样小说与书友圈模块在 Register 阶段即可通过容器取到。
	// 历史足迹写缓冲依赖 bus（追更红点）、Redis（缓冲）与 DB（落库）。
	engSvc := engagement.NewService(engagement.Options{
		DB: db, Redis: rdb, Events: bus, Log: log, Loc: loc,
	})
	mctx.Set(contract.ServiceEngagement, engSvc)
	d.Engagement = engSvc

	// 购买与付费墙同样是核心能力：小说阅读器需要
	// 与 HTTP 层**同一个** resolver 实例，否则模块侧的 L1 限免会静默失效。
	// d.Wire 在这一行之前执行，因此这两个句柄此时已就绪。
	mctx.Set(contract.ServicePurchase, d.Purchases)
	mctx.Set(contract.ServicePaywall, d.Resolver)

	if err := modules.RegisterAll(mctx); err != nil {
		log.Error("装配模块失败", "err", err)
		return nil
	}
	d.ModuleCtx = mctx
	d.ExtDrivers = drivers
	if v, ok := mctx.Get(forum.ServiceKey); ok {
		if svc, ok := v.(*forum.Service); ok {
			d.Forum = svc
		}
	}
	if v, ok := mctx.Get(novel.ServiceKey); ok {
		if svc, ok := v.(*novel.Service); ok {
			d.Novel = svc
		}
	}
	if v, ok := mctx.Get(novel.TaxonomyKey); ok {
		if svc, ok := v.(*novel.Taxonomy); ok {
			d.NovelTaxonomy = svc
		}
	}
	// 小说模块已装配（含 TTS/存储句柄）。让它的存储取用走解析器，
	// 这样后台改存储配置后音频读写也跟着切到新驱动。
	if d.Novel != nil && d.StorageResolver != nil {
		resolver := d.StorageResolver
		d.Novel.SetStorageFn(func() contract.StorageDriver {
			drv := resolver.Private()
			if drv == nil {
				return nil
			}
			return extension.NewStorageAdapter(drv.Name(), drv)
		})
	}
	// 听书驱动同理：后台保存「听书合成」后不必重启。
	if d.Novel != nil && d.TTSResolver != nil {
		resolver := d.TTSResolver
		d.Novel.SetTTSFn(func() contract.TTSDriver { return resolver.Current() })
	}
	// ---------------- 阶段 8：赛马推荐与三级审核 ----------------

	// 推荐引擎：订阅章节发布事件自动入池，并向区块注册表提供推荐书单。
	recommendSvc := recommend.NewService(recommend.Options{
		DB: db, Redis: rdb, Events: bus, Log: log, Loc: loc,
	})
	// 事件总线在 NewService 里订阅，但 mctx 里也放一份供模块取用。
	mctx.Set(contract.ServiceRecommend, recommendSvc)
	d.Recommend = recommendSvc

	// L1 词库自动机：启动期建一次；之后由 Asynq 每分钟探变化 + 后台写词时即时重建。
	acStore := moderation.NewAutomatonStore()
	wordSource := moderation.LoadWords(db)
	if rebuilt, err := acStore.Reload(ctx, wordSource); err != nil {
		log.Warn("加载敏感词库失败，L1 审核暂时放行（将等待下一次热加载）", "err", err)
	} else if rebuilt {
		log.Info("敏感词自动机已构建", "words", acStore.Current().WordCount())
	}

	// Asynq 投递器：Redis 未配置时为 nil，审核任务停在人工队列。
	var asynqClient *asynq.Client
	if rdb != nil && cfg.Redis.Addr != "" {
		asynqClient = asynq.NewClient(asynq.RedisClientOpt{
			Addr: cfg.Redis.Addr, Password: cfg.Redis.Password, DB: cfg.Redis.DB,
		})
	}
	enqueuer := jobs.NewEnqueuer(asynqClient)

	auditSvc := moderation.NewAuditService(moderation.AuditOptions{
		DB: db, AC: acStore,
		Reputation: moderation.NewReputation(db),
		// novel 服务实现 contract.ChapterPromoter（见 novel.PromotePendingInTx）。
		Promoter: promoterOf(d.Novel),
		Enqueuer: enqueuer,
		Log:      log,
	})
	mctx.Set(contract.ServiceModerationAudit, auditSvc)
	d.ModerationAudit = auditSvc

	// ---------------- 阶段 9：活动增长引擎与多维排行榜 ----------------

	// 排行榜先建：活动引擎的追读上报依赖它，购买侧的实时埋点也依赖它。
	leaderboardSvc := leaderboard.NewService(leaderboard.Options{
		DB: db, Redis: rdb, Events: bus, Log: log, Loc: loc,
	})
	engSvc.SetLeaderboard(leaderboardSvc)
	mctx.Set(contract.ServiceLeaderboard, leaderboardSvc)
	d.Leaderboard = leaderboardSvc

	// 活动机制注册表：新增一种玩法只需在此注册，引擎内核无需改动。
	campaignReg := campaign.NewRegistry()
	campaignReg.Register(task.New())
	campaignReg.Register(checkin.New())
	campaignReg.Register(contest.New())
	campaignReg.Register(flashfree.New())

	campaignSvc := campaign.NewService(campaign.Options{
		DB: db, Redis: rdb, Ledger: d.Ledger, Flash: d.Flash,
		// typed-nil 保护：模块停用 d.Novel 为 nil，直接赋给接口会得到非 nil
		// 的接口值，调用时 panic。
		Reads:   readsOf(d.Novel),
		Readers: leaderboardSvc,
		Quota:   recommendSvc,
		Events:  bus, Log: log, Loc: loc,
		Registry: campaignReg,
	})
	mctx.Set(contract.ServiceCampaign, campaignSvc)
	d.Campaign = campaignSvc

	// 订阅阅读心跳：novel 心跳发布 reading.heartbeat，活动引擎累计有效阅读秒数。
	campaignSvc.SubscribeEvents(bus)

	// 购买成功后实时更新畅销榜与粉丝应援榜。
	if d.Purchases != nil {
		d.Purchases.SetBoardRecorder(leaderboardSvc)
	}

	publisher := event.ActionPublisher{Bus: bus}
	if d.Purchases != nil {
		d.Purchases.SetActionPublisher(publisher)
	}
	engSvc.SetActionPublisher(publisher)
	campaignSvc.SetActionPublisher(publisher)
	if d.Novel != nil {
		d.Novel.SetActionPublisher(publisher)
	}

	return d
}

// readsOf 把小说服务适配成 campaign.ReadRecorder；服务未装配时返回 nil
// （活动心跳会跳过权威阅读表的写入，但不影响阅读时长统计）。
func readsOf(svc *novel.Service) campaign.ReadRecorder {
	if svc == nil {
		return nil
	}
	return svc
}

// promoterOf 把小说服务适配成 contract.ChapterPromoter；服务未装配时返回 nil
// （审核服务据此把 safe 结论转人工，绝不自动放行）。
func promoterOf(svc *novel.Service) contract.ChapterPromoter {
	if svc == nil {
		return nil
	}
	return svc
}

// privateDriver 构造私有存储驱动（下载模块与服务交易模块共用）。
// 失败时返回 nil，相关能力降级为不可用，不影响进程启动。
func privateDriver(c storage.PrivateConfig, log *slog.Logger) (storage.Driver, error) {
	drv, err := storage.OpenPrivate(context.Background(), c)
	if err != nil {
		log.Warn("私有存储初始化失败，受控下载与服务文件将不可用", "err", err)
		return nil, err
	}
	return drv, nil
}

// publicDriver 构造公开存储驱动与访问前缀（作品封面等直链图片）。
// 失败时返回 nil，封面上传降级为不可用，不影响进程启动。
func publicDriver(c storage.PrivateConfig, log *slog.Logger) (storage.Driver, string, error) {
	drv, prefix, err := storage.OpenPublic(context.Background(), c)
	if err != nil {
		log.Warn("公开存储初始化失败，封面将不可用", "err", err)
		return nil, "", err
	}
	if drv == nil {
		log.Warn("公开存储未配置，封面将不可用")
	}
	return drv, prefix, nil
}

// storageConfigFrom 合并环境变量与后台设置，得到当前存储配置。
//
// 规则：设置表里非空的字段覆盖环境变量；登记表为空（未安装/未保存）时完全
// 使用环境变量。驱动名只认 local / s3，其余一律按 local 处理。
// searchSettingsFrom 合并环境变量默认值与后台设置。
//
// 空串表示「没填」，不覆盖已有值：后台保存时空字段就是空字符串，
// 若按空串覆盖，环境变量里配好的地址会被一次误保存清掉。
func searchSettingsFrom(ctx context.Context, cfg *config.Config, facade *setting.Facade) search.Settings {
	out := search.Settings{IndexPrefix: "oranovel"}
	if cfg != nil {
		out = search.Settings{
			Enabled:     cfg.Search.Enabled,
			Host:        strings.TrimSpace(cfg.Search.Host),
			APIKey:      cfg.Search.APIKey,
			IndexPrefix: strings.TrimSpace(cfg.Search.IndexPrefix),
		}
	}
	if facade == nil {
		if out.IndexPrefix == "" {
			out.IndexPrefix = "oranovel"
		}
		return out
	}
	// Stored 而不是 Get：Get 会补上 schema 默认值（meili_enabled=false），
	// 那会把环境变量里配好的实例反过来关掉。
	stored := func(key string) (any, bool) {
		return facade.Stored(ctx, "global", "search", key)
	}
	if v, ok := stored("meili_enabled"); ok {
		out.Enabled = toBool(v, out.Enabled)
	}
	if v, ok := stored("meili_host"); ok {
		if h := strings.TrimSpace(toString(v)); h != "" {
			out.Host = h
		}
	}
	if v, ok := stored("meili_api_key"); ok {
		if k := toString(v); k != "" {
			out.APIKey = k
		}
	}
	if v, ok := stored("meili_index_prefix"); ok {
		if p := strings.TrimSpace(toString(v)); p != "" {
			out.IndexPrefix = p
		}
	}
	if out.IndexPrefix == "" {
		out.IndexPrefix = "oranovel"
	}
	return out
}

func storageConfigFrom(ctx context.Context, cfg *config.Config, facade *setting.Facade) storage.PrivateConfig {
	out := storage.PrivateConfig{}
	if cfg != nil {
		out = storage.PrivateConfig{
			Driver:           cfg.Storage.Driver,
			PrivateRoot:      cfg.Storage.PrivateRoot,
			PublicRoot:       cfg.Storage.LocalRoot,
			S3Endpoint:       cfg.Storage.S3Endpoint,
			S3Bucket:         cfg.Storage.S3Bucket,
			S3PublicBucket:   cfg.Storage.S3PublicBucket,
			S3Region:         cfg.Storage.S3Region,
			S3AccessKey:      cfg.Storage.S3AccessKey,
			S3SecretKey:      cfg.Storage.S3SecretKey,
			S3ForcePathStyle: cfg.Storage.S3ForcePathStyle,
		}
	}
	if cfg != nil && cfg.Storage.PublicBaseURL != "" {
		out.PublicBaseURL = cfg.Storage.PublicBaseURL
	}
	if facade == nil {
		return out
	}
	get := func(key string) any {
		return facade.Get(ctx, "global", "storage", key, nil)
	}
	text := func(key string) string { return strings.TrimSpace(toString(get(key))) }
	if v := text("driver"); v == "s3" || v == "local" {
		out.Driver = v
	}
	if v := text("endpoint"); v != "" {
		out.S3Endpoint = v
	}
	if v := text("bucket"); v != "" {
		out.S3Bucket = v
	}
	if v := text("public_bucket"); v != "" {
		out.S3PublicBucket = v
	}
	if v := text("region"); v != "" {
		out.S3Region = v
	}
	if v := text("access_key"); v != "" {
		out.S3AccessKey = v
	}
	if v := text("secret_key"); v != "" {
		out.S3SecretKey = v
	}
	if v, ok := get("force_path_style").(bool); ok {
		out.S3ForcePathStyle = v
	}
	if v := text("public_base_url"); v != "" {
		out.PublicBaseURL = v
	}
	return out
}

// ttsConfigFrom 读取后台「全局&功能 → 听书合成」的配置。
//
// 与存储不同，听书没有环境变量兜底：没有 API Key 时任何默认地址都发不出请求，
// 与其猜一个，不如把开关交给运营在后台明确打开。
func ttsConfigFrom(ctx context.Context, facade *setting.Facade) tts.Config {
	if facade == nil {
		return tts.Config{}
	}
	return tts.ConfigFromValues(func(key string) any {
		return facade.Get(ctx, "global", "tts", key, nil)
	})
}

func toInt(v any, fallback int) int {
	switch n := v.(type) {
	case int64:
		return int(n)
	case int:
		return n
	case float64:
		return int(n)
	}
	return fallback
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func toBool(v any, fallback bool) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return fallback
}

func mustRedis(cfg *config.Config, log *slog.Logger) *redis.Client {
	c, err := cache.Open(cfg.Redis.Addr, cfg.Redis.Password, cfg.Redis.DB)
	if err != nil {
		log.Warn("Redis 暂不可用，限流与缓存降级", "err", err)
		return nil
	}
	return c
}

// connectionWait 返回启动时等待数据库就绪的时长；0 表示只尝试一次。
//
// 只有 serve/worker 值得等：Docker Desktop 重启后会把上次运行的容器一起拉起，
// postgres 与应用几乎同时启动，compose 的 depends_on 健康检查在恢复容器时
// 不生效。运维命令（migrate/upgrade/seed/check）是用户主动执行、
// 期望立刻得到结果的，不应该卡几十秒。
func connectionWait(cmd string, cfg *config.Config) time.Duration {
	switch cmd {
	case "serve", "worker":
		return cfg.DB.ConnectTimeout
	}
	return 0
}

func loadLocation(name string) (*time.Location, error) {
	return time.LoadLocation(name)
}

// firstNonEmptyString 返回第一个非空字符串。
func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
