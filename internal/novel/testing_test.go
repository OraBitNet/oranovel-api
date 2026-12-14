package novel

import (
	"io"
	"log/slog"
)

// testLogger 返回丢弃输出的日志器，供单元测试构造 Service 使用。
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
