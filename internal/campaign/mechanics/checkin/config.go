// Package checkin 实现「每日签到」活动机制。
//
// 签到状态以 (campaign_id, user_id, checkin_date) 唯一记录在
// user_campaign_checkins 表，streak_days 承载连续签到天数。本包只负责解析/
// 校验签到配置、把签到完成事件换算成进度增量、计算可领取奖励节点，以及
// 提供按日唯一签到与签到日历状态；发奖仍由引擎的奖励管线完成。
package checkin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
)

// Config 是「每日签到」机制的 rule_config 视图。
type Config struct {
	// Cycle 是签到周期；签到必须为 daily（每天一次）。
	Cycle campaign.CycleSpec `json:"cycle"`
	// DailyReward 是每日签到的固定奖励。
	DailyReward campaign.RewardSpec `json:"daily_reward"`
	// Streak 是连签里程碑奖励，按天数严格递增。
	Streak []StreakReward `json:"streak"`
}

// StreakReward 是连续签到达到 Days 天时的里程碑奖励。
type StreakReward struct {
	Days   int                 `json:"days"`
	Reward campaign.RewardSpec `json:"reward"`
}

// ParseConfig 解析并校验签到 rule_config，返回补齐默认值后的配置。
//
// 空配置、脏 JSON、非 daily 周期、空每日奖励类型、连签天数非正/非严格递增、
// 空连签奖励类型都会报错——宁可让活动停摆，也不把「无限发奖」「同日重复发奖」
// 这类事故静默上线。
func ParseConfig(raw json.RawMessage) (Config, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return Config{}, errors.New("checkin 机制配置不能为空")
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return Config{}, fmt.Errorf("解析 checkin 配置失败: %w", err)
	}
	normalized, _, err := c.Normalize()
	if err != nil {
		return Config{}, err
	}
	return normalized, nil
}

// Normalize 补齐默认值、完成校验，并返回归一化后的配置与 JSON。
//
// 规则：周期必须是 daily（缺省补 daily，时区回落到 time.Local）；每日奖励
// 类型非空；连签里程碑天数必须为正且严格递增，奖励类型非空。
func (c Config) Normalize() (Config, json.RawMessage, error) {
	cycle, err := c.Cycle.Normalize(time.Local)
	if err != nil {
		return Config{}, nil, err
	}
	if cycle.Kind != campaign.CycleDaily {
		return Config{}, nil, fmt.Errorf("签到机制周期必须为 daily，实际为 %q", cycle.Kind)
	}
	c.Cycle = cycle

	if c.DailyReward.Type == "" {
		return Config{}, nil, errors.New("每日签到奖励类型不能为空")
	}

	prevDays := 0
	for i := range c.Streak {
		sr := &c.Streak[i]
		if sr.Days <= 0 {
			return Config{}, nil, fmt.Errorf("第 %d 个连签奖励的天数必须为正", i+1)
		}
		if sr.Days <= prevDays {
			return Config{}, nil, fmt.Errorf("连签奖励天数必须严格递增：%d 不大于前一个 %d", sr.Days, prevDays)
		}
		prevDays = sr.Days
		if sr.Reward.Type == "" {
			return Config{}, nil, fmt.Errorf("连签 %d 天的奖励类型不能为空", sr.Days)
		}
	}

	normalized, err := json.Marshal(c)
	if err != nil {
		return Config{}, nil, fmt.Errorf("序列化 checkin 配置失败: %w", err)
	}
	return c, normalized, nil
}
