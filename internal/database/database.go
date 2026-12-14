// Package database 负责 PostgreSQL 连接与事务辅助。
package database

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// Config 是连接池参数。
type Config struct {
	DSN             string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	Debug           bool
	// ConnectTimeout 是启动时等待数据库就绪的总时长，0 表示只尝试一次。
	//
	// Docker Desktop 重启会把上次运行的容器一起拉起，postgres 与应用几乎同时
	// 启动，compose 的 depends_on 健康检查在恢复容器时不生效。这段时间里
	// 容器 DNS 可能还没注册 postgres（lookup: no such host），socket 也还没
	// 开始监听。Open 会在这个窗口内按 ConnectRetry 间隔反复重试；
	// 每次尝试另有 DialTimeout 兜住，避免单次拨号卡住整个窗口。
	ConnectTimeout time.Duration
	// ConnectRetry 是两次连接尝试之间的间隔，默认 2 秒。
	ConnectRetry time.Duration
	// DialTimeout 是单次连接尝试的上限，默认 5 秒。
	DialTimeout time.Duration
}

// DB 同时持有 GORM 句柄与底层 *sql.DB（goose 需要后者）。
type DB struct {
	Gorm *gorm.DB
	SQL  *sql.DB
}

// QueryObserver 接收 GORM 查询的耗时与结果，用于运维中心的慢查询/错误统计。
//
// 刻意只暴露「表名 + 耗时 + 是否失败」：SQL 文本与参数可能含敏感值，
// 绝不能进入监控数据。实现方（internal/ops）不得阻塞调用方。
type QueryObserver interface {
	ObserveQuery(table string, durationUS int64, failed bool)
}

// Open 建立连接并验证可用性。
//
// ConnectTimeout > 0 时会在该窗口内反复重试：容器编排下应用常常先于数据库
// 就绪，一次失败就退出只会让容器反复重启。窗口结束后仍失败才返回错误。
func Open(cfg Config, log *slog.Logger, observers ...QueryObserver) (*DB, error) {
	if cfg.DSN == "" {
		return nil, fmt.Errorf("数据库 DSN 为空")
	}
	const defaultRetry = 2 * time.Second
	const defaultDial = 5 * time.Second
	retry := cfg.ConnectRetry
	if retry <= 0 {
		retry = defaultRetry
	}
	dial := cfg.DialTimeout
	if dial <= 0 {
		dial = defaultDial
	}

	if cfg.ConnectTimeout <= 0 {
		return openOnce(cfg, log, observers...)
	}

	// 启动等待窗口：反复重试直到成功或超时。
	deadline := time.Now().Add(cfg.ConnectTimeout)
	waiting := false
	for attempt := 1; ; attempt++ {
		attemptCfg := cfg
		// 单次尝试只受 DialTimeout 约束，重试窗口由外层控制。
		attemptCfg.ConnectTimeout = 0
		attemptCfg.DialTimeout = dial
		db, err := openOnce(attemptCfg, log, observers...)
		if err == nil {
			if waiting {
				log.Info("数据库已就绪", "attempt", attempt)
			}
			return db, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("等待数据库 %s 后仍不可用: %w", cfg.ConnectTimeout, err)
		}
		if !waiting {
			log.Warn("数据库暂不可用，等待重试", "err", err, "window", cfg.ConnectTimeout, "retry_in", retry)
			waiting = true
		}
		sleep := retry
		if sleep > remaining {
			sleep = remaining
		}
		time.Sleep(sleep)
	}
}

// openOnce 做一次「建池 + 验证」。Open 的重试循环每次调用它。
func openOnce(cfg Config, log *slog.Logger, observers ...QueryObserver) (*DB, error) {
	gcfg := &gorm.Config{
		Logger:                                   gormlogger.Default.LogMode(gormlogger.Warn),
		DisableForeignKeyConstraintWhenMigrating: true,
		NowFunc:                                  func() time.Time { return time.Now().UTC() },
	}
	if cfg.Debug {
		gcfg.Logger = gormlogger.Default.LogMode(gormlogger.Info)
	} else if cfg.DialTimeout > 0 {
		// 等待窗口内连接会反复失败；这些探测不该刷满错误日志，
		// 真实故障由 Open 的返回值与日志负责报告。
		gcfg.Logger = gormlogger.Discard
	}
	gdb, err := gorm.Open(postgres.Open(cfg.DSN), gcfg)
	if err != nil {
		return nil, fmt.Errorf("连接数据库失败: %w", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		if inner, inErr := gdb.DB(); inErr == nil {
			_ = inner.Close()
		}
		return nil, err
	}
	if cfg.MaxOpenConns > 0 {
		sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime > 0 {
		sqlDB.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	}

	ctx := context.Background()
	if cfg.DialTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.DialTimeout)
		defer cancel()
	}
	var version string
	if err := sqlDB.QueryRowContext(ctx, "SELECT version()").Scan(&version); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("数据库不可用: %w", err)
	}
	installObservers(gdb, observers)
	log.Info("数据库已连接", "server", version)
	return &DB{Gorm: gdb, SQL: sqlDB}, nil
}

// installObservers 在 GORM 的 query/row/raw 回调前后上报耗时。
//
// 开始时间通过 tx.InstanceSet 传递（GORM 的官方扩展点），避免依赖未导出字段。
// 每次查询只做一次原子计数，开销可以忽略。
func installObservers(db *gorm.DB, observers []QueryObserver) {
	active := make([]QueryObserver, 0, len(observers))
	for _, o := range observers {
		if o != nil {
			active = append(active, o)
		}
	}
	if len(active) == 0 {
		return
	}

	const startKey = "oranovel:ops:query_start"

	begin := func(tx *gorm.DB) {
		tx.InstanceSet(startKey, time.Now())
	}
	done := func(tx *gorm.DB) {
		start, ok := tx.InstanceGet(startKey)
		if !ok {
			return
		}
		startedAt, _ := start.(time.Time)
		if startedAt.IsZero() {
			return
		}
		table := queriedTable(tx.Statement)
		dur := time.Since(startedAt).Microseconds()
		failed := tx.Error != nil
		for _, o := range active {
			o.ObserveQuery(table, dur, failed)
		}
	}

	cb := db.Callback()
	// gorm:query 覆盖 Find/First/Count 等主要读路径；Row/Raw 单列注册。
	if err := cb.Query().Before("gorm:query").Register("oranovel:ops:begin_query", begin); err == nil {
		_ = cb.Query().After("gorm:query").Register("oranovel:ops:done_query", done)
	}
	if err := cb.Row().Before("gorm:row").Register("oranovel:ops:begin_row", begin); err == nil {
		_ = cb.Row().After("gorm:row").Register("oranovel:ops:done_row", done)
	}
	if err := cb.Raw().Before("gorm:raw").Register("oranovel:ops:begin_raw", begin); err == nil {
		_ = cb.Raw().After("gorm:raw").Register("oranovel:ops:done_raw", done)
	}
}

// queriedTable 推导一条查询作用的数据表，供运维统计按表聚合。
//
// GORM 的 Raw 回调不解析 Schema（实测 v1.31.2：Statement.Schema 为空），
// 所以原生 SQL 只能从语句文本里取表名；`.Table("x")` 等显式表名优先于模型。
// 取不到时归入 unknown，例如关联预加载与纯聚合查询。
func queriedTable(stmt *gorm.Statement) string {
	if stmt == nil {
		return "unknown"
	}
	if stmt.Table != "" {
		return stmt.Table
	}
	if stmt.Schema != nil && stmt.Schema.Table != "" {
		return stmt.Schema.Table
	}
	if table := tableFromSQL(stmt.SQL.String()); table != "" {
		return table
	}
	return "unknown"
}

// tableFromSQL 从 SQL 文本里抽取操作的主表名。
//
// 只做关键字定位，不完整解析语句：这里的目标是聚合到「哪张表」，不是重放 SQL。
// 覆盖仓库里实际出现的读、写、改三种写法；DELETE 与 JOIN 的补充表不追。已经直接以子查询开头、
// 或整段都是计算表达式（SELECT now()）的语句取不到归属表，按实际用途保留为 unknown。
func tableFromSQL(sql string) string {
	if sql == "" {
		return ""
	}
	upper := strings.ToUpper(sql)
	for _, keyword := range []string{"FROM", "INSERT INTO", "UPDATE"} {
		idx := strings.Index(upper, keyword)
		if idx < 0 {
			continue
		}
		if name := leadingTableName(sql[idx+len(keyword):]); name != "" {
			return name
		}
	}
	return ""
}

// leadingTableName 读取 SQL 片段开头的表名，去掉引号、模式前缀与别名。
func leadingTableName(rest string) string {
	rest = strings.TrimLeft(rest, " \t\r\n")
	// 括号开头是子查询，无法简单归属到某张表。
	if rest == "" || rest[0] == '(' {
		return ""
	}
	// 只接受「标识符 / 引号包裹的标识符 / 模式.表」这几种开头。
	if !isIdentifierByte(rest[0]) && !isQuoteByte(rest[0]) {
		return ""
	}
	end := 0
	inQuote := byte(0)
	for end < len(rest) {
		c := rest[end]
		if inQuote == 0 {
			if isQuoteByte(c) {
				inQuote = c
			} else if !isIdentifierByte(c) && c != '.' {
				break
			}
			end++
			continue
		}
		if (inQuote == '[' && c == ']') || (inQuote != '[' && c == inQuote) {
			inQuote = 0
		}
		end++
	}
	name := strings.Trim(rest[:end], "\"`[]")
	// 模式名：public.orders → orders。
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
		name = strings.Trim(name[dot+1:], "\"`[]")
	}
	if name == "" {
		return ""
	}
	// 表名紧跟左括号只能是函数调用（FROM NOW()），列清单前会有空格（INSERT INTO t (col)）。
	if end < len(rest) && rest[end] == '(' {
		return ""
	}
	switch strings.ToUpper(name) {
	case "SELECT", "WHERE", "SET", "ON", "LATERAL", "ONLY":
		return ""
	}
	return name
}

func isIdentifierByte(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isQuoteByte(c byte) bool {
	return c == '"' || c == '`' || c == '[' || c == ']'
}

// Close 关闭连接池。
func (d *DB) Close() error {
	if d == nil || d.SQL == nil {
		return nil
	}
	return d.SQL.Close()
}

// Healthy 供 /readyz 使用。
func (d *DB) Healthy() error {
	return d.SQL.Ping()
}
