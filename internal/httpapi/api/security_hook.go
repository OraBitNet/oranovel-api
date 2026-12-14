package api

import (
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// deniedThrottle 限制同一 (IP, 权限键) 的拒绝记录频率。
//
// 403 是攻击者最容易刷出来的响应；如果每次都写一条 audit_logs，
// 一张表可以被单一来源在几分钟内打爆。这里只做进程内节流：
// 多副本部署时每个副本各记一条，量级仍然可接受，并且不需要额外 Redis 往返。
const deniedThrottleWindow = time.Minute

type deniedKey struct {
	ip   string
	perm string
}

type deniedThrottler struct {
	mu   sync.Mutex
	last map[deniedKey]time.Time
}

func newDeniedThrottler() *deniedThrottler {
	return &deniedThrottler{last: map[deniedKey]time.Time{}}
}

// allow 返回是否应当记录；同时顺带清理过期条目，避免 map 无限增长。
func (t *deniedThrottler) allow(ip, perm string) bool {
	now := time.Now()
	key := deniedKey{ip: ip, perm: perm}

	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.last) > 4096 {
		for k, ts := range t.last {
			if now.Sub(ts) > deniedThrottleWindow {
				delete(t.last, k)
			}
		}
	}
	if ts, ok := t.last[key]; ok && now.Sub(ts) < deniedThrottleWindow {
		return false
	}
	t.last[key] = now
	return true
}

// InstallSecurityHooks 把「权限拒绝 → security 审计」接到中间件上。
//
// 在 buildAPIDeps 装配完成后调用一次；Deps 为空时直接返回。
func InstallSecurityHooks(d *Deps) {
	if d == nil || d.DB == nil {
		return
	}
	throttler := newDeniedThrottler()
	middleware.SetDeniedHook(func(c *gin.Context, required []string) {
		perm := strings.Join(required, ",")
		if !throttler.allow(c.ClientIP(), perm) {
			return
		}
		d.auditEvent(c, AuditEvent{
			Category: AuditCategorySecurity,
			Severity: SeverityWarn,
			Action:   "auth.permission.denied",
			Result:   AuditResultFailure,
			Payload: map[string]any{
				"required": required,
				"path":     truncateString(c.Request.URL.Path, 200),
				"method":   c.Request.Method,
			},
		})
	})
}
