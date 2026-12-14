package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// cleanupPrefixes 是允许清理的 Redis 键前缀。
//
// 白名单式设计：任何不在列表里的前缀一律拒绝。这里只包含「可由业务自行重建」
// 的缓存（榜单、推荐、互动历史缓冲、限时免费），绝不包含会话、限流、
// asynq 队列、设置版本号等有状态或无状态但关键的数据。
var cleanupPrefixes = []string{
	"lb:",                  // 排行榜缓存（可重算）
	"rec:",                 // 推荐计数/画像缓冲（到期落库）
	"engagement:history:",  // 历史足迹写缓冲（由 worker 落库）
	"campaign:flash_free:", // L1 限时免费缓存（worker 周期刷新）
}

// forbiddenPrefixes 是明确禁止清理的前缀（用于给出更友好的错误信息）。
//
// 即使有人在 cleanupPrefixes 里误加了宽泛前缀，这里的检查也会兜住关键数据。
var forbiddenPrefixes = []string{
	"asynq:",
	"rl:",
	"ops:",
	"oranovel:setting:",
	"oranovel_session",
	"oranovel_admin_refresh",
}

// CachePreview 是缓存清理的预览结果。
type CachePreview struct {
	Prefixes []PrefixCount `json:"prefixes"`
	Total    int           `json:"total"`
}

// PrefixCount 是单个前缀的键数量。
type PrefixCount struct {
	Prefix string `json:"prefix"`
	Keys   int    `json:"keys"`
}

// CacheCleaner 按白名单前缀清理 Redis 缓存。
type CacheCleaner struct {
	rdb *redis.Client
}

// NewCacheCleaner 构造缓存清理器。
func NewCacheCleaner(rdb *redis.Client) *CacheCleaner { return &CacheCleaner{rdb: rdb} }

// AllowedPrefixes 返回白名单（只读副本）。
func AllowedPrefixes() []string {
	out := make([]string, len(cleanupPrefixes))
	copy(out, cleanupPrefixes)
	return out
}

// Preview 统计各前缀的键数量。Redis 不可用时返回 available=false 的结果。
func (c *CacheCleaner) Preview(ctx context.Context, prefixes []string) (CachePreview, error) {
	out := CachePreview{Prefixes: []PrefixCount{}}
	if c == nil || c.rdb == nil {
		return out, errors.New("Redis 未配置")
	}
	selected, err := c.validate(prefixes)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, p := range selected {
		n, err := c.countPrefix(ctx, p)
		if err != nil {
			return out, err
		}
		out.Prefixes = append(out.Prefixes, PrefixCount{Prefix: p, Keys: n})
		out.Total += n
	}
	return out, nil
}

// Clean 删除白名单前缀下的键，返回每个前缀删除数量。
//
// 使用 SCAN + 分批 DEL（每批 200）：绝不用 KEYS，也不做跨分片的大 DEL，
// 避免在 Redis 上产生秒级阻塞。
func (c *CacheCleaner) Clean(ctx context.Context, prefixes []string) (CachePreview, error) {
	out := CachePreview{Prefixes: []PrefixCount{}}
	if c == nil || c.rdb == nil {
		return out, errors.New("Redis 未配置")
	}
	selected, err := c.validate(prefixes)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, p := range selected {
		deleted, err := c.deletePrefix(ctx, p)
		if err != nil {
			return out, err
		}
		out.Prefixes = append(out.Prefixes, PrefixCount{Prefix: p, Keys: deleted})
		out.Total += deleted
	}
	return out, nil
}

// validate 校验请求的前缀必须是白名单的子集，且不命中禁止前缀。
func (c *CacheCleaner) validate(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return append([]string{}, cleanupPrefixes...), nil
	}
	allowed := map[string]bool{}
	for _, p := range cleanupPrefixes {
		allowed[p] = true
	}
	out := make([]string, 0, len(requested))
	seen := map[string]bool{}
	for _, p := range requested {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		for _, bad := range forbiddenPrefixes {
			if strings.HasPrefix(p, bad) {
				return nil, fmt.Errorf("前缀 %q 禁止清理（命中保护名单 %q）", p, bad)
			}
		}
		if !allowed[p] {
			return nil, fmt.Errorf("前缀 %q 不在可清理白名单内", p)
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, errors.New("没有有效的清理前缀")
	}
	return out, nil
}

func (c *CacheCleaner) countPrefix(ctx context.Context, prefix string) (int, error) {
	var cursor uint64
	n := 0
	for {
		keys, next, err := c.rdb.Scan(ctx, cursor, prefix+"*", 500).Result()
		if err != nil {
			return n, err
		}
		n += len(keys)
		cursor = next
		if cursor == 0 {
			return n, nil
		}
	}
}

func (c *CacheCleaner) deletePrefix(ctx context.Context, prefix string) (int, error) {
	var cursor uint64
	deleted := 0
	for {
		keys, next, err := c.rdb.Scan(ctx, cursor, prefix+"*", 200).Result()
		if err != nil {
			return deleted, err
		}
		if len(keys) > 0 {
			n, err := c.rdb.Del(ctx, keys...).Result()
			if err != nil {
				return deleted, err
			}
			deleted += int(n)
		}
		cursor = next
		if cursor == 0 {
			return deleted, nil
		}
	}
}
