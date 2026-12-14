package campaign

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// 防挂机阅读心跳。
//
// 前端每 60 秒上报一次，携带该周期内的滚动次数、翻页次数与页面可见状态。
// 后端先做熵校验，再把**有效**秒数累加到 Redis——绝不直接写 PostgreSQL。
//
// 反作弊思路（按收益从高到低）：
//  1. 页面不可见 → 0 秒（后台标签页/锁屏不再计分，直接干掉最廉价的挂机）；
//  2. 单次上报 < 10 秒 → 0 秒（切页噪声）；
//  3. 滚动/翻页计数越界 → 0 秒（伪造大值不会换来更多时长，只会被清零）；
//  4. 零交互（既没滚动也没翻页）→ 减半且封顶 30 秒：听书/看图场景仍能
//     拿到部分时长，但脚本挂机拿不到全额；
//  5. 单日累计封顶 12 小时：即使前面全部绕过，收益也有上界。

const (
	// 单次上报的最大合法秒数（前端 60 秒一次，留一点时钟漂移余量）。
	maxHeartbeatSeconds = 120
	// 低于该秒数的上报视为切页噪声，不计入。
	minHeartbeatSeconds = 10
	// 零交互时的单次封顶。
	idleCapSeconds = 30
	// 单日累计上限：12 小时。
	maxDailyReadSeconds = 12 * 60 * 60
	// 滚动/翻页的合理上界（60 秒内不可能滚 2000 次）。
	maxScrollCount = 2000
	maxTurnCount   = 500
)

// 心跳相关的 Redis 键。
const (
	readSecondsKeyPrefix = "campaign:read:sec:"
	readSeriesKeyPrefix  = "campaign:read:series:"
	readBufferTTL        = 48 * time.Hour
)

// 合法媒体类型（与 internal/purchase 的常量同值）。
const (
	mediaNovel = "novel"
	mediaComic = "comic"
	mediaDrama = "drama"
)

// HeartbeatInput 是 POST /api/campaign/read_heartbeat 的请求体。
type HeartbeatInput struct {
	MediaType   string `json:"media_type"`
	SeriesID    int64  `json:"series_id"`
	EpisodeID   int64  `json:"episode_id"`
	Seconds     int    `json:"seconds"`
	ScrollCount int    `json:"scroll_count"`
	TurnCount   int    `json:"turn_count"`
	IsVisible   bool   `json:"is_visible"`
	// ProgressBP 是本周期内看到的正文最大位置（万分位，0–10000）。
	// 老客户端不发这个字段，取 0 即可；后端只在它变大时更新完读判定。
	ProgressBP int `json:"progress_bp"`
}

// Validate 校验并计算本次有效秒数（纯函数，便于单测）。
//
// 返回 (有效秒数, 错误)。参数非法时返回错误；「合法但被判为无效行为」时
// 返回 0 秒且无错误——这类请求不该让前端看到 4xx。
func (in HeartbeatInput) Validate() (int, error) {
	switch in.MediaType {
	case mediaNovel, mediaComic, mediaDrama:
	default:
		return 0, fmt.Errorf("媒体类型非法: %q", in.MediaType)
	}
	if in.SeriesID <= 0 {
		return 0, errors.New("作品无效")
	}
	if in.EpisodeID <= 0 {
		return 0, errors.New("章节/单集无效")
	}
	// 计数越界视为伪造，整条不计（而不是夹紧——夹紧等于给伪造留后门）。
	if in.ScrollCount < 0 || in.ScrollCount > maxScrollCount {
		return 0, nil
	}
	if in.TurnCount < 0 || in.TurnCount > maxTurnCount {
		return 0, nil
	}
	if !in.IsVisible {
		return 0, nil
	}
	secs := in.Seconds
	if secs > maxHeartbeatSeconds {
		secs = maxHeartbeatSeconds
	}
	if secs < minHeartbeatSeconds {
		return 0, nil
	}
	if in.ScrollCount == 0 && in.TurnCount == 0 {
		secs /= 2
		if secs > idleCapSeconds {
			secs = idleCapSeconds
		}
	}
	if secs <= 0 {
		return 0, nil
	}
	return secs, nil
}

// clampProgressBP 把上报的阅读位置夹到 [0, 10000]。
// 非法值（负数、超出页面的比例）不报错，只当没读到，避免坏客户端把完读率刷满。
func clampProgressBP(v int) int {
	if v < 0 {
		return 0
	}
	if v > 10000 {
		return 10000
	}
	return v
}

// HeartbeatResult 是一次心跳的响应。
type HeartbeatResult struct {
	Effective int        `json:"effective_seconds"`
	Today     int64      `json:"today_seconds"`
	Tiers     []TierView `json:"tiers"`
}

// Heartbeat 记录一次阅读心跳，并返回当日宝箱进度。
func (s *Service) Heartbeat(ctx context.Context, userID int64, in HeartbeatInput) (*HeartbeatResult, error) {
	if userID <= 0 {
		return nil, errors.New("请先登录")
	}
	effective, err := in.Validate()
	if err != nil {
		return nil, err
	}
	if s == nil || s.rdb == nil {
		return nil, errors.New("活动服务未启用缓存，阅读时长暂不可统计")
	}

	// 站点时区的当日周期键。
	now := time.Now().UTC()
	cycle := s.cycleKey(now)
	if effective > 0 {
		s.accumulate(ctx, userID, cycle, in, effective)

		// 小说模块保留权威阅读表（书评门槛、完读率都读它）。
		// 漫画/短剧没有对应表，Reads 为 nil 时跳过。
		if s.reads != nil && in.MediaType == mediaNovel {
			progress := clampProgressBP(in.ProgressBP)
			if err := s.reads.RecordReadHeartbeat(ctx, userID, in.SeriesID, in.EpisodeID, effective, progress); err != nil {
				s.log.Warn("写入阅读心跳失败（不影响活动计时）",
					"user_id", userID, "series_id", in.SeriesID, "err", err)
			}
		}
	}

	// 追读榜：有效阅读才算「在读」，无效上报不制造追读数据。
	if effective > 0 && s.readers != nil {
		s.readers.RecordReader(ctx, in.MediaType, in.SeriesID, in.EpisodeID, userID)
		if s.actions != nil {
			_ = s.actions.PublishAction(ctx, "engagement.read", map[string]any{
				"media_type": in.MediaType, "series_id": in.SeriesID, "episode_id": in.EpisodeID,
				"user_id": userID, "effective_seconds": effective,
			})
		}
	}

	camp, err := s.EnsureDefaultChest(ctx)
	if err != nil {
		return nil, err
	}
	rules, err := camp.rules()
	if err != nil {
		return nil, err
	}
	today, err := s.todaySeconds(ctx, userID, cycle)
	if err != nil {
		return nil, err
	}
	views := make([]TierView, 0, len(rules.Tiers))
	for _, t := range rules.Tiers {
		// 进度行在心跳里建立/推进（幂等 UPSERT）。
		if err := s.seedTierClaim(ctx, camp.ID, userID, t, cycle, today); err != nil {
			s.log.Warn("更新宝箱进度失败", "user_id", userID, "tier", t.Key, "err", err)
		}
		views = append(views, TierView{
			Key: t.Key, Minutes: t.Minutes, Coins: t.Coins, ExpireDays: t.ExpireDays,
			Target: t.TargetSeconds(), Progress: minInt64(today, t.TargetSeconds()),
			Status:     tierStatus(today, t.TargetSeconds()),
			AmountText: strconv.FormatInt(t.Coins, 10) + " 书币",
		})
	}
	return &HeartbeatResult{Effective: effective, Today: today, Tiers: views}, nil
}

// accumulate 把有效秒数写进 Redis 缓冲。
//
// 两个键：
//   - campaign:read:sec:<uid>:<cycle>       当日累计秒数（HINCRBY 语义）；
//   - campaign:read:series:<uid>:<cycle>    当日各作品时长（ZINCRBY），
//     供后续「在读作品」运营视角使用。
//
// 单日上限在这里以「比较后写」的方式实现：先读当前值，只有仍未触顶才累加。
// 这不是严格的原子封顶（多节点并发可能略微超出），但收益上界只差一次
// 心跳（≤120 秒），对产品无实际影响；严格的强一致需要 Lua 脚本，而这条
// 路径每秒可能被数万读者命中，不值得为 2 分钟的边界付脚本开销。
func (s *Service) accumulate(ctx context.Context, userID int64, cycle string, in HeartbeatInput, effective int) {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	key := readSecondsKeyPrefix + strconv.FormatInt(userID, 10) + ":" + cycle
	cur, err := s.rdb.Get(ctx, key).Int64()
	if err != nil && !errors.Is(err, redis.Nil) {
		// Redis 错误不影响心跳响应：本次丢失，下次恢复。
		s.log.Warn("读取当日阅读时长失败", "user_id", userID, "err", err)
		return
	}
	remain := int64(maxDailyReadSeconds) - cur
	if remain <= 0 {
		return
	}
	delta := int64(effective)
	if delta > remain {
		delta = remain
	}

	pipe := s.rdb.TxPipeline()
	pipe.IncrBy(ctx, key, delta)
	pipe.Expire(ctx, key, readBufferTTL)
	seriesKey := readSeriesKeyPrefix + strconv.FormatInt(userID, 10) + ":" + cycle
	member := in.MediaType + ":" + strconv.FormatInt(in.SeriesID, 10)
	pipe.ZIncrBy(ctx, seriesKey, float64(delta), member)
	pipe.Expire(ctx, seriesKey, readBufferTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		s.log.Warn("写入当日阅读时长失败", "user_id", userID, "err", err)
	}
}

// todaySeconds 返回用户当日有效阅读秒数。
func (s *Service) todaySeconds(ctx context.Context, userID int64, cycle string) (int64, error) {
	if s == nil || s.rdb == nil {
		return 0, nil
	}
	key := readSecondsKeyPrefix + strconv.FormatInt(userID, 10) + ":" + cycle
	n, err := s.rdb.Get(ctx, key).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return n, nil
}

// tierStatus 返回档位的展示状态（未达标/可领取/已达标）。
func tierStatus(progress, target int64) string {
	if progress >= target {
		return ClaimClaimable
	}
	return ClaimInProgress
}

// Chest 返回当日宝箱进度（GET /api/campaign/chest）。
func (s *Service) Chest(ctx context.Context, userID int64) (*HeartbeatResult, error) {
	if userID <= 0 {
		return nil, errors.New("请先登录")
	}
	cycle := s.cycleKey(time.Now().UTC())
	camp, err := s.EnsureDefaultChest(ctx)
	if err != nil {
		return nil, err
	}
	rules, err := camp.rules()
	if err != nil {
		return nil, err
	}
	today, err := s.todaySeconds(ctx, userID, cycle)
	if err != nil {
		return nil, err
	}
	// 已领取的档位以数据库为准覆盖展示状态。
	claimed, err := s.claimedTiers(ctx, camp.ID, userID, cycle)
	if err != nil {
		return nil, err
	}
	views := make([]TierView, 0, len(rules.Tiers))
	for _, t := range rules.Tiers {
		status := tierStatus(today, t.TargetSeconds())
		if claimed[t.Key] {
			status = ClaimClaimed
		}
		views = append(views, TierView{
			Key: t.Key, Minutes: t.Minutes, Coins: t.Coins, ExpireDays: t.ExpireDays,
			Target: t.TargetSeconds(), Progress: minInt64(today, t.TargetSeconds()),
			Status:     status,
			AmountText: strconv.FormatInt(t.Coins, 10) + " 书币",
		})
	}
	return &HeartbeatResult{Today: today, Tiers: views}, nil
}

// claimedTiers 返回该周期已领取的档位集合。
func (s *Service) claimedTiers(ctx context.Context, campaignID, userID int64, cycle string) (map[string]bool, error) {
	var keys []string
	if err := s.db.WithContext(ctx).Raw(`
		SELECT tier_key FROM user_campaign_claims
		WHERE campaign_id = ? AND user_id = ? AND cycle_key = ?
		  AND status IN (?, ?)`,
		campaignID, userID, cycle, ClaimClaimed, ClaimGrantPending).
		Scan(&keys).Error; err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(keys))
	for _, k := range keys {
		out[k] = true
	}
	return out, nil
}

// minInt64 返回较小值。
func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
