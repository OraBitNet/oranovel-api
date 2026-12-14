package api

import (
	"fmt"
	"net/http"
	"runtime/pprof"

	"github.com/gin-gonic/gin"
)

// servePprofProfile 输出标准 pprof 二进制 profile。
//
// 直接使用 runtime/pprof 而不是 net/http/pprof 的注册端点：
// 后者会把 profile 挂到全局 DefaultServeMux，无法做权限控制。
func servePprofProfile(c *gin.Context, name string, seconds int) {
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Cache-Control", "no-store")

	switch name {
	case "trace":
		// trace 不是 pprof.Profile，用 runtime/trace 采集更合适；为保持依赖面最小，
		// 这里返回提示而不是伪造数据。
		c.String(http.StatusNotImplemented, "trace 需要单独的 runtime/trace 实现，本次未启用")
		return
	}

	profile := pprof.Lookup(name)
	if profile == nil {
		c.String(http.StatusNotFound, "profile 不存在")
		return
	}

	var err error
	if name == "goroutine" || name == "threadcreate" || name == "heap" || name == "allocs" {
		err = profile.WriteTo(c.Writer, 0)
	} else {
		// block/mutex 需要采样窗口。
		err = profile.WriteTo(c.Writer, seconds)
	}
	if err != nil {
		c.Header("Content-Type", "text/plain; charset=utf-8")
		c.String(http.StatusInternalServerError, fmt.Sprintf("生成 profile 失败: %v", err))
	}
}
