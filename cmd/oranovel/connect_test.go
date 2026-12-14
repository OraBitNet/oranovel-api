package main

import (
	"testing"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/config"
)

// 启动窗口的连库行为：serve/worker 要在数据库启动期间等待，运维命令则应立刻失败。
func TestConnectionWait(t *testing.T) {
	cfg := &config.Config{DB: config.DBConfig{ConnectTimeout: 30 * time.Second}}
	cases := map[string]time.Duration{
		"serve":   30 * time.Second,
		"worker":  30 * time.Second,
		"migrate": 0,
		"backup":  0,
		"restore": 0,
		"upgrade": 0,
		"seed":    0,
		"check":   0,
	}
	for cmd, want := range cases {
		if got := connectionWait(cmd, cfg); got != want {
			t.Errorf("connectionWait(%q)=%v，期望 %v", cmd, got, want)
		}
	}

	// 显式关闭重试（0）时，serve 也只尝试一次。
	cfg.DB.ConnectTimeout = 0
	if got := connectionWait("serve", cfg); got != 0 {
		t.Errorf("ConnectTimeout=0 时 serve 等待 %v，期望 0", got)
	}
}
