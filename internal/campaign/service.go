package campaign

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
)

// 事件主题（与 internal/event 的命名约定一致）。
const (
	// TopicCampaignTierClaimed 表示用户成功领取某档活动奖励。
	TopicCampaignTierClaimed = "campaign.tier.claimed"
	// TopicCampaignCircuitBroken 表示活动因预算用尽被自动熔断。
	TopicCampaignCircuitBroken = "campaign.circuit.broken"
)

// ReadRecorder 把有效阅读秒数转交给小说模块的权威阅读表。
//
// *novel.Service 已满足该签名；用接口而不是直接依赖，是为了守住模块隔离
// 铁律（campaign 不 import internal/module/*），也让漫画/短剧在没有实现时
// 传 nil 即可。
type ReadRecorder interface {
	// progressBP 是本周期内看到的正文最大位置（万分位）；0 表示客户端没上报。
	RecordReadHeartbeat(ctx context.Context, userID, bookID, chapterID int64, seconds, progressBP int) error
}

// ReaderRecorder 把追读行为转交给排行榜服务（leaderboard.Service 已满足）。
type ReaderRecorder interface {
	RecordReader(ctx context.Context, mediaType string, seriesID, episodeID, userID int64)
}

// QuotaGranter 给赛马流量池追加曝光配额（*recommend.Service 已满足）。
//
// 返回 (false, nil) 表示作品不在池中——这不是错误，活动条目应记为 skipped。
type QuotaGranter interface {
	GrantQuotaBoost(ctx context.Context, contentType string, targetID int64, quota int) (bool, error)
}

// Options 是活动引擎的构造参数。DB 与 Ledger 必填；其余可为 nil（对应能力降级）。
type Options struct {
	DB      *gorm.DB
	Redis   *redis.Client
	Ledger  *ledger.Service
	Flash   *paywall.FlashStore
	Reads   ReadRecorder
	Readers ReaderRecorder
	Quota   QuotaGranter
	Events  *event.Bus
	Log     *slog.Logger
	Loc     *time.Location
	Actions ActionPublisher
}

type ActionPublisher interface {
	PublishAction(context.Context, string, any) error
}

// Service 是活动增长引擎。除构造期注入的依赖外无可变状态。
type Service struct {
	db      *gorm.DB
	rdb     *redis.Client
	ledger  *ledger.Service
	flash   *paywall.FlashStore
	reads   ReadRecorder
	readers ReaderRecorder
	quota   QuotaGranter
	events  *event.Bus
	log     *slog.Logger
	loc     *time.Location
	actions ActionPublisher
}

// NewService 构造服务。
func NewService(o Options) *Service {
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	loc := o.Loc
	if loc == nil {
		loc = time.Local
	}
	return &Service{
		db: o.DB, rdb: o.Redis, ledger: o.Ledger, flash: o.Flash,
		reads: o.Reads, readers: o.Readers, quota: o.Quota,
		events: o.Events, log: log, loc: loc, actions: o.Actions,
	}
}

func (s *Service) SetActionPublisher(pub ActionPublisher) {
	if s != nil {
		s.actions = pub
	}
}

// RedisAvailable 表示心跳缓冲与宝箱进度是否可用。
func (s *Service) RedisAvailable() bool { return s != nil && s.rdb != nil }

// Loc 返回站点时区。
func (s *Service) Loc() *time.Location {
	if s == nil || s.loc == nil {
		return time.Local
	}
	return s.loc
}

// cycleKey 返回站点时区的当日周期键（yyyymmdd）。
//
// 与 user_campaign_claims.cycle_key 的约定一致：日榜/宝箱都按站点自然日切分，
// 用户看到的「今天」必须是本地时区的今天。
func (s *Service) cycleKey(now time.Time) string {
	return now.In(s.Loc()).Format("20060102")
}

// ResolveCampaign 按 code 读取活动；不存在返回 ErrCampaignNotFound。
func (s *Service) ResolveCampaign(ctx context.Context, code string) (*Campaign, error) {
	var c Campaign
	if err := s.db.WithContext(ctx).Where("code = ?", code).Take(&c).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrCampaignNotFound
		}
		return nil, err
	}
	return &c, nil
}

// ActiveInWindow 判断活动当前是否可发放（状态 + 时间窗）。
func (c *Campaign) ActiveInWindow(now time.Time) bool {
	return c.Status == StatusActive && !now.Before(c.StartAt) && now.Before(c.EndAt)
}

// rules 解析并归一化活动规则。
func (c *Campaign) rules() (RuleConfig, error) {
	rc, err := ParseRuleConfig(c.RuleConfig)
	if err != nil {
		return RuleConfig{}, fmt.Errorf("活动 %s: %w", c.Code, err)
	}
	return rc.Normalize()
}

// EnsureDefaultChest 保证内置阅读宝箱存在（幂等）。
//
// 迁移已经种了一份，但测试库每轮都会 TRUNCATE campaigns；心跳/宝箱接口
// 在首次调用时补建，避免「测试里永远找不到活动」和「迁移被回滚后活动消失」
// 这两类问题。
func (s *Service) EnsureDefaultChest(ctx context.Context) (*Campaign, error) {
	raw := `{"tiers":[
		{"key":"read_5m","minutes":5,"coins":10,"expire_days":7},
		{"key":"read_30m","minutes":30,"coins":40,"expire_days":7},
		{"key":"read_60m","minutes":60,"coins":80,"expire_days":7},
		{"key":"read_120m","minutes":120,"coins":200,"expire_days":7}]}`
	if err := s.db.WithContext(ctx).Exec(`
		INSERT INTO campaigns (code, title, campaign_type, status, start_at, end_at,
		                       max_budget_amount, rule_config)
		VALUES (?, '每日阅读宝箱', 'reader_task', 'active',
		        now() - interval '1 day', now() + interval '100 year', 0, ?::jsonb)
		ON CONFLICT (code) DO NOTHING`, DefaultChestCode, raw).Error; err != nil {
		return nil, err
	}
	return s.ResolveCampaign(ctx, DefaultChestCode)
}

// RefreshFlashFree 重建限免 Redis 缓存（由 Asynq 每分钟调用）。
func (s *Service) RefreshFlashFree(ctx context.Context) (int, error) {
	if s.flash == nil {
		return 0, nil
	}
	return s.flash.Refresh(ctx)
}

// FlashFree 返回限免判定器（供装配层复用同一实例）。
func (s *Service) FlashFree() *paywall.FlashStore { return s.flash }

// contestScanHour 是征文扫描生效的站点本地小时（0 点档）。
const contestScanHour = 0

// ShouldScanContestNow 判断当前是否应当执行征文扫描。
//
// 调度器每小时触发一次，这里只在站点本地 00:00–00:59 放行：
//   - asynq 的 @every 不支持「每天固定时刻」，用小时闸门既简单又不依赖时区配置；
//   - worker 主备切换/补跑时，同一天重复扫描也不会重复加 streak
//     （CAS 条件包含 last_update_date <> 当日）。
func (s *Service) ShouldScanContestNow() bool {
	if s == nil {
		return false
	}
	return time.Now().In(s.Loc()).Hour() == contestScanHour
}
