package paywall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// L1 限时免费的 Redis 缓存键。
//
// campaign:flash_free:{media} 是媒体类型级 Set，成员是参与限免的 series_id；
// 全站限免时额外加入哨兵成员 "*"。
const (
	flashFreeSetKey = "campaign:flash_free:%s"
	// flashFreeAllMember 是「该媒体类型全站限免」的哨兵成员。
	flashFreeAllMember = "*"
	flashFreeTTL       = 90 * time.Second
)

// FlashScope 是一条限免活动的命中范围（来自 campaigns.rule_config）。
//
// rule_config 形状：
//
//	{"media_types":["novel"],"series_ids":[12,34]}
//
// 语义：media_types 为空表示全部媒体类型；series_ids 为空表示该媒体类型全站。
type FlashScope struct {
	MediaTypes []string `json:"media_types"`
	SeriesIDs  []int64  `json:"series_ids"`
}

// Global 表示这条活动是否对该媒体类型全站生效。
func (s FlashScope) Global() bool { return len(s.SeriesIDs) == 0 }

// Matches 判断活动范围是否覆盖指定作品。
func (s FlashScope) Matches(mediaType string, seriesID int64) bool {
	if len(s.MediaTypes) > 0 {
		ok := false
		for _, m := range s.MediaTypes {
			if m == mediaType {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	if s.Global() {
		return true
	}
	for _, id := range s.SeriesIDs {
		if id == seriesID {
			return true
		}
	}
	return false
}

// ParseFlashScope 解析 rule_config。空值或非法 JSON 返回零值范围
// （零值 MediaTypes + 零值 SeriesIDs 等于「全站全媒体」），因此调用方必须
// 在解析失败时显式丢弃该活动，而不是当成全站限免——见 FlashStore.Refresh。
func ParseFlashScope(rule []byte) (FlashScope, error) {
	var s FlashScope
	if len(rule) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(rule, &s); err != nil {
		return FlashScope{}, fmt.Errorf("解析限免范围失败: %w", err)
	}
	return s, nil
}

// FlashStore 是 L1 限免判定的数据源：Redis 缓存 + campaigns 表兜底刷新。
//
// 设计要点：
//   - 判定路径只读 Redis（O(1)），不碰数据库，避免每次章节访问多一次查询；
//   - 缓存由 Asynq 任务周期重建，活动启停最多滞后一个周期；
//   - Redis 不可用时**保守失败**（返回 false），绝不误放行。
type FlashStore struct {
	db  *gorm.DB
	rdb *redis.Client
	log *slog.Logger
}

// NewFlashStore 构造限免判定数据源。db/rdb 均可为 nil。
func NewFlashStore(db *gorm.DB, rdb *redis.Client, log *slog.Logger) *FlashStore {
	if log == nil {
		log = slog.Default()
	}
	return &FlashStore{db: db, rdb: rdb, log: log}
}

// IsInFlashFree 实现 FlashFreeChecker。
//
// 判定顺序（只读规范 Set，O(1)）：
//  1. 哨兵成员 "*"（该媒体类型全站限免）；
//  2. 具体 series_id 成员。
//
// 一次 TxPipeline 完成 4 次查询，单往返。任何 Redis 错误都返回 false——
// 限免是「少放行安全」的判定，宁可让读者多付一次也不能误放行。
func (f *FlashStore) IsInFlashFree(ctx context.Context, mediaType string, seriesID int64) bool {
	if f == nil || f.rdb == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	setKey := fmt.Sprintf(flashFreeSetKey, mediaType)
	member := strconv.FormatInt(seriesID, 10)

	pipe := f.rdb.Pipeline()
	allInSet := pipe.SIsMember(ctx, setKey, flashFreeAllMember)
	if seriesID <= 0 {
		if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
			return false
		}
		return allInSet.Val()
	}
	seriesInSet := pipe.SIsMember(ctx, setKey, member)
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return false
	}
	return allInSet.Val() || seriesInSet.Val()
}

// Refresh 按当前时间窗从 campaigns 表重建 Redis 缓存，返回参与限免的作品数。
//
// 预算熔断：max_budget_amount > 0 且 used_budget_amount >= max_budget_amount
// 的活动视为已熔断，不再计入限免（活动引擎在阶段 9 负责把状态改成
// circuit_broken，这里提前防御，避免活动超支期间继续免费放行）。
func (f *FlashStore) Refresh(ctx context.Context) (int, error) {
	if f == nil || f.db == nil {
		return 0, nil
	}
	var rows []struct {
		ID         int64  `gorm:"column:id"`
		RuleConfig []byte `gorm:"column:rule_config"`
	}
	err := f.db.WithContext(ctx).Raw(`
		SELECT id, rule_config FROM campaigns
		WHERE campaign_type = 'flash_free'
		  AND status = 'active'
		  AND start_at <= now()
		  AND end_at > now()
		  AND (max_budget_amount = 0 OR used_budget_amount < max_budget_amount)`).Scan(&rows).Error
	if err != nil {
		return 0, err
	}

	globals := map[string]bool{}   // media -> 全站限免
	series := map[string][]int64{} // media -> 参与限免的作品 id
	count := 0
	for _, row := range rows {
		scope, perr := ParseFlashScope(row.RuleConfig)
		if perr != nil {
			// 脏规则绝不能被当成「全站全媒体」放行（零值范围的语义），直接跳过。
			f.log.Warn("限免活动的 rule_config 非法，已跳过", "campaign_id", row.ID, "err", perr)
			continue
		}
		medias := scope.MediaTypes
		if len(medias) == 0 {
			medias = []string{"novel", "comic", "drama"}
		}
		for _, m := range medias {
			m = strings.TrimSpace(m)
			if m == "" {
				continue
			}
			if scope.Global() {
				globals[m] = true
				continue
			}
			series[m] = append(series[m], scope.SeriesIDs...)
			count += len(scope.SeriesIDs)
		}
	}

	if f.rdb != nil {
		f.writeCache(ctx, globals, series)
	}
	return count, nil
}

// writeCache 原子替换缓存：先 DEL 再重建。重建窗口内的判定失败方向是
// 「少放行」，这对付费墙是安全的一侧。
//
// 写入规范 Set：campaign:flash_free:{media}；全站时写入 "*" 哨兵。
func (f *FlashStore) writeCache(ctx context.Context, globals map[string]bool, series map[string][]int64) {
	pipe := f.rdb.Pipeline()
	medias := []string{"novel", "comic", "drama"}
	setKeys := make([]string, 0, len(medias))
	for _, m := range medias {
		setKeys = append(setKeys, fmt.Sprintf(flashFreeSetKey, m))
	}
	pipe.Del(ctx, setKeys...)

	for m := range globals {
		setKey := fmt.Sprintf(flashFreeSetKey, m)
		pipe.SAdd(ctx, setKey, flashFreeAllMember)
		pipe.Expire(ctx, setKey, flashFreeTTL)
	}
	for m, ids := range series {
		setKey := fmt.Sprintf(flashFreeSetKey, m)
		members := make([]any, 0, len(ids))
		for _, id := range ids {
			members = append(members, strconv.FormatInt(id, 10))
		}
		if len(members) == 0 {
			continue
		}
		pipe.SAdd(ctx, setKey, members...)
		pipe.Expire(ctx, setKey, flashFreeTTL)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		f.log.Warn("写限免缓存失败", "err", err)
	}
}
