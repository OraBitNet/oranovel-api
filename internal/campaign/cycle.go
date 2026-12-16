package campaign

import (
	"encoding/json"
	"fmt"
	"time"
)

// 周期类型。
const (
	// CycleOnce 表示一次性活动：所有进度累计在同一周期键内，不重置。
	CycleOnce = "once"
	// CycleDaily 表示每日周期（站点自然日切分）。
	CycleDaily = "daily"
	// CycleWeekly 表示每周周期（ISO 周，周一为周起点）。
	CycleWeekly = "weekly"
	// CycleMonthly 表示每月周期（自然月）。
	CycleMonthly = "monthly"
)

// CycleSpec 是活动周期配置。
type CycleSpec struct {
	Kind     string `json:"kind"`
	Timezone string `json:"timezone,omitempty"`
}

// Normalize 补齐默认值并校验周期配置。
//
// 空 Kind 默认 daily；Kind 只能取 once/daily/weekly/monthly；
// Timezone 为空时用 defaultLoc，非法时区返回错误。
func (c CycleSpec) Normalize(defaultLoc *time.Location) (CycleSpec, error) {
	out := c
	if out.Kind == "" {
		out.Kind = CycleDaily
	}
	switch out.Kind {
	case CycleOnce, CycleDaily, CycleWeekly, CycleMonthly:
	default:
		return CycleSpec{}, fmt.Errorf("非法周期类型: %s", out.Kind)
	}
	if out.Timezone == "" {
		out.Timezone = resolveLoc(defaultLoc).String()
	} else if _, err := time.LoadLocation(out.Timezone); err != nil {
		return CycleSpec{}, fmt.Errorf("非法时区: %s", out.Timezone)
	}
	return out, nil
}

// Key 计算指定时刻所属的周期键。
//
//   - once：返回 "all"；
//   - daily：站点时区的 yyyymmdd（与历史 cycle_key 兼容）；
//   - weekly：ISO 周 2006Www（周一为周起点）；
//   - monthly：站点时区的 yyyymm。
func (c CycleSpec) Key(now time.Time, defaultLoc *time.Location) (string, error) {
	loc, err := c.location(defaultLoc)
	if err != nil {
		return "", err
	}
	switch c.Kind {
	case "", CycleDaily:
		return now.In(loc).Format("20060102"), nil
	case CycleOnce:
		return "all", nil
	case CycleWeekly:
		year, week := now.In(loc).ISOWeek()
		return fmt.Sprintf("%dW%02d", year, week), nil
	case CycleMonthly:
		return now.In(loc).Format("200601"), nil
	default:
		return "", fmt.Errorf("非法周期类型: %s", c.Kind)
	}
}

// location 解析周期生效的时区：优先显式 Timezone，否则回落到 defaultLoc。
func (c CycleSpec) location(defaultLoc *time.Location) (*time.Location, error) {
	if c.Timezone != "" {
		loc, err := time.LoadLocation(c.Timezone)
		if err != nil {
			return nil, fmt.Errorf("非法时区: %s", c.Timezone)
		}
		return loc, nil
	}
	return resolveLoc(defaultLoc), nil
}

// resolveLoc 在 defaultLoc 为空时回落到本地时区。
func resolveLoc(defaultLoc *time.Location) *time.Location {
	if defaultLoc != nil {
		return defaultLoc
	}
	return time.Local
}

// CycleKeyForCampaign 根据活动的 rule_config.cycle 计算当前周期键。
//
// rule_config 形如 {"cycle":{"kind":"daily","timezone":"Asia/Shanghai"}, ...}；
// 未配置 cycle 时默认 daily。解析失败返回错误，由调用方决定回落策略。
func CycleKeyForCampaign(c *Campaign, now time.Time, loc *time.Location) (string, error) {
	if c == nil {
		return "", fmt.Errorf("活动为空")
	}
	spec := CycleSpec{Kind: CycleDaily}
	if len(c.RuleConfig) > 0 {
		var wrapper struct {
			Cycle *CycleSpec `json:"cycle"`
		}
		if err := json.Unmarshal(c.RuleConfig, &wrapper); err != nil {
			return "", fmt.Errorf("解析活动周期配置失败: %w", err)
		}
		if wrapper.Cycle != nil {
			spec = *wrapper.Cycle
		}
	}
	if spec.Kind == "" {
		spec.Kind = CycleDaily
	}
	return spec.Key(now, loc)
}
