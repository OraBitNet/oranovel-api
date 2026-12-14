// Package cache 提供 Redis 连接与常用缓存操作。
package cache

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Open 建立 Redis 连接并验证可用性。
func Open(addr, password string, db int) (*redis.Client, error) {
	if addr == "" {
		return nil, fmt.Errorf("Redis 地址为空")
	}
	client := redis.NewClient(&redis.Options{Addr: addr, Password: password, DB: db})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("Redis 不可用: %w", err)
	}
	return client, nil
}

// GetString 读取字符串，未命中返回 ("", false)。
func GetString(ctx context.Context, c *redis.Client, key string) (string, bool) {
	if c == nil {
		return "", false
	}
	v, err := c.Get(ctx, key).Result()
	if err != nil {
		return "", false
	}
	return v, true
}

// SetString 写入带过期的字符串。
func SetString(ctx context.Context, c *redis.Client, key, value string, ttl time.Duration) {
	if c == nil {
		return
	}
	_ = c.Set(ctx, key, value, ttl).Err()
}

// Del 删除若干 key。
func Del(ctx context.Context, c *redis.Client, keys ...string) {
	if c == nil || len(keys) == 0 {
		return
	}
	_ = c.Del(ctx, keys...).Err()
}
