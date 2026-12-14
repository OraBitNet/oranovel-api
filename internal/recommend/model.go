// Package recommend 实现番茄式四级流量池赛马推荐引擎。
//
// 分层（与 CLAUDE.md 铁律 4/6 对齐）：
//   - 章节发布事件 → 自动入池 L1（3 万字门槛，ON CONFLICT 保证幂等）；
//   - 区块渲染只读 Redis 候选快照 + 写 Redis 计数缓冲，**热路径零 PostgreSQL 写**；
//   - Asynq 每分钟把曝光/点击缓冲批量 UPSERT 回 content_recommend_pools，
//     配额扣减在 SQL 层做原子条件更新，不存在「先查后改」；
//   - 每 6 小时的赛马评估按 HorseScore 公式重算并晋级/降级。
//
// 模块边界：本包是核心服务，允许被 internal/module/* 使用，但自己
// **绝不 import 任何 internal/module/***（铁律 5）。跨包协作只走
// internal/event 与 internal/contract。
package recommend

import "time"

// 流量池等级。0 表示未入池（已离池但保留统计行）。
const (
	PoolNone int16 = 0
	PoolL1   int16 = 1 // 试水池
	PoolL2   int16 = 2 // 潜力池
	PoolL3   int16 = 3 // 频道主推
	PoolL4   int16 = 4 // 全站封神
)

// 各等级的曝光配额。计划书给了 L1/L2/L3，L4 取比 L3 高一个数量级的值。
const (
	QuotaL1 = 1000
	QuotaL2 = 5000
	QuotaL3 = 20000
	QuotaL4 = 50000
)

// QuotaForLevel 返回等级对应的配额；非池等级返回 0。
func QuotaForLevel(level int16) int {
	switch level {
	case PoolL1:
		return QuotaL1
	case PoolL2:
		return QuotaL2
	case PoolL3:
		return QuotaL3
	case PoolL4:
		return QuotaL4
	}
	return 0
}

// MinPoolWords 是自动入池的字数门槛（3 万字）。
const MinPoolWords = 30000

// stalenessThresholdDays 是判定的「断更」天数：超过即降级。
const stalenessThresholdDays = 3

// Pool 对应 content_recommend_pools 一行。
//
// NUMERIC 列一律用 string 承载（铁律 1：绝不经过 float64）。
// 表本身没有 updated_at，因此结构体刻意不声明该字段。
type Pool struct {
	ContentType        string    `gorm:"column:content_type;primaryKey" json:"content_type"`
	TargetID           int64     `gorm:"column:target_id;primaryKey" json:"target_id"`
	PoolLevel          int16     `gorm:"column:pool_level" json:"pool_level"`
	QuotaTotal         int       `gorm:"column:quota_total" json:"quota_total"`
	QuotaRemaining     int       `gorm:"column:quota_remaining" json:"quota_remaining"`
	ImpressionsCount   int64     `gorm:"column:impressions_count" json:"impressions_count"`
	ClicksCount        int64     `gorm:"column:clicks_count" json:"clicks_count"`
	CTRRate            string    `gorm:"column:ctr_rate" json:"ctr_rate"`
	ReadThroughRate    string    `gorm:"column:read_through_rate" json:"read_through_rate"`
	Completion10ChRate string    `gorm:"column:completion_10ch_rate" json:"completion_10ch_rate"`
	BookmarkConvRate   string    `gorm:"column:bookmark_conv_rate" json:"bookmark_conv_rate"`
	PayConvRate        string    `gorm:"column:pay_conv_rate" json:"pay_conv_rate"`
	HorseScore         string    `gorm:"column:horse_score" json:"horse_score"`
	ManualBoostWeight  string    `gorm:"column:manual_boost_weight" json:"manual_boost_weight"`
	EnteredPoolAt      time.Time `gorm:"column:entered_pool_at" json:"entered_pool_at"`
	LastEvaluatedAt    time.Time `gorm:"column:last_evaluated_at" json:"last_evaluated_at"`
}

// TableName 固定表名。
func (Pool) TableName() string { return "content_recommend_pools" }

// TasteProfile 对应 user_taste_profiles。
type TasteProfile struct {
	UserID          int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	TagWeights      []byte    `gorm:"column:tag_weights;type:jsonb" json:"tag_weights"`
	CategoryWeights []byte    `gorm:"column:category_weights;type:jsonb" json:"category_weights"`
	DislikedItems   []byte    `gorm:"column:disliked_items;type:jsonb" json:"disliked_items"`
	UpdatedAt       time.Time `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (TasteProfile) TableName() string { return "user_taste_profiles" }

// Candidate 是抽池结果的一项。
type Candidate struct {
	BookID  int64
	ScoreBP int64 // horse_score 的万分位表示（scorescore*100）
	Level   int16
}

// PoolListItem 是后台流量池监控的展示行（池 + 作品元数据）。
type PoolListItem struct {
	ContentType        string     `gorm:"column:content_type" json:"content_type"`
	TargetID           int64      `gorm:"column:target_id" json:"target_id"`
	Title              string     `gorm:"column:title" json:"title"`
	AuthorID           int64      `gorm:"column:author_id" json:"author_id"`
	CoverURL           string     `gorm:"column:cover_url" json:"cover_url"`
	TotalWords         int64      `gorm:"column:total_words" json:"total_words"`
	LatestPublishAt    *time.Time `gorm:"column:latest_published_at" json:"latest_published_at"`
	PoolLevel          int16      `gorm:"column:pool_level" json:"pool_level"`
	QuotaTotal         int        `gorm:"column:quota_total" json:"quota_total"`
	QuotaRemaining     int        `gorm:"column:quota_remaining" json:"quota_remaining"`
	ImpressionsCount   int64      `gorm:"column:impressions_count" json:"impressions_count"`
	ClicksCount        int64      `gorm:"column:clicks_count" json:"clicks_count"`
	CTRRate            string     `gorm:"column:ctr_rate" json:"ctr_rate"`
	ReadThroughRate    string     `gorm:"column:read_through_rate" json:"read_through_rate"`
	Completion10ChRate string     `gorm:"column:completion_10ch_rate" json:"completion_10ch_rate"`
	BookmarkConvRate   string     `gorm:"column:bookmark_conv_rate" json:"bookmark_conv_rate"`
	PayConvRate        string     `gorm:"column:pay_conv_rate" json:"pay_conv_rate"`
	HorseScore         string     `gorm:"column:horse_score" json:"horse_score"`
	BoostBP            int64      `gorm:"column:boost_bp" json:"boost_bp"`
	EnteredPoolAt      time.Time  `gorm:"column:entered_pool_at" json:"entered_pool_at"`
	LastEvaluatedAt    time.Time  `gorm:"column:last_evaluated_at" json:"last_evaluated_at"`
}
