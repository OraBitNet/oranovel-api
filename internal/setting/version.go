package setting

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"

	"github.com/redis/go-redis/v9"
)

// 跨进程缓存失效。
//
// 问题：Facade 的缓存在进程内，多节点部署时 A 机改了设置，B/C 机不知道，
// 会一直用旧值（缓存没有 TTL）。
//
// 方案：版本号比对。每个节点在本地缓存旁记一个「版本号」，读缓存前先问
// Redis 要当前版本；不一致就丢弃本地缓存重新加载。写入时 INCR 版本号。
//
// 相比 pub/sub 的好处：节点离线期间错过的消息不会导致永久不一致——
// 它下次读缓存时会看到版本号变了。代价是每次读缓存多一次 Redis 往返
// （GET 一个整数），在后台设置读取这种低频路径上完全可以接受。
//
// Redis 不可用时的行为：跳过版本比对、直接用本地缓存。此时退化为
// 「单进程缓存 + 重启后一致」，与引入本机制之前一致，不会更差，也不会
// 因为 Redis 抖动让设置读取全部失败。

const settingVersionKey = "oranovel:setting:version"

// versionReader 抽象版本号来源，便于测试替换。
type versionReader interface {
	Current(ctx context.Context) (int64, bool)
	Bump(ctx context.Context)
}

// redisVersion 用 Redis 存版本号。
type redisVersion struct {
	rdb *redis.Client
}

// Current 读取远端版本号。第二个返回值表示「读到可信值」：
// 键不存在（从未写入过设置）也算可信，值为 0——这是全新安装的正常状态，
// 不能因为「键不存在」就让缓存永远无法变新鲜。
func (r redisVersion) Current(ctx context.Context) (int64, bool) {
	if r.rdb == nil {
		return 0, false
	}
	v, err := r.rdb.Get(ctx, settingVersionKey).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, true
	}
	if err != nil {
		// 连接类错误才按「不知道」处理：调用方跳过比对。
		return 0, false
	}
	return v, true
}

func (r redisVersion) Bump(ctx context.Context) {
	if r.rdb == nil {
		return
	}
	// INCR 在键不存在时从 0 开始，正好是我们需要的语义。
	_ = r.rdb.Incr(ctx, settingVersionKey).Err()
}

// versionTracker 记录本地缓存对应的版本号。
type versionTracker struct {
	v     versionReader
	local atomic.Int64
	// known 表示本地版本号是否可信（首次读时为 false，强制比对一次）。
	known atomic.Bool
}

// fresh 判断本地缓存是否仍然有效。
//
// 返回 true 表示「版本未变，可继续用本地缓存」。
func (t *versionTracker) fresh(ctx context.Context) bool {
	if t.v == nil {
		return true
	}
	// 本地还没有可信版本号（进程刚启动 / 还没加载过）：必须重载一次。
	// 这一步放在查询远端之前——否则远端键不存在时会被误判为「版本一致」，
	// 让节点带着空缓存应答。
	if !t.known.Load() {
		return false
	}
	remote, ok := t.v.Current(ctx)
	if !ok {
		// Redis 不可用：不失效，保持与旧行为一致。
		return true
	}
	return remote == t.local.Load()
}

// mark 在重新加载缓存后记录当前远端版本。
func (t *versionTracker) mark(ctx context.Context) {
	if t.v == nil {
		return
	}
	if remote, ok := t.v.Current(ctx); ok {
		t.local.Store(remote)
		t.known.Store(true)
	}
}

// bump 在写入后递增远端版本，让其他节点下次读时失效。
func (t *versionTracker) bump(ctx context.Context) {
	if t.v == nil {
		return
	}
	t.v.Bump(ctx)
	// 本节点重新加载后版本号会对上；先把自己标记为已知，
	// 避免下一次读多做一次无效重载。
	if remote, ok := t.v.Current(ctx); ok {
		t.local.Store(remote)
		t.known.Store(true)
	}
}

// newVersionTracker 构造版本跟踪器。
func newVersionTracker(rdb *redis.Client) *versionTracker {
	if rdb == nil {
		return &versionTracker{}
	}
	return &versionTracker{v: redisVersion{rdb: rdb}}
}

// settingVersion 是给模板/日志用的可读版本号。
func (t *versionTracker) settingVersion() string {
	return strconv.FormatInt(t.local.Load(), 10)
}
