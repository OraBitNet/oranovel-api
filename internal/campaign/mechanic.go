package campaign

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/ledger"
)

// MechanicMeta 是活动机制对外暴露的元数据。
//
// 后台据此渲染类型选择与 Schema 驱动的规则编辑器：ConfigSchema / UISchema
// 是机制的 JSON Schema，前端按字段生成表单，无需为每种玩法硬编码界面。
type MechanicMeta struct {
	Type         string          `json:"type"`
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	ConfigSchema json.RawMessage `json:"config_schema"`
	UISchema     json.RawMessage `json:"ui_schema"`
}

// Event 是投递给机制的业务事件。
//
// Key 是幂等键：同一业务事件重复投递时，进度只累加一次。
type Event struct {
	Key        string         `json:"key"`
	Topic      string         `json:"topic"`
	UserID     int64          `json:"user_id"`
	OccurredAt time.Time      `json:"occurred_at"`
	Props      map[string]any `json:"props"`
}

// ProgressDelta 是事件对某个指标产生的增量。
type ProgressDelta struct {
	MetricKey string `json:"metric_key"`
	Delta     int64  `json:"delta"`
}

// ClaimNode 是 Evaluate 产出的一个可领取节点（档位）。
type ClaimNode struct {
	Key    string         `json:"key"`
	Target int64          `json:"target"`
	Reward RewardSpec     `json:"reward"`
	Meta   map[string]any `json:"meta,omitempty"`
}

// Env 是机制执行时注入的运行时环境。
type Env struct {
	DB       *gorm.DB
	Redis    *redis.Client
	Now      func() time.Time
	Loc      *time.Location
	Progress ProgressStore
	Rewards  *RewardRegistry
	Ledger   *ledger.Service
	Log      *slog.Logger
}

// Mechanic 是活动机制插件接口。
//
// 新增一种玩法只需实现该接口并在装配层 Register 到 Registry，引擎内核
// （service.go / claim.go）无需新增任何类型分支。
type Mechanic interface {
	// Type 返回机制的稳定标识，与 campaigns.campaign_type 对齐。
	Type() string
	// Meta 返回机制的展示元数据与配置 Schema。
	Meta() MechanicMeta
	// Validate 校验并归一化 rule_config，返回归一化后的配置。
	Validate(raw json.RawMessage) (json.RawMessage, error)
	// OnEvent 处理业务事件，返回各指标进度增量。
	OnEvent(ctx context.Context, env *Env, c *Campaign, e Event) ([]ProgressDelta, error)
	// Evaluate 计算某用户在当前周期可领取的节点列表。
	Evaluate(ctx context.Context, env *Env, c *Campaign, userID int64, cycleKey string) ([]ClaimNode, error)
}

// ProgressStore 是通用进度存储接口，由 Task 3 实现。
//
// 以 (campaign_id, user_id, metric_key, cycle_key) 为唯一键累计进度；
// eventKey 用于幂等，occurredAt 记录事件发生时间。
type ProgressStore interface {
	Add(ctx context.Context, tx *gorm.DB, campaignID, userID int64, metricKey, cycleKey string, delta int64, eventKey string, occurredAt time.Time) error
	Set(ctx context.Context, tx *gorm.DB, campaignID, userID int64, metricKey, cycleKey string, value int64, eventKey string, occurredAt time.Time) error
	Get(ctx context.Context, campaignID, userID int64, metricKey, cycleKey string) (int64, error)
	Snapshot(ctx context.Context, campaignID, userID int64, cycleKey string) (map[string]int64, error)
}
