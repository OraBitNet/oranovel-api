// Package campaign 实现带预算熔断与防挂机校验的活动增长引擎。
//
// 三类活动：
//   - reader_task：每日阅读宝箱（读满 5/30/60/120 分钟领限时赠币）；
//   - writing_contest：主题征文 + 连续日更全勤奖；
//   - flash_free：限时免费（Redis 缓存由 paywall.FlashStore 维护）。
//
// 核心不变量：
//   - 任何一次发奖都必须先在同一事务里用 CAS 占用预算（budget.go），
//     额度不足立即熔断活动，绝不超发；
//   - 发币本身走 ledger.GrantBonusCoins，幂等键由 (活动, 用户, 档位, 周期)
//     派生，重试不会重复发币；
//   - 阅读心跳只写 Redis，不碰 PostgreSQL（铁律 6）。
//
// 模块边界（铁律 5）：本包不 import 任何 internal/module/*；对小说阅读
// 统计与赛马配额的依赖通过本包内声明的接口注入。
package campaign

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// 活动状态，与 campaigns.status 对齐。
const (
	StatusDraft         = "draft"
	StatusActive        = "active"
	StatusPaused        = "paused"
	StatusCircuitBroken = "circuit_broken"
	StatusEnded         = "ended"
)

// 活动类型，与 campaigns.campaign_type 对齐。
const (
	// TypeTask 是通用任务机制（原每日阅读宝箱等按类型硬编码的活动收敛于此）。
	TypeTask = "task"
	// TypeReaderTask 已废弃，仅为兼容历史数据与既有测试保留；新代码一律使用
	// TypeTask，迁移 00025 会把库内 reader_task 更新为 task。
	TypeReaderTask     = "reader_task"
	TypeWritingContest = "writing_contest"
	TypeFlashFree      = "flash_free"
	TypeRechargePromo  = "recharge_promo"
)

// 领奖状态，与 user_campaign_claims.status 对齐。
//
// grant_pending 是阶段 9 新增的中间态：额度已经占用但发币还没成功。
// 它让「先占额度、后发币」成为可恢复的两阶段流程——失败方向永远是少发，
// 绝不会因为账本写失败而把额度退回去造成超发。
const (
	ClaimInProgress   = "in_progress"
	ClaimClaimable    = "claimable"
	ClaimClaimed      = "claimed"
	ClaimGrantPending = "grant_pending"
)

// DefaultChestCode 是内置阅读宝箱的活动 code（迁移种子同值）。
const DefaultChestCode = "daily_read_chest"

// Campaign 对应 campaigns 表。
type Campaign struct {
	ID               int64           `gorm:"column:id;primaryKey" json:"id"`
	Code             string          `gorm:"column:code" json:"code"`
	Title            string          `gorm:"column:title" json:"title"`
	CampaignType     string          `gorm:"column:campaign_type" json:"campaign_type"`
	Status           string          `gorm:"column:status" json:"status"`
	StartAt          time.Time       `gorm:"column:start_at" json:"start_at"`
	EndAt            time.Time       `gorm:"column:end_at" json:"end_at"`
	MaxBudgetAmount  int64           `gorm:"column:max_budget_amount" json:"max_budget_amount"`
	UsedBudgetAmount int64           `gorm:"column:used_budget_amount" json:"used_budget_amount"`
	TriggerEvent     string          `gorm:"column:trigger_event" json:"trigger_event"`
	RuleConfig       json.RawMessage `gorm:"column:rule_config;type:jsonb" json:"rule_config"`
	LuaScriptPath    string          `gorm:"column:lua_script_path" json:"lua_script_path"`
	UIConfig         json.RawMessage `gorm:"column:ui_config;type:jsonb" json:"ui_config"`
	Version          int32           `gorm:"column:version" json:"version"`
	PublishedAt      *time.Time      `gorm:"column:published_at" json:"published_at"`
	CreatedAt        time.Time       `gorm:"column:created_at" json:"created_at"`
	UpdatedAt        time.Time       `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (Campaign) TableName() string { return "campaigns" }

// Claim 对应 user_campaign_claims 表。
type Claim struct {
	ID             int64           `gorm:"column:id;primaryKey" json:"id"`
	CampaignID     int64           `gorm:"column:campaign_id" json:"campaign_id"`
	UserID         int64           `gorm:"column:user_id" json:"user_id"`
	TierKey        string          `gorm:"column:tier_key" json:"tier_key"`
	CycleKey       string          `gorm:"column:cycle_key" json:"cycle_key"`
	ProgressVal    int64           `gorm:"column:progress_val" json:"progress_val"`
	TargetVal      int64           `gorm:"column:target_val" json:"target_val"`
	Status         string          `gorm:"column:status" json:"status"`
	RewardSnapshot json.RawMessage `gorm:"column:reward_snapshot;type:jsonb" json:"reward_snapshot"`
	LedgerOpKey    string          `gorm:"column:ledger_op_key" json:"ledger_op_key"`
	GrantRef       string          `gorm:"column:grant_ref" json:"grant_ref"`
	ClaimedAt      *time.Time      `gorm:"column:claimed_at" json:"claimed_at"`
	UpdatedAt      time.Time       `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (Claim) TableName() string { return "user_campaign_claims" }

// Progress 对应 user_campaign_progress 表：按
// (campaign_id, user_id, metric_key, cycle_key) 唯一存储累计值与连签数，
// 是活动引擎通用进度的持久化快照，多指标任务各自成行、互不影响。
type Progress struct {
	ID          int64      `gorm:"column:id;primaryKey" json:"id"`
	CampaignID  int64      `gorm:"column:campaign_id" json:"campaign_id"`
	UserID      int64      `gorm:"column:user_id" json:"user_id"`
	MetricKey   string     `gorm:"column:metric_key" json:"metric_key"`
	CycleKey    string     `gorm:"column:cycle_key" json:"cycle_key"`
	Value       int64      `gorm:"column:value" json:"value"`
	Streak      int64      `gorm:"column:streak" json:"streak"`
	LastEventAt *time.Time `gorm:"column:last_event_at" json:"last_event_at"`
	UpdatedAt   time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (Progress) TableName() string { return "user_campaign_progress" }

// EventLedger 对应 campaign_event_ledger 表：以 event_key 主键保证同一业务事件
// 只被计入一次，供进度幂等与定期清理。
type EventLedger struct {
	EventKey   string    `gorm:"column:event_key;primaryKey" json:"event_key"`
	CampaignID int64     `gorm:"column:campaign_id" json:"campaign_id"`
	UserID     int64     `gorm:"column:user_id" json:"user_id"`
	MetricKey  string    `gorm:"column:metric_key" json:"metric_key"`
	Delta      int64     `gorm:"column:delta" json:"delta"`
	OccurredAt time.Time `gorm:"column:occurred_at" json:"occurred_at"`
	CreatedAt  time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (EventLedger) TableName() string { return "campaign_event_ledger" }

// Checkin 对应 user_campaign_checkins 表：按
// (campaign_id, user_id, checkin_date) 唯一记录每日签到与连签天数，供签到日历展示。
type Checkin struct {
	ID          int64     `gorm:"column:id;primaryKey" json:"id"`
	CampaignID  int64     `gorm:"column:campaign_id" json:"campaign_id"`
	UserID      int64     `gorm:"column:user_id" json:"user_id"`
	CheckinDate time.Time `gorm:"column:checkin_date;type:date" json:"checkin_date"`
	StreakDays  int       `gorm:"column:streak_days" json:"streak_days"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Checkin) TableName() string { return "user_campaign_checkins" }

// ContestEntry 对应 novel_contest_entries 表。
type ContestEntry struct {
	ID             int64     `gorm:"column:id;primaryKey" json:"id"`
	CampaignID     int64     `gorm:"column:campaign_id" json:"campaign_id"`
	BookID         int64     `gorm:"column:book_id" json:"book_id"`
	AuthorID       int64     `gorm:"column:author_id" json:"author_id"`
	ContestTrack   string    `gorm:"column:contest_track" json:"contest_track"`
	ValidWords     int       `gorm:"column:valid_words_added" json:"valid_words_added"`
	StreakDays     int       `gorm:"column:streak_days" json:"streak_days"`
	LastUpdateDate string    `gorm:"column:last_update_date" json:"last_update_date"`
	VotesReceived  int       `gorm:"column:votes_received" json:"votes_received"`
	ContestScore   string    `gorm:"column:contest_score" json:"contest_score"`
	EnrolledAt     time.Time `gorm:"column:enrolled_at" json:"enrolled_at"`
}

// TableName 固定表名。
func (ContestEntry) TableName() string { return "novel_contest_entries" }

// Tier 是阅读宝箱的一档（来自 rule_config.tiers）。
type Tier struct {
	Key        string `json:"key"`
	Minutes    int    `json:"minutes"`
	Coins      int64  `json:"coins"`
	ExpireDays int    `json:"expire_days"`
}

// TargetSeconds 返回该档位的目标秒数。
func (t Tier) TargetSeconds() int64 { return int64(t.Minutes) * 60 }

// UnmarshalJSON 让 Tier 同时兼容两种 rule_config 结构：
//   - 旧版阅读宝箱：{"key","minutes","coins","expire_days"}
//   - 新 task schema：{"key","target","reward":{"type","coins","expire_days"}}
//
// 新结构缺 minutes/coins/expire_days 时从 target(秒) 与 reward 反推，
// 保证迁移 00025 把 rule_config 转成新 schema 后，旧的宝箱 / 心跳 / 领取
// 读取路径（都经 RuleConfig）仍能正常工作；旧结构则原样解析，行为不变。
func (t *Tier) UnmarshalJSON(data []byte) error {
	var raw struct {
		Key        string `json:"key"`
		Minutes    int    `json:"minutes"`
		Coins      int64  `json:"coins"`
		ExpireDays int    `json:"expire_days"`
		Target     int64  `json:"target"`
		Reward     struct {
			Coins      int64 `json:"coins"`
			ExpireDays int   `json:"expire_days"`
		} `json:"reward"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	t.Key = raw.Key
	t.Minutes = raw.Minutes
	t.Coins = raw.Coins
	t.ExpireDays = raw.ExpireDays
	if t.Minutes == 0 && raw.Target > 0 {
		// 向上取整到分钟，避免 301 秒这类边界被截断成不足的档位。
		t.Minutes = int((raw.Target + 59) / 60)
	}
	if t.Coins == 0 && raw.Reward.Coins > 0 {
		t.Coins = raw.Reward.Coins
	}
	if t.ExpireDays == 0 && raw.Reward.ExpireDays > 0 {
		t.ExpireDays = raw.Reward.ExpireDays
	}
	return nil
}

// Tiers 是宝箱档位集合，按分钟升序。
type Tiers []Tier

// Find 按 key 查找档位。
func (ts Tiers) Find(key string) (Tier, bool) {
	for _, t := range ts {
		if t.Key == key {
			return t, true
		}
	}
	return Tier{}, false
}

// RuleConfig 是 campaigns.rule_config 的强类型视图。
//
// 只解析阶段 9 用到的字段；未知字段由 encoding/json 忽略，便于后续扩展
// （例如限免活动只关心 media_types / series_ids）。
type RuleConfig struct {
	Tiers []Tier `json:"tiers"`
	// FullStreakDays 是征文的连续日更天数（默认 30）。
	FullStreakDays int `json:"full_streak_days"`
	// MinWordsPerDay 是「日更达标」的最少过审字数（默认 4000）。
	MinWordsPerDay int `json:"min_words_per_day"`
	// StreakReward 是连续达标奖励。
	StreakReward StreakReward `json:"streak_reward"`
	// MediaTypes / SeriesIDs 供限免活动复用（见 paywall.FlashScope）。
	MediaTypes []string `json:"media_types"`
	SeriesIDs  []int64  `json:"series_ids"`
}

// StreakReward 是征文全勤奖的奖励形态。
//
//	type = "bonus"    发放赠币（coins 必填）；
//	type = "exposure" 发放赛马池曝光流量券（quota 必填）。
type StreakReward struct {
	Type       string `json:"type"`
	Coins      int64  `json:"coins"`
	Quota      int    `json:"quota"`
	ExpireDays int    `json:"expire_days"`
}

// 默认值：与产品约定一致（满 4000 字 / 连续 30 天）。
const (
	defaultFullStreakDays = 30
	defaultMinWordsPerDay = 4000
)

// ParseRuleConfig 解析活动规则。
//
// 解析失败必须返回错误：把脏 JSON 当成零值会让「无限发奖」或「每天 0 字
// 也算达标」这类事故静默上线，宁可让活动停摆也不放行。
func ParseRuleConfig(raw json.RawMessage) (RuleConfig, error) {
	var rc RuleConfig
	if len(strings.TrimSpace(string(raw))) == 0 {
		return rc, nil
	}
	if err := json.Unmarshal(raw, &rc); err != nil {
		return RuleConfig{}, fmt.Errorf("解析活动规则失败: %w", err)
	}
	sort.SliceStable(rc.Tiers, func(i, j int) bool {
		return rc.Tiers[i].Minutes < rc.Tiers[j].Minutes
	})
	return rc, nil
}

// Normalize 补齐默认值并做基本校验。
func (rc RuleConfig) Normalize() (RuleConfig, error) {
	if rc.FullStreakDays <= 0 {
		rc.FullStreakDays = defaultFullStreakDays
	}
	if rc.MinWordsPerDay <= 0 {
		rc.MinWordsPerDay = defaultMinWordsPerDay
	}
	for i := range rc.Tiers {
		t := &rc.Tiers[i]
		if t.Key == "" {
			return rc, fmt.Errorf("宝箱档位缺少 key（第 %d 档）", i+1)
		}
		if t.Minutes <= 0 || t.Minutes > 24*60 {
			return rc, fmt.Errorf("宝箱档位 %s 的分钟数非法: %d", t.Key, t.Minutes)
		}
		if t.Coins <= 0 {
			return rc, fmt.Errorf("宝箱档位 %s 的赠币数必须为正", t.Key)
		}
		if t.ExpireDays <= 0 {
			t.ExpireDays = 7
		}
	}
	return rc, nil
}

// TierViews 返回档位 + 用户当前进度（前台宝箱进度条用）。
type TierView struct {
	Key        string `json:"key"`
	Minutes    int    `json:"minutes"`
	Coins      int64  `json:"coins"`
	ExpireDays int    `json:"expire_days"`
	Target     int64  `json:"target_seconds"`
	Progress   int64  `json:"progress_seconds"`
	Status     string `json:"status"`
	// AmountText 是赠币数的展示文本（书币整数，不需要小数）。
	AmountText string `json:"amount_text"`
}
