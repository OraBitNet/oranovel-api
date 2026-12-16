package checkin

import (
	"context"
	"encoding/json"
	"fmt"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
)

// 机制标识、事件主题与指标键。
const (
	// mechanicType 是签到机制的稳定标识，与 campaigns.campaign_type = "checkin" 对齐。
	mechanicType = "checkin"
	// topicCheckinCompleted 是签到完成事件主题。
	topicCheckinCompleted = "checkin.completed"
	// metricCheckinDays 是签到天数进度指标键。
	metricCheckinDays = "checkin_days"
	// nodeDaily 是每日签到奖励节点的键。
	nodeDaily = "daily"
)

// Mechanic 是每日签到机制，无可变状态：每次处理事件/求值时都从活动
// rule_config 重新解析配置，因此热发布新配置无需重建机制实例。
type Mechanic struct{}

// New 构造每日签到机制。
func New() *Mechanic { return &Mechanic{} }

// Type 返回机制稳定标识，与 campaigns.campaign_type = "checkin" 对齐。
func (m *Mechanic) Type() string { return mechanicType }

// Meta 返回后台渲染类型选择与规则表单所需的元数据。
func (m *Mechanic) Meta() campaign.MechanicMeta {
	return campaign.MechanicMeta{
		Type:         mechanicType,
		Name:         "每日签到",
		Description:  "每日签到与连签奖励",
		ConfigSchema: json.RawMessage(configSchemaJSON),
		UISchema:     json.RawMessage("{}"),
	}
}

// Validate 校验并归一化 rule_config，返回补齐默认值后的 JSON。
func (m *Mechanic) Validate(raw json.RawMessage) (json.RawMessage, error) {
	cfg, err := ParseConfig(raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(cfg)
}

// OnEvent 把签到完成事件换算成进度增量。
//
// 仅处理 checkin.completed 主题：增量取 props.delta，缺省计 1；其余主题忽略。
func (m *Mechanic) OnEvent(ctx context.Context, env *campaign.Env, c *campaign.Campaign, e campaign.Event) ([]campaign.ProgressDelta, error) {
	if e.Topic != topicCheckinCompleted {
		return nil, nil
	}
	delta := int64(1)
	if e.Props != nil {
		if v, ok := e.Props["delta"]; ok {
			if n, ok := toInt64(v); ok {
				delta = n
			}
		}
	}
	return []campaign.ProgressDelta{{MetricKey: metricCheckinDays, Delta: delta}}, nil
}

// Evaluate 计算某用户当前可领取的签到奖励节点。
//
// 连签天数以 user_campaign_checkins 最新一行为准；节点：
//   - daily：连签 >=1 即可领取每日奖励；
//   - streak_{days}：连签 >= 里程碑天数时解锁对应奖励。
func (m *Mechanic) Evaluate(ctx context.Context, env *campaign.Env, c *campaign.Campaign, userID int64, cycleKey string) ([]campaign.ClaimNode, error) {
	cfg, err := ParseConfig(c.RuleConfig)
	if err != nil {
		return nil, err
	}
	streak, err := m.currentStreak(ctx, env, c, userID)
	if err != nil {
		return nil, err
	}
	return buildNodes(cfg, streak), nil
}

// buildNodes 按当前连签天数产出可领取节点：daily 目标为 1，连签里程碑按天数。
func buildNodes(cfg Config, streak int) []campaign.ClaimNode {
	nodes := make([]campaign.ClaimNode, 0, len(cfg.Streak)+1)
	if streak >= 1 {
		nodes = append(nodes, campaign.ClaimNode{
			Key:    nodeDaily,
			Target: 1,
			Reward: cfg.DailyReward,
		})
	}
	for _, sr := range cfg.Streak {
		if streak >= sr.Days {
			nodes = append(nodes, campaign.ClaimNode{
				Key:    fmt.Sprintf("streak_%d", sr.Days),
				Target: int64(sr.Days),
				Reward: sr.Reward,
			})
		}
	}
	return nodes
}

// Nodes 返回签到机制配置的全部档位节点（daily + 所有连签里程碑，不论是否已达成）。
//
// 供详情页展示完整档位；Evaluate 仍按当前连签天数过滤。
func (m *Mechanic) Nodes(c *campaign.Campaign) ([]campaign.ClaimNode, error) {
	cfg, err := ParseConfig(c.RuleConfig)
	if err != nil {
		return nil, err
	}
	nodes := make([]campaign.ClaimNode, 0, len(cfg.Streak)+1)
	nodes = append(nodes, campaign.ClaimNode{
		Key:    nodeDaily,
		Target: 1,
		Reward: cfg.DailyReward,
		Meta:   map[string]any{"metric": metricCheckinDays},
	})
	for _, sr := range cfg.Streak {
		nodes = append(nodes, campaign.ClaimNode{
			Key:    fmt.Sprintf("streak_%d", sr.Days),
			Target: int64(sr.Days),
			Reward: sr.Reward,
			Meta:   map[string]any{"metric": metricCheckinDays},
		})
	}
	return nodes, nil
}

// 编译期断言：签到机制提供全量档位来源。
var _ campaign.NodeSource = (*Mechanic)(nil)

// currentStreak 读取用户当前连签天数。
//
// 优先以 user_campaign_checkins 为权威来源；未装配 DB 时回落到进度快照的
// checkin_days（便于不依赖数据库做纯逻辑单测）。
func (m *Mechanic) currentStreak(ctx context.Context, env *campaign.Env, c *campaign.Campaign, userID int64) (int, error) {
	if env == nil {
		return 0, fmt.Errorf("checkin 机制求值缺少运行环境")
	}
	if env.DB != nil {
		return latestStreak(ctx, env.DB, c.ID, userID)
	}
	if env.Progress != nil {
		snap, err := env.Progress.Snapshot(ctx, c.ID, userID, "")
		if err != nil {
			return 0, err
		}
		return int(snap[metricCheckinDays]), nil
	}
	return 0, nil
}

// toInt64 把常见的数值类型统一转成 int64，无法识别时返回 false。
func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case int64:
		return n, true
	case float32:
		return int64(n), true
	case float64:
		return int64(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
	}
	return 0, false
}

// configSchemaJSON 是签到机制的规则配置 JSON Schema，供后台 Schema 驱动表单渲染。
const configSchemaJSON = `{
  "type": "object",
  "title": "每日签到",
  "required": ["daily_reward"],
  "properties": {
    "cycle": {
      "type": "object",
      "title": "周期",
      "properties": {
        "kind": {"type": "string", "title": "周期类型", "enum": ["daily"], "default": "daily"},
        "timezone": {"type": "string", "title": "时区"}
      }
    },
    "daily_reward": {
      "type": "object",
      "title": "每日签到奖励",
      "required": ["type"],
      "properties": {
        "type": {"type": "string", "title": "奖励类型", "enum": ["bonus_coins", "coupon", "exposure_quota", "badge", "external"]},
        "coins": {"type": "integer", "title": "赠币数", "minimum": 0},
        "expire_days": {"type": "integer", "title": "有效天数", "minimum": 0}
      }
    },
    "streak": {
      "type": "array",
      "title": "连签奖励",
      "items": {
        "type": "object",
        "required": ["days", "reward"],
        "properties": {
          "days": {"type": "integer", "title": "连签天数", "minimum": 1},
          "reward": {
            "type": "object",
            "title": "奖励",
            "required": ["type"],
            "properties": {
              "type": {"type": "string", "title": "奖励类型", "enum": ["bonus_coins", "coupon", "exposure_quota", "badge", "external"]}
            }
          }
        }
      }
    }
  }
}`
