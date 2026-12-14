package middleware

import (
	"context"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// RateLimit 按「维度 + 主体」做固定窗口限流。
// Redis 不可用时放行（限流不能成为可用性单点），只记一次告警由调用方处理。
func RateLimit(rdb *redis.Client, dimension string, limit int, window time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		if rdb == nil || limit <= 0 {
			c.Next()
			return
		}
		subject := c.ClientIP()
		if uid, ok := c.Get("user_id"); ok {
			if id, ok := uid.(int64); ok && id > 0 {
				subject = "u:" + strconv.FormatInt(id, 10)
			}
		}
		bucket := time.Now().Unix() / int64(window.Seconds())
		key := "rl:" + dimension + ":" + subject + ":" + strconv.FormatInt(bucket, 10)
		ctx, cancel := context.WithTimeout(c.Request.Context(), 200*time.Millisecond)
		defer cancel()
		n, err := rdb.Incr(ctx, key).Result()
		if err != nil {
			c.Next()
			return
		}
		if n == 1 {
			rdb.Expire(ctx, key, window)
		}
		if n > int64(limit) {
			httpx.Fail(c, httpx.TooMany("操作过于频繁，请稍后再试"))
			return
		}
		c.Next()
	}
}
