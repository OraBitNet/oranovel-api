package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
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
	// TopicReadingHeartbeat 表示一次阅读心跳；活动引擎订阅后累计有效阅读秒数。
	//
	// 唯一入口是 novel 阅读心跳（Task 11 接入），避免「前台心跳走 novel、
	// 活动另有一套接口」的双轨不互通问题。
	TopicReadingHeartbeat = "reading.heartbeat"
)

// ReadingHeartbeatEvent 是 TopicReadingHeartbeat 的事件载荷。
type ReadingHeartbeatEvent struct {
	UserID           int64     `json:"user_id"`
	MediaType        string    `json:"media_type"`
	SeriesID         int64     `json:"series_id"`
	EpisodeID        int64     `json:"episode_id"`
	EffectiveSeconds int64     `json:"effective_seconds"`
	OccurredAt       time.Time `json:"occurred_at"`
}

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
	// Registry 是活动机制注册表；nil 时构造空注册表（不注册任何机制）。
	Registry *Registry
	// Rewards 是奖励处理器注册表；nil 时用 Ledger 构造（自动注册 bonus_coins）。
	Rewards *RewardRegistry
}

type ActionPublisher interface {
	PublishAction(context.Context, string, any) error
}

// Service 是活动增长引擎。除构造期注入的依赖外无可变状态。
type Service struct {
	db       *gorm.DB
	rdb      *redis.Client
	ledger   *ledger.Service
	flash    *paywall.FlashStore
	reads    ReadRecorder
	readers  ReaderRecorder
	quota    QuotaGranter
	events   *event.Bus
	log      *slog.Logger
	loc      *time.Location
	actions  ActionPublisher
	registry *Registry
	rewards  *RewardRegistry
	progress *DBProgressStore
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
	reg := o.Registry
	if reg == nil {
		reg = NewRegistry()
	}
	rewards := o.Rewards
	if rewards == nil {
		rewards = NewRewardRegistry(o.Ledger)
	}
	// DB 为 nil 时也允许构造进度存储（调用方使用持久化方法前自行判空）。
	progress := NewDBProgressStore(o.DB, o.Redis, loc, log)
	return &Service{
		db: o.DB, rdb: o.Redis, ledger: o.Ledger, flash: o.Flash,
		reads: o.Reads, readers: o.Readers, quota: o.Quota,
		events: o.Events, log: log, loc: loc, actions: o.Actions,
		registry: reg, rewards: rewards, progress: progress,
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

// Registry 返回活动机制注册表。
func (s *Service) Registry() *Registry {
	if s == nil {
		return nil
	}
	return s.registry
}

// Rewards 返回奖励处理器注册表。
func (s *Service) Rewards() *RewardRegistry {
	if s == nil {
		return nil
	}
	return s.rewards
}

// MechanicEnv 组装机制与领奖链路复用的运行时环境。
//
// 每次调用返回新实例：DB/Redis/进度/奖励/账本/日志均为当前装配句柄，
// Now 用 time.Now、Loc 用站点时区，保证机制求值与线上一致。
func (s *Service) MechanicEnv() *Env {
	if s == nil {
		return nil
	}
	return &Env{
		DB:       s.db,
		Redis:    s.rdb,
		Now:      time.Now,
		Loc:      s.loc,
		Progress: s.progress,
		Rewards:  s.rewards,
		Ledger:   s.ledger,
		Log:      s.log,
	}
}

// ProgressStore 返回通用进度存储；未装配时返回 nil（接口零值为 nil）。
func (s *Service) ProgressStore() ProgressStore {
	if s == nil || s.progress == nil {
		return nil
	}
	return s.progress
}

// FlushProgress 把 Redis 热计数批量落库（由 worker 每分钟调用）。
func (s *Service) FlushProgress(ctx context.Context, limit int) (int, error) {
	if s == nil || s.progress == nil {
		return 0, nil
	}
	return s.progress.FlushHot(ctx, limit)
}

// HandleEvent 把一个业务事件投递给所有在时间窗内的 active 活动机制。
//
// 每个活动按 campaign_type 解析机制，机制产出若干 ProgressDelta 后写入进度账本；
// 事件幂等键追加活动 ID，保证同一业务事件跨多个活动互不冲突、又能各自去重。
// 返回成功处理（机制解析到且 OnEvent 未报错）的活动数。
func (s *Service) HandleEvent(ctx context.Context, e Event) (int, error) {
	if s == nil || s.db == nil || s.registry == nil {
		return 0, nil
	}
	now := time.Now()
	var camps []Campaign
	if err := s.db.WithContext(ctx).
		Where("status = ? AND start_at <= ? AND end_at > ?", StatusActive, now, now).
		Find(&camps).Error; err != nil {
		return 0, err
	}
	handled := 0
	for i := range camps {
		camp := &camps[i]
		m, ok := s.registry.Resolve(camp.CampaignType)
		if !ok {
			continue
		}
		cycleKey, err := CycleKeyForCampaign(camp, now, s.loc)
		if err != nil {
			s.log.Warn("解析活动周期失败，回落到 daily",
				"campaign_id", camp.ID, "err", err)
			cycleKey, _ = CycleSpec{Kind: CycleDaily}.Key(now, s.loc)
		}
		env := s.MechanicEnv()
		deltas, err := m.OnEvent(ctx, env, camp, e)
		if err != nil {
			s.log.Warn("活动机制处理事件失败",
				"campaign_id", camp.ID, "type", camp.CampaignType, "err", err)
			continue
		}
		isHeartbeat := e.Topic == TopicReadingHeartbeat
		for _, d := range deltas {
			if d.Delta == 0 {
				continue
			}
			// 阅读心跳是高频路径：写 Redis 热计数，由 worker 定期 FlushHot 落库，
			// 不写事件账本/DB。写热计数失败只记日志，不中断其它活动处理。
			if isHeartbeat && s.progress != nil {
				if err := s.progress.AddHot(ctx, camp.ID, e.UserID, d.MetricKey, cycleKey, d.Delta); err != nil {
					s.log.Warn("写入活动阅读热计数失败",
						"campaign_id", camp.ID, "user_id", e.UserID, "metric", d.MetricKey, "err", err)
				}
				continue
			}
			eventKey := e.Key
			if eventKey != "" {
				eventKey = e.Key + ":" + strconv.FormatInt(camp.ID, 10)
			}
			if err := s.progress.Add(ctx, nil, camp.ID, e.UserID, d.MetricKey, cycleKey, d.Delta, eventKey, e.OccurredAt); err != nil {
				s.log.Warn("写入活动进度失败",
					"campaign_id", camp.ID, "metric", d.MetricKey, "err", err)
				continue
			}
		}
		handled++
	}
	return handled, nil
}

// SubscribeEvents 订阅阅读心跳事件并转成活动事件处理。
//
// 载荷支持 ReadingHeartbeatEvent（值或指针）与 map[string]any 两种形态，
// 便于其它模块只依赖字符串主题而不互相 import。
func (s *Service) SubscribeEvents(bus *event.Bus) {
	if s == nil || bus == nil {
		return
	}
	bus.Subscribe(TopicReadingHeartbeat, func(ctx context.Context, payload any) {
		ev, ok := readingHeartbeatFromPayload(payload)
		if !ok {
			return
		}
		// 幂等键：同一用户同一章节同一秒的心跳只计一次；不同秒各自累计，
		// 既防完全重复的投递，也保留逐次心跳的秒数累加。
		key := fmt.Sprintf("reading.heartbeat:%d:%d:%d:%d",
			ev.UserID, ev.SeriesID, ev.EpisodeID, ev.OccurredAt.Unix())
		if _, err := s.HandleEvent(ctx, Event{
			Key:        key,
			Topic:      TopicReadingHeartbeat,
			UserID:     ev.UserID,
			OccurredAt: ev.OccurredAt,
			Props: map[string]any{
				"media_type":        ev.MediaType,
				"series_id":         ev.SeriesID,
				"episode_id":        ev.EpisodeID,
				"effective_seconds": ev.EffectiveSeconds,
			},
		}); err != nil {
			s.log.Warn("处理阅读心跳事件失败", "user_id", ev.UserID, "err", err)
		}
	})
}

// readingHeartbeatFromPayload 把事件总线载荷转成 ReadingHeartbeatEvent。
func readingHeartbeatFromPayload(payload any) (ReadingHeartbeatEvent, bool) {
	switch v := payload.(type) {
	case ReadingHeartbeatEvent:
		return normalizeHeartbeat(v)
	case *ReadingHeartbeatEvent:
		if v != nil {
			return normalizeHeartbeat(*v)
		}
	case map[string]any:
		return readingHeartbeatFromMap(v)
	}
	return ReadingHeartbeatEvent{}, false
}

// normalizeHeartbeat 补齐缺失的发生时间并丢弃无用户的事件。
func normalizeHeartbeat(ev ReadingHeartbeatEvent) (ReadingHeartbeatEvent, bool) {
	if ev.UserID <= 0 {
		return ReadingHeartbeatEvent{}, false
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now()
	}
	return ev, true
}

// readingHeartbeatFromMap 从 map 载荷解析心跳事件，兼容多种数值类型。
func readingHeartbeatFromMap(m map[string]any) (ReadingHeartbeatEvent, bool) {
	var ev ReadingHeartbeatEvent
	ev.UserID = toInt64(m["user_id"])
	ev.SeriesID = toInt64(m["series_id"])
	ev.EpisodeID = toInt64(m["episode_id"])
	ev.EffectiveSeconds = toInt64(m["effective_seconds"])
	if s, ok := m["media_type"].(string); ok {
		ev.MediaType = s
	}
	switch t := m["occurred_at"].(type) {
	case time.Time:
		ev.OccurredAt = t
	case string:
		if parsed, err := time.Parse(time.RFC3339, t); err == nil {
			ev.OccurredAt = parsed
		}
	case int64:
		ev.OccurredAt = time.Unix(t, 0)
	case float64:
		ev.OccurredAt = time.Unix(int64(t), 0)
	}
	return normalizeHeartbeat(ev)
}

// toInt64 把常见的数值类型统一转成 int64，无法识别时返回 0。
func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case float64:
		return int64(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
	}
	return 0
}

// cycleKey 返回站点时区的当日周期键（yyyymmdd）。
//
// 与 user_campaign_claims.cycle_key 的约定一致：日榜/宝箱都按站点自然日切分，
// 用户看到的「今天」必须是本地时区的今天。
func (s *Service) cycleKey(now time.Time) string {
	return now.In(s.Loc()).Format("20060102")
}

// campaignDefCacheTTL 是活动定义缓存的有效期：发布后最迟 30 秒全实例生效。
const campaignDefCacheTTL = 30 * time.Second

// campaignDefCacheKey 返回活动定义缓存键。
func campaignDefCacheKey(code string) string { return "campaign:def:" + code }

// ResolveCampaign 按 code 读取活动；不存在返回 ErrCampaignNotFound。
//
// 优先读 Redis 缓存（campaign:def:{code}，TTL 30s），命中直接返回；未命中查库
// 并回填。rdb 为 nil 时直接查库。发布/编辑/状态变更后由 InvalidateCampaignCache
// 主动失效，让新配置热生效。
func (s *Service) ResolveCampaign(ctx context.Context, code string) (*Campaign, error) {
	if code == "" {
		return nil, ErrCampaignNotFound
	}
	cacheKey := campaignDefCacheKey(code)
	if s.rdb != nil {
		if raw, err := s.rdb.Get(ctx, cacheKey).Bytes(); err == nil && len(raw) > 0 {
			var cached Campaign
			if json.Unmarshal(raw, &cached) == nil && cached.ID != 0 {
				return &cached, nil
			}
		}
	}
	var c Campaign
	if err := s.db.WithContext(ctx).Where("code = ?", code).Take(&c).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrCampaignNotFound
		}
		return nil, err
	}
	if s.rdb != nil {
		if raw, err := json.Marshal(&c); err == nil {
			if err := s.rdb.Set(ctx, cacheKey, raw, campaignDefCacheTTL).Err(); err != nil {
				s.log.Warn("写入活动定义缓存失败", "code", code, "err", err)
			}
		}
	}
	return &c, nil
}

// InvalidateCampaignCache 删除某活动的定义缓存，让新配置尽快全实例生效。
func (s *Service) InvalidateCampaignCache(ctx context.Context, code string) {
	if s == nil || s.rdb == nil || code == "" {
		return
	}
	if err := s.rdb.Del(ctx, campaignDefCacheKey(code)).Err(); err != nil {
		s.log.Warn("删除活动定义缓存失败", "code", code, "err", err)
	}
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
//
// 新库用新 schema 落库（campaign_type=task + metric/cycle/tiers.target），
// 与 task 机制一致；历史数据的旧 schema（tiers.minutes）由 task.ParseConfig
// 做兼容读取，两者并存无冲突。
func (s *Service) EnsureDefaultChest(ctx context.Context) (*Campaign, error) {
	raw := `{"metric":{"key":"read_seconds","event":"reading.heartbeat","aggregate":"sum"},
		"cycle":{"kind":"daily"},
		"tiers":[
		{"key":"read_5m","target":300,"reward":{"type":"bonus_coins","coins":10,"expire_days":7}},
		{"key":"read_30m","target":1800,"reward":{"type":"bonus_coins","coins":40,"expire_days":7}},
		{"key":"read_60m","target":3600,"reward":{"type":"bonus_coins","coins":80,"expire_days":7}},
		{"key":"read_120m","target":7200,"reward":{"type":"bonus_coins","coins":200,"expire_days":7}}]}`
	if err := s.db.WithContext(ctx).Exec(`
		INSERT INTO campaigns (code, title, campaign_type, status, start_at, end_at,
		                       max_budget_amount, rule_config)
		VALUES (?, '每日阅读宝箱', 'task', 'active',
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
