package task

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
)

// Mechanic 是通用任务机制。
//
// 它不持有任何可变状态：每次处理事件/求值时都从活动 rule_config 重新解析
// 配置，因此热发布新配置无需重建机制实例。
type Mechanic struct{}

// New 构造通用任务机制。
func New() *Mechanic { return &Mechanic{} }

// Type 返回机制稳定标识，与 campaigns.campaign_type = "task" 对齐。
func (m *Mechanic) Type() string { return campaign.TypeTask }

// Meta 返回后台渲染类型选择与规则表单所需的元数据。
func (m *Mechanic) Meta() campaign.MechanicMeta {
	return campaign.MechanicMeta{
		Type:         campaign.TypeTask,
		Name:         "通用任务",
		Description:  "每日阅读 / 时长 / 累计任务",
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

// OnEvent 把业务事件换算成进度增量。
//
// 仅当事件主题等于配置的 metric.event、且事件属性满足 metric.filter 时才计入；
// 增量优先取 props.delta，其次 props.effective_seconds，否则记 1。
func (m *Mechanic) OnEvent(ctx context.Context, env *campaign.Env, c *campaign.Campaign, e campaign.Event) ([]campaign.ProgressDelta, error) {
	cfg, err := ParseConfig(c.RuleConfig)
	if err != nil {
		return nil, err
	}
	if cfg.Metric.Event != "" && e.Topic != cfg.Metric.Event {
		return nil, nil
	}
	if !matchFilter(cfg.Metric.Filter, e.Props) {
		return nil, nil
	}

	var delta int64
	switch cfg.Metric.Aggregate {
	case AggregateCount:
		delta = 1
	case AggregateMax:
		// ProgressDelta 目前只表达「增量」，进度存储按 sum 累加，无法表达取最大值。
		// 这里先把 max 当作 sum 近似累加；后续可扩展 ProgressDelta.Mode，
		// 交由进度存储在写入时改用 Set（取最大值）而非 Add。
		delta = eventDelta(e.Props)
	default: // sum
		delta = eventDelta(e.Props)
	}

	return []campaign.ProgressDelta{{MetricKey: cfg.Metric.Key, Delta: delta}}, nil
}

// Evaluate 计算某用户在当前周期已达标的档位节点列表。
func (m *Mechanic) Evaluate(ctx context.Context, env *campaign.Env, c *campaign.Campaign, userID int64, cycleKey string) ([]campaign.ClaimNode, error) {
	cfg, err := ParseConfig(c.RuleConfig)
	if err != nil {
		return nil, err
	}
	if env == nil || env.Progress == nil {
		return nil, fmt.Errorf("task 机制求值缺少进度存储")
	}
	values, err := env.Progress.Snapshot(ctx, c.ID, userID, cycleKey)
	if err != nil {
		return nil, err
	}
	progress := values[cfg.Metric.Key]

	all, err := m.Nodes(c)
	if err != nil {
		return nil, err
	}
	nodes := make([]campaign.ClaimNode, 0, len(all))
	for _, n := range all {
		if progress >= n.Target {
			nodes = append(nodes, n)
		}
	}
	return nodes, nil
}

// Nodes 返回机制配置的全部档位节点（不论是否达标），供详情页展示完整档位。
func (m *Mechanic) Nodes(c *campaign.Campaign) ([]campaign.ClaimNode, error) {
	cfg, err := ParseConfig(c.RuleConfig)
	if err != nil {
		return nil, err
	}
	nodes := make([]campaign.ClaimNode, 0, len(cfg.Tiers))
	for _, tier := range cfg.Tiers {
		nodes = append(nodes, campaign.ClaimNode{
			Key:    tier.Key,
			Target: tier.Target,
			Reward: tier.Reward,
			Meta:   map[string]any{"metric": cfg.Metric.Key},
		})
	}
	return nodes, nil
}

// 编译期断言：task 机制提供全量档位来源。
var _ campaign.NodeSource = (*Mechanic)(nil)

// eventDelta 从事件属性中解析本次进度增量。
//
// 优先 props.delta，其次 props.effective_seconds，都没有则计 1。
func eventDelta(props map[string]any) int64 {
	if props != nil {
		if v, ok := props["delta"]; ok {
			if n, ok := toInt64(v); ok {
				return n
			}
		}
		if v, ok := props["effective_seconds"]; ok {
			if n, ok := toInt64(v); ok {
				return n
			}
		}
	}
	return 1
}

// matchFilter 判断事件是否满足过滤条件：filter 中每个键值都需与事件属性一致。
//
// 比较时统一转成字符串，兼容「JSON 数字解出 float64、事件里是 int64」这类
// 类型差异；filter 为空表示不过滤。
func matchFilter(filter map[string]any, props map[string]any) bool {
	for k, want := range filter {
		got, ok := props[k]
		if !ok {
			return false
		}
		if toString(got) != toString(want) {
			return false
		}
	}
	return true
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

// toString 把标量值转成字符串用于过滤比较，数字优先用整数形式表示。
func toString(v any) string {
	switch n := v.(type) {
	case string:
		return n
	case bool:
		return strconv.FormatBool(n)
	case int:
		return strconv.Itoa(n)
	case int32:
		return strconv.FormatInt(int64(n), 10)
	case int64:
		return strconv.FormatInt(n, 10)
	case float32:
		return strconv.FormatFloat(float64(n), 'f', -1, 32)
	case float64:
		if n == float64(int64(n)) {
			return strconv.FormatInt(int64(n), 10)
		}
		return strconv.FormatFloat(n, 'f', -1, 64)
	case json.Number:
		return n.String()
	default:
		return fmt.Sprint(v)
	}
}

// configSchemaJSON 是 task 机制的规则配置 JSON Schema，供后台 Schema 驱动表单渲染。
const configSchemaJSON = `{
  "type": "object",
  "title": "通用任务",
  "required": ["metric", "tiers"],
  "properties": {
    "metric": {
      "type": "object",
      "title": "进度指标",
      "properties": {
        "key": {"type": "string", "title": "指标键", "default": "read_seconds"},
        "event": {"type": "string", "title": "事件主题", "default": "reading.heartbeat"},
        "aggregate": {"type": "string", "title": "聚合方式", "enum": ["sum", "count", "max"], "default": "sum"},
        "filter": {"type": "object", "title": "事件过滤", "additionalProperties": true},
        "daily_cap": {"type": "integer", "title": "单日上限", "minimum": 0}
      }
    },
    "cycle": {
      "type": "object",
      "title": "周期",
      "properties": {
        "kind": {"type": "string", "title": "周期类型", "enum": ["once", "daily", "weekly", "monthly"], "default": "daily"},
        "timezone": {"type": "string", "title": "时区"}
      }
    },
    "tiers": {
      "type": "array",
      "title": "档位",
      "minItems": 1,
      "items": {
        "type": "object",
        "required": ["key", "target", "reward"],
        "properties": {
          "key": {"type": "string", "title": "档位键"},
          "target": {"type": "integer", "title": "目标值", "minimum": 1},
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
