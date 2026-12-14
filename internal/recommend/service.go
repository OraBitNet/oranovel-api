package recommend

import (
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/event"
)

// Redis 键约定。
const (
	// 候选快照：每级一个 ZSET，member = bookID，score = horse_score（两位小数转成的百分数）。
	// 用快照而不是每次查库，是为了让区块渲染稳定落在 50ms 区块预算内。
	candKeyPrefix = "rec:pool:cand:"
	candTTL       = 60 * time.Second

	// 曝光 / 点击计数缓冲。
	impBufKey   = "rec:imp:buf"
	clickBufKey = "rec:click:buf"
	counterTTL  = 24 * time.Hour

	// 兴趣画像缓冲：HASH field = tag:<id> / cat:<id>，value = 累加权重。
	tasteBufPrefix   = "rec:taste:buf:"
	tasteDirtyUsers  = "rec:taste:dirty"
	tasteThrottle    = "rec:taste:throttle:"
	tasteBufTTL      = 24 * time.Hour
	tasteThrottleTTL = 10 * time.Minute

	// 协同过滤：ZSET member = 共读书，score = 共读人数。
	coReadPrefix = "rec:co:"
	coReadTTL    = 8 * 24 * time.Hour
)

// 画像信号权重（整数，避免任何浮点）。
const (
	SignalShelf    = "shelf"
	SignalDeepRead = "deep_read"
	SignalPurchase = "purchase"

	WeightShelf    = 2
	WeightDeepRead = 3
	WeightPurchase = 5
)

// SignalWeight 返回信号对应的整数权重；未知信号返回 0。
func SignalWeight(signal string) int64 {
	switch signal {
	case SignalShelf:
		return WeightShelf
	case SignalDeepRead:
		return WeightDeepRead
	case SignalPurchase:
		return WeightPurchase
	}
	return 0
}

// Options 是推荐服务的构造参数。DB 必填；Redis 为 nil 时降级为只读库、
// 不记曝光（推荐仍可用，但赛马统计停摆）。
type Options struct {
	DB     *gorm.DB
	Redis  *redis.Client
	Events *event.Bus
	Log    *slog.Logger
	Loc    *time.Location
}

// Service 是赛马推荐的核心服务。无内部可变状态，可被多个 goroutine 共享。
type Service struct {
	db     *gorm.DB
	rdb    *redis.Client
	events *event.Bus
	log    *slog.Logger
	loc    *time.Location
}

// NewService 构造服务，并在事件总线上订阅章节发布（自动入池）。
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

// RedisAvailable 表示计数缓冲与候选快照是否可用（后台健康检查与自检用）。
func (s *Service) RedisAvailable() bool { return s != nil && s.rdb != nil }

// Loc 返回服务时区。
func (s *Service) Loc() *time.Location {
	if s == nil || s.loc == nil {
		return time.Local
	}
	return s.loc
}
