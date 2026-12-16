// Package contest 实现「征文活动」机制。
//
// 征文由后台每日扫描「昨日新增过审字数」驱动：满 min_words_per_day 则
// streak_days + 1，连续达到 full_streak_days 天按 streak_reward 发放全勤奖。
// 本包只负责解析/校验 rule_config 与暴露机制元数据；扫描发奖仍由引擎内核在
// 后续集成任务中接线，本包不消费实时事件、也不走用户领取节点。
package contest

import (
	"bytes"
	"encoding/json"
	"fmt"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
)

// 默认值：与产品约定一致（每日满 4000 字、连续 30 天算全勤）。
const (
	defaultMinWordsPerDay = 4000
	defaultFullStreakDays = 30
)

// streak_reward.type 的取值。
//
// 历史征文 rule_config 使用 "bonus" / "exposure"；奖励管线内部使用
// "bonus_coins" / "exposure_quota"。本包同时兼容两种写法：解析时归一化到
// 内部形态（便于后续走奖励管线），归一化 JSON 输出则保留原始写法。
const (
	rewardTypeBonus    = "bonus"
	rewardTypeExposure = "exposure"

	internalRewardBonus    = "bonus_coins"
	internalRewardExposure = "exposure_quota"
)

// Config 是 contest 机制的 rule_config 视图。
//
// StreakReward 复用引擎的 RewardSpec 作为内部表示：解析后其 Type 已被映射为
// "bonus_coins" / "exposure_quota"，可直接交给奖励管线。
type Config struct {
	// MinWordsPerDay 是「日更达标」所需的最少过审字数，默认 4000。
	MinWordsPerDay int `json:"min_words_per_day"`
	// FullStreakDays 是达成全勤所需连续达标的自然日天数，默认 30。
	FullStreakDays int `json:"full_streak_days"`
	// StreakReward 是全勤奖励形态（bonus=赠币 / exposure=曝光配额）。
	StreakReward campaign.RewardSpec `json:"streak_reward"`
	// Tracks 是征文赛道列表（如 fantasy / urban），供报名与榜单过滤。
	Tracks []string `json:"tracks"`
	// RankingBoardCode 是接入的排行榜编码（可选）。
	RankingBoardCode string `json:"ranking_board_code"`
}

// ParseConfig 解析并校验 contest 的 rule_config，返回补齐默认值后的配置。
//
// 空配置允许：直接使用默认值（4000 字 / 30 天）。脏 JSON、非法奖励类型、
// bonus 缺 coins、exposure 缺 quota 都会报错——宁可让活动停摆，也不把
// 「0 字达标」「无限发奖」这类事故静默上线。
func ParseConfig(raw json.RawMessage) (Config, error) {
	var c Config
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &c); err != nil {
			return Config{}, fmt.Errorf("解析征文配置失败: %w", err)
		}
	}
	normalized, _, err := c.Normalize()
	if err != nil {
		return Config{}, err
	}
	return normalized, nil
}

// Normalize 补齐默认值、完成校验，并返回归一化后的配置与 JSON。
//
// 归一化 JSON 保留 rule_config 的原始字段写法（streak_reward.type 仍为
// bonus / exposure），而返回的 Config.StreakReward.Type 已是内部形态
// （bonus_coins / exposure_quota）。
func (c Config) Normalize() (Config, json.RawMessage, error) {
	if c.MinWordsPerDay <= 0 {
		c.MinWordsPerDay = defaultMinWordsPerDay
	}
	if c.FullStreakDays <= 0 {
		c.FullStreakDays = defaultFullStreakDays
	}

	internalType, err := toInternalRewardType(c.StreakReward.Type)
	if err != nil {
		return Config{}, nil, err
	}
	c.StreakReward.Type = internalType
	switch internalType {
	case "":
		// 未配置奖励：只记 streak，不发东西（运营可后补规则）。
	case internalRewardBonus:
		if c.StreakReward.Coins <= 0 {
			return Config{}, nil, fmt.Errorf("全勤奖 bonus 类型的 coins 必须为正")
		}
	case internalRewardExposure:
		if c.StreakReward.Quota <= 0 {
			return Config{}, nil, fmt.Errorf("全勤奖 exposure 类型的 quota 必须为正")
		}
	}

	normalized, err := json.Marshal(ruleConfigJSON{
		MinWordsPerDay: c.MinWordsPerDay,
		FullStreakDays: c.FullStreakDays,
		StreakReward: streakRewardJSON{
			Type:       toConfigRewardType(c.StreakReward.Type),
			Coins:      c.StreakReward.Coins,
			Quota:      c.StreakReward.Quota,
			ExpireDays: c.StreakReward.ExpireDays,
			TemplateID: c.StreakReward.TemplateID,
			Params:     c.StreakReward.Params,
		},
		Tracks:           c.Tracks,
		RankingBoardCode: c.RankingBoardCode,
	})
	if err != nil {
		return Config{}, nil, fmt.Errorf("序列化征文配置失败: %w", err)
	}
	return c, normalized, nil
}

// toInternalRewardType 把 rule_config 里的奖励类型归一化为内部 RewardSpec 类型。
//
// 兼容历史写法（bonus / exposure）与奖励管线原生写法（bonus_coins /
// exposure_quota）；空串表示未配置奖励。
func toInternalRewardType(t string) (string, error) {
	switch t {
	case "":
		return "", nil
	case rewardTypeBonus, internalRewardBonus:
		return internalRewardBonus, nil
	case rewardTypeExposure, internalRewardExposure:
		return internalRewardExposure, nil
	default:
		return "", fmt.Errorf("非法的全勤奖类型: %s（只能取 bonus/exposure）", t)
	}
}

// toConfigRewardType 把内部 RewardSpec 类型映射回 rule_config 的原始写法，
// 使归一化 JSON 保留 bonus / exposure 字段。
func toConfigRewardType(t string) string {
	switch t {
	case internalRewardBonus:
		return rewardTypeBonus
	case internalRewardExposure:
		return rewardTypeExposure
	default:
		return t
	}
}

// ruleConfigJSON 是归一化后写回 rule_config 的 JSON 形态：streak_reward 用
// 原始字段（bonus / exposure）而不是内部奖励类型。
type ruleConfigJSON struct {
	MinWordsPerDay   int              `json:"min_words_per_day"`
	FullStreakDays   int              `json:"full_streak_days"`
	StreakReward     streakRewardJSON `json:"streak_reward"`
	Tracks           []string         `json:"tracks,omitempty"`
	RankingBoardCode string           `json:"ranking_board_code,omitempty"`
}

// streakRewardJSON 是全勤奖在 rule_config 中的原始字段形态。
type streakRewardJSON struct {
	Type       string          `json:"type,omitempty"`
	Coins      int64           `json:"coins,omitempty"`
	Quota      int             `json:"quota,omitempty"`
	ExpireDays int             `json:"expire_days,omitempty"`
	TemplateID int64           `json:"template_id,omitempty"`
	Params     json.RawMessage `json:"params,omitempty"`
}
