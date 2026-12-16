// Package flashfree 保留「限时免费」活动类型。
//
// 限免的判定与缓存由 paywall.FlashStore 维护，活动引擎只需承认该类型存在：
// 能通过配置校验、能出现在后台类型列表、能被发布，但不消费实时事件、也不
// 产出用户领取节点，故 OnEvent / Evaluate 均为空实现。
package flashfree

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
)

// mechanicType 是限时免费机制的稳定标识，与 campaigns.campaign_type = "flash_free" 对齐。
const mechanicType = "flash_free"

// Mechanic 是限时免费机制，无可变状态。
type Mechanic struct{}

// New 构造限时免费机制。
func New() *Mechanic { return &Mechanic{} }

// 编译期断言：Mechanic 必须实现 campaign.Mechanic。
var _ campaign.Mechanic = (*Mechanic)(nil)

// Type 返回机制稳定标识，与 campaigns.campaign_type = "flash_free" 对齐。
func (m *Mechanic) Type() string { return mechanicType }

// Meta 返回后台渲染类型选择与规则表单所需的元数据。
func (m *Mechanic) Meta() campaign.MechanicMeta {
	return campaign.MechanicMeta{
		Type:         mechanicType,
		Name:         "限时免费",
		Description:  "限时免费作品（缓存由限免模块维护）",
		ConfigSchema: json.RawMessage(configSchemaJSON),
		UISchema:     json.RawMessage("{}"),
	}
}

// Validate 接受任意合法 JSON；空配置返回 {}，非法 JSON 报错。
func (m *Mechanic) Validate(raw json.RawMessage) (json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("限时免费配置不是合法 JSON")
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, fmt.Errorf("解析限时免费配置失败: %w", err)
	}
	return json.RawMessage(buf.Bytes()), nil
}

// OnEvent 不消费实时事件，返回 nil。
func (m *Mechanic) OnEvent(_ context.Context, _ *campaign.Env, _ *campaign.Campaign, _ campaign.Event) ([]campaign.ProgressDelta, error) {
	return nil, nil
}

// Evaluate 不产出用户领取节点，返回 nil。
func (m *Mechanic) Evaluate(_ context.Context, _ *campaign.Env, _ *campaign.Campaign, _ int64, _ string) ([]campaign.ClaimNode, error) {
	return nil, nil
}

// configSchemaJSON 是限时免费机制的规则配置 JSON Schema。
const configSchemaJSON = `{
  "type": "object",
  "title": "限时免费",
  "properties": {
    "media_types": {"type": "array", "title": "媒体类型", "items": {"type": "string"}},
    "series_ids": {"type": "array", "title": "作品 ID", "items": {"type": "integer"}}
  }
}`
