package admin

import (
	"testing"

	"github.com/gin-gonic/gin"
)

// TestRegisterAdminRoutesNoConflict 保证后台路由表可以无冲突装配。
//
// gin 在注册阶段检测静态段/参数段冲突并 panic；后台新增漫画/短剧两批路由后
// 必须有守护测试，避免把冲突留到线上启动时才暴露。
func TestRegisterAdminRoutesNoConflict(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	defer func() {
		if e := recover(); e != nil {
			t.Fatalf("注册后台路由时 panic：%v", e)
		}
	}()
	Register(r.Group(""), Deps{})
}
