package leaderboard

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/event"
)

// Options 是排行榜服务的构造参数。DB 必填；Redis 为 nil 时退化为纯 PostgreSQL
// 查询（榜单仍可用，只是没有实时性与低延迟）。
type Options struct {
	DB     *gorm.DB
	Redis  *redis.Client
	Events *event.Bus
	Log    *slog.Logger
	Loc    *time.Location
}

// Service 是排行榜核心服务。无内部可变状态，可被多个 goroutine 共享。
type Service struct {
	db     *gorm.DB
	rdb    *redis.Client
	events *event.Bus
	log    *slog.Logger
	loc    *time.Location
}

// NewService 构造服务，并订阅章节发布事件以重置追读计数。
func NewService(o Options) *Service {
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	loc := o.Loc
	if loc == nil {
		loc = time.Local
	}
	s := &Service{db: o.DB, rdb: o.Redis, events: o.Events, log: log, loc: loc}
	if s.events != nil {
		s.events.Subscribe(event.TopicContentEpisodePublished, s.onEpisodePublished)
	}
	return s
}

// RedisAvailable 表示实时榜单与快照是否可用（后台健康检查与自检用）。
func (s *Service) RedisAvailable() bool { return s != nil && s.rdb != nil }

// Loc 返回站点时区；nil 服务回落本地时区，避免调用方再判空。
func (s *Service) Loc() *time.Location {
	if s == nil || s.loc == nil {
		return time.Local
	}
	return s.loc
}

// now 返回当前时间（UTC）。分桶时再换算到站点时区。
func (s *Service) now() time.Time { return time.Now().UTC() }

// onEpisodePublished 在新章节/话/集发布时把该作品的追读榜分数清零。
//
// 「大热追读榜」的口径是「最新章的独立追读人数」，换章后旧章的读者数不该继续
// 计入。读者集合本身按 episodeID 隔离，新章天然从空集合开始；这里只需要把
// ZSET 里的分数归零，让榜单立刻反映新章（而不是等下一次写入才变化）。
func (s *Service) onEpisodePublished(_ context.Context, payload any) {
	ep, ok := payload.(contract.EpisodePublished)
	if !ok {
		return
	}
	s.ResetReadthrough(ep.ContentType, ep.SeriesID)
}

// ResetReadthrough 把某作品在四周期上的追读分数置 0。
func (s *Service) ResetReadthrough(mediaType string, seriesID int64) {
	if s == nil || s.rdb == nil || seriesID <= 0 {
		return
	}
	m := Media(mediaType)
	if !ValidMedia(m) || m == MediaAll {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	now := s.now()
	pipe := s.rdb.TxPipeline()
	for _, p := range Periods {
		key := seriesKey(BoardReadthrough, m, p, now, s.loc)
		pipe.ZAdd(ctx, key, redis.Z{Score: 0, Member: memberText(seriesID)})
		pipe.Expire(ctx, key, TTLFor(p))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		s.log.Warn("重置追读榜分数失败", "media", mediaType, "series_id", seriesID, "err", err)
	}
}

// 编译期断言：campaign 侧通过本接口上报追读读者。
var _ interface {
	RecordReader(ctx context.Context, mediaType string, seriesID, episodeID, userID int64)
} = (*Service)(nil)

// entryScore 把 Redis 的 float64 分数还原成整数。
//
// 我们只写入整数分，int64 转换是精确的（|v| < 2^53）；这里仍做一次四舍五入，
// 防止未来误写入小数时静默截断。
func entryScore(v float64) int64 {
	if v >= 0 {
		return int64(v + 0.5)
	}
	return int64(v - 0.5)
}

// sortEntries 按分数降序、同分按成员 id 升序重排，并重写 Rank。
//
// Redis 对同分成员按字典序返回（ZREVRANGE 还是逆序），不满足「并列名次稳定
// 可复现」的产品要求——每次请求的并列顺序必须一致。
func sortEntries(rows []Entry) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Score != rows[j].Score {
			return rows[i].Score > rows[j].Score
		}
		return rows[i].MemberID < rows[j].MemberID
	})
	for i := range rows {
		rows[i].Rank = i + 1
	}
}

// wrapErr 为 Redis 错误补充上下文，便于排查。
func wrapErr(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("leaderboard %s: %w", op, err)
}
