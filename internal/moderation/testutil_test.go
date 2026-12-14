package moderation

import (
	"io"
	"log/slog"
)

// discardLogger 返回丢弃输出的日志器，供单测构造服务使用。
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
