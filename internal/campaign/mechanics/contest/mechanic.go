package contest

import (
	"context"
	"encoding/json"
	"fmt"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
)

// Mechanic 是征文活动机制。
//
// 它不持有任何可变状态：每次都从活动 rule_config 重新解析配置，因此热发布
// 新配置无需重建机制实例。征文奖励由后台每日扫描发放，不消费实时事件，也不
// 走用户领取节点，故 OnEvent / Evaluate 均为空实现。
type Mechanic struct{}

// New 构造征文活动机制。
func New() *Mechanic { return &Mechanic{} }

// 编译期断言：Mechanic 必须实现 campaign.Mechanic。
var _ campaign.Mechanic = (*Mechanic)(nil)

// Type 返回机制稳定标识，与 campaigns.campaign_type = "writing_contest" 对齐。
func (m *Mechanic) Type() string { return campaign.TypeWritingContest }

// Meta 返回后台渲染类型选择与规则表单所需的元数据。
func (m *Mechanic) Meta() campaign.MechanicMeta {
	return campaign.MechanicMeta{
		Type:         campaign.TypeWritingContest,
		Name:         "征文活动",
		Description:  "主题征文与连续日更全勤",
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
	_, normalized, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	return normalized, nil
}

// OnEvent 不消费实时事件：征文由每日扫描驱动，返回 nil。
func (m *Mechanic) OnEvent(_ context.Context, _ *campaign.Env, _ *campaign.Campaign, _ campaign.Event) ([]campaign.ProgressDelta, error) {
	return nil, nil
}

// Evaluate 不产出用户领取节点：征文奖励由后台扫描发放，返回 nil,nil。
func (m *Mechanic) Evaluate(_ context.Context, _ *campaign.Env, _ *campaign.Campaign, _ int64, _ string) ([]campaign.ClaimNode, error) {
	return nil, nil
}

// ReadConfig 从活动读取并归一化征文配置。
func ReadConfig(c *campaign.Campaign) (Config, error) {
	if c == nil {
		return Config{}, fmt.Errorf("活动为空")
	}
	return ParseConfig(c.RuleConfig)
}

// configSchemaJSON 是征文机制的规则配置 JSON Schema，供后台 Schema 驱动表单渲染。
const configSchemaJSON = `{
  "type": "object",
  "title": "征文活动",
  "properties": {
    "min_words_per_day": {"type": "integer", "title": "每日最少过审字数", "default": 4000, "minimum": 1},
    "full_streak_days": {"type": "integer", "title": "全勤所需连续天数", "default": 30, "minimum": 1},
    "streak_reward": {
      "type": "object",
      "title": "全勤奖励",
      "properties": {
        "type": {"type": "string", "title": "奖励类型", "enum": ["bonus", "exposure"]},
        "coins": {"type": "integer", "title": "赠币数（bonus 必填）", "minimum": 0},
        "quota": {"type": "integer", "title": "曝光配额（exposure 必填）", "minimum": 0},
        "expire_days": {"type": "integer", "title": "有效天数", "minimum": 0}
      }
    },
    "tracks": {
      "type": "array",
      "title": "征文赛道",
      "items": {"type": "string"}
    }
  }
}`
