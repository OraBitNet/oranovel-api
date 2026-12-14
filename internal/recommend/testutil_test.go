package recommend

import (
	"io"
	"log/slog"

	"git.orabit.net/orabit/oranovel-api/internal/event"
)

// discardLogger 返回丢弃输出的日志器，供单测构造服务使用。
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newTestBus 构造无输出的事件总线。
func newTestBus() *event.Bus { return event.New(discardLogger()) }
