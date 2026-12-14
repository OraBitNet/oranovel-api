//go:build integration

package database_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/database"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// 分布式锁是「多机部署不重复跑迁移/定时任务」的唯一保证，必须真跑 PostgreSQL。
func TestTryLockExclusive(t *testing.T) {
	db := testdb.Start(t)
	ctx := context.Background()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}

	first, err := database.TryLock(ctx, sqlDB, database.LockWorker, "worker")
	if err != nil {
		t.Fatalf("第一个应该拿到锁: %v", err)
	}
	defer func() { _ = first.Release() }()

	// 同一个 sql.DB（不同连接）再抢必须失败——advisory lock 是会话级的。
	if _, err := database.TryLock(ctx, sqlDB, database.LockWorker, "worker"); !errors.Is(err, database.ErrLockBusy) {
		t.Fatalf("第二个应返回 ErrLockBusy，实际 %v", err)
	}
}

func TestLockReleasedOnRelease(t *testing.T) {
	db := testdb.Start(t)
	ctx := context.Background()
	sqlDB, _ := db.DB()

	first, err := database.TryLock(ctx, sqlDB, database.LockWorker, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}

	// 释放后应该能重新抢到。
	second, err := database.TryLock(ctx, sqlDB, database.LockWorker, "worker")
	if err != nil {
		t.Fatalf("释放后应能重新获取: %v", err)
	}
	_ = second.Release()
}

func TestDifferentLockKeysAreIndependent(t *testing.T) {
	db := testdb.Start(t)
	ctx := context.Background()
	sqlDB, _ := db.DB()

	mig, err := database.TryLock(ctx, sqlDB, database.LockMigration, "migration")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mig.Release() }()

	// 迁移锁被持有不应影响 worker 锁：两者互不阻塞，
	// 否则「另一个节点正在迁移」会让 worker 也无法启动。
	wk, err := database.TryLock(ctx, sqlDB, database.LockWorker, "worker")
	if err != nil {
		t.Fatalf("不同锁键应相互独立: %v", err)
	}
	_ = wk.Release()
}

func TestAcquireLockWaitsForHolder(t *testing.T) {
	db := testdb.Start(t)
	sqlDB, _ := db.DB()

	// 先占住锁。
	holder, err := database.TryLock(context.Background(), sqlDB, database.LockMigration, "migration")
	if err != nil {
		t.Fatal(err)
	}

	// 第二个 AcquireLock 应该阻塞；用短超时验证它确实在等而不是立即返回。
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := database.AcquireLock(ctx, sqlDB, database.LockMigration, "migration"); err == nil {
		t.Fatal("锁被持有时 AcquireLock 应随 ctx 超时返回错误")
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond {
		t.Fatalf("应立即返回却等待了 %v，说明没有真的阻塞等锁", elapsed)
	}

	// 释放后应能立刻拿到。
	_ = holder.Release()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	got, err := database.AcquireLock(ctx2, sqlDB, database.LockMigration, "migration")
	if err != nil {
		t.Fatalf("释放后应立刻获取成功: %v", err)
	}
	_ = got.Release()
}

func TestNilDBReturnsError(t *testing.T) {
	if _, err := database.TryLock(context.Background(), nil, database.LockWorker, "x"); err == nil {
		t.Fatal("nil DB 应返回错误而不是 panic")
	}
}
