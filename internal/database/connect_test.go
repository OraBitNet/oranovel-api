package database

import (
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// 启动等待窗口存在的理由：容器编排下应用常先于 PostgreSQL 就绪，
// 一次连不上就退出会让容器反复重启。这里用「能 accept 但立刻断开」的
// 监听器验证 Open 确实在窗口内反复重试，而不是只尝试一次。
func TestOpenRetriesUntilWindowExpires(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var accepts int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			atomic.AddInt32(&accepts, 1)
			_ = c.Close()
		}
	}()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	start := time.Now()
	_, err = Open(Config{
		DSN:            "postgres://jio:jio@" + ln.Addr().String() + "/jio?sslmode=disable",
		ConnectTimeout: 700 * time.Millisecond,
		ConnectRetry:   100 * time.Millisecond,
		DialTimeout:    200 * time.Millisecond,
	}, log)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("数据库不可用时 Open 应返回错误")
	}
	if elapsed < 600*time.Millisecond {
		t.Fatalf("Open 在 %v 就返回，未用满重试窗口", elapsed)
	}
	if n := atomic.LoadInt32(&accepts); n < 3 {
		t.Fatalf("窗口内只尝试了 %d 次连接，期望多次重试", n)
	}
}

// ConnectTimeout=0 表示不等待：只尝试一次就返回错误（运维命令的语义）。
func TestOpenWithoutWindowTriesOnce(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // 端口关闭，连接会被拒绝

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	start := time.Now()
	if _, err := Open(Config{
		DSN:          "postgres://jio:jio@" + addr + "/jio?sslmode=disable",
		DialTimeout:  200 * time.Millisecond,
		ConnectRetry: 5 * time.Second,
	}, log); err == nil {
		t.Fatal("端口关闭时 Open 应返回错误")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("未设置窗口时不应等待，实际耗时 %v", elapsed)
	}
}
