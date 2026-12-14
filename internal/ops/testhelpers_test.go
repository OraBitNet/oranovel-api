package ops

import (
	"context"
	"log/slog"
	"time"
)

// newRecord 构造测试用 slog 记录。
func newRecord(level, msg string) slog.Record {
	lv := slog.LevelInfo
	switch level {
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	case "debug":
		lv = slog.LevelDebug
	}
	return slog.NewRecord(time.Now(), lv, msg, 0)
}

// handleRecord 供测试写入 ring。
func handleRecord(r *Ring, rec slog.Record) {
	_ = r.Handle(context.Background(), rec)
}
