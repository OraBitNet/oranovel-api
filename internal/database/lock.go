package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// 多节点部署的独占工作协调。
//
// 这套机制解决三个「只该有一个节点做」的问题：
//  1. 数据库迁移：多台同时启动会抢 goose_db_version 的行锁，后到者阻塞/超时；
//  2. 定时任务：两台 worker 各跑一份 scheduler，任务会执行两遍；
//  3. 自动备份：同理。
//
// 用 PostgreSQL 的会话级 advisory lock（pg_try_advisory_lock）而不是 Redis：
// 锁的持有者与数据库是同一个故障域——节点掉线时连接断开，锁自动释放，
// 不需要额外的过期/续租逻辑，也不存在「Redis 里锁还在、持有者已经死了」的问题。
//
// 注意：advisory lock 是**会话级**的，必须独占一条连接并一直持有到进程退出。
// 连接池会把连接还回去，所以这里直接用 *sql.DB 取出专用连接（sql.Conn）。

// 锁 ID 是任意分配的常量，只要全站唯一即可。用「jio」的可读前缀拼业务名。
const (
	// LockMigration 保护迁移：任何节点都可以抢，抢到的那个执行。
	LockMigration int64 = 0x4A696F_4D_6967 // "JioMig"
	// LockWorker 保护定时任务：抢到的节点跑 worker，其余静默待命。
	LockWorker int64 = 0x4A696F_57_6B72 // "JioWkr"
)

// Lock 是一次已获得的 advisory lock。
//
// 生命周期与进程一致：Release 只用于测试或优雅退出；正常运行时进程退出
// 会让连接断开，锁由 PostgreSQL 自动释放。
type Lock struct {
	conn *sql.Conn
	name string
}

// ErrLockBusy 表示锁已被其他会话持有。
var ErrLockBusy = errors.New("database: lock is held by another session")

// TryLock 非阻塞尝试获取会话级 advisory lock。
//
// 成功返回的 *Lock 持有专用连接；失败返回 ErrLockBusy。
// 调用方必须保证返回的 Lock 在进程整个生命周期内不被 GC/归还——它持有连接。
func TryLock(ctx context.Context, db *sql.DB, key int64, name string) (*Lock, error) {
	if db == nil {
		return nil, errors.New("database: nil *sql.DB")
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("获取专用连接失败: %w", err)
	}
	var ok bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&ok); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("获取 advisory lock 失败: %w", err)
	}
	if !ok {
		_ = conn.Close()
		return nil, ErrLockBusy
	}
	return &Lock{conn: conn, name: name}, nil
}

// AcquireLock 阻塞等待获取锁，直到 ctx 取消。
//
// 用于「无论如何都要跑」的场景（例如显式调用的 jio migrate）：
// 多台机器同时执行迁移时，后到的会等待前者做完，而不是直接失败。
func AcquireLock(ctx context.Context, db *sql.DB, key int64, name string) (*Lock, error) {
	if db == nil {
		return nil, errors.New("database: nil *sql.DB")
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("获取专用连接失败: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("等待 advisory lock 失败: %w", err)
	}
	return &Lock{conn: conn, name: name}, nil
}

// Release 主动释放锁并归还连接。
//
// 生产路径通常不需要调用（进程退出即释放）；测试与优雅停机时用它。
func (l *Lock) Release() error {
	if l == nil || l.conn == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// 先解锁再关连接：关连接本身也会释放锁，但显式解锁让行为可读。
	_, _ = l.conn.ExecContext(ctx, `SELECT pg_advisory_unlock_all()`)
	err := l.conn.Close()
	l.conn = nil
	return err
}

// Name 返回锁的业务名（日志用）。
func (l *Lock) Name() string {
	if l == nil {
		return ""
	}
	return l.name
}
