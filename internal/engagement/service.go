package engagement

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"git.orabit.net/orabit/oranovel-api/internal/event"
)

// AddLeaderboardScore forwards score updates to the optional leaderboard core.
func (s *Service) AddLeaderboardScore(ctx context.Context, boardCode string, memberID int64, deltaScore int64) error {
	if s == nil || s.leaderboard == nil {
		return fmt.Errorf("leaderboard service is not configured on engagement")
	}
	if deltaScore == 0 {
		return nil
	}
	return s.leaderboard.AddScore(ctx, boardCode, memberID, deltaScore)
}

// Service 是全品类统一互动服务：历史足迹、收藏追更、公开书单。
//
// 并发模型：Service 本身无可变状态，所有并发安全由 Redis 客户端、
// GORM 连接池与存储接口实现保证；因此可以安全地被多个请求 goroutine 共享。
type Service struct {
	redis       *redis.Client
	events      *event.Bus
	log         *slog.Logger
	loc         *time.Location
	history     historyStore
	bookmarks   bookmarkStore
	lists       listStore
	leaderboard LeaderboardRecorder
	actions     ActionPublisher
}

type LeaderboardRecorder interface {
	AddScore(ctx context.Context, boardCode string, memberID int64, deltaScore int64) error
}

// SetLeaderboard injects the core leaderboard after both services are built.
func (s *Service) SetLeaderboard(rec LeaderboardRecorder) {
	if s != nil {
		s.leaderboard = rec
	}
}

func (s *Service) SetActionPublisher(pub ActionPublisher) {
	if s != nil {
		s.actions = pub
	}
}

// Loc 返回服务时区（HTTP 层格式化时间用）。
func (s *Service) Loc() *time.Location {
	if s == nil || s.loc == nil {
		return time.Local
	}
	return s.loc
}

// RedisAvailable 表示缓冲通道是否可用（自检与后台展示用）。
func (s *Service) RedisAvailable() bool { return s != nil && s.redis != nil }
