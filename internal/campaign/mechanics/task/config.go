// Package task 实现通用的「任务」活动机制。
//
// 一套配置即可覆盖每日阅读宝箱、累计时长活动与各类累计任务：通过
// metric（指标）、cycle（周期）、tiers（档位奖励）声明玩法，引擎内核
// 无需新增任何类型分支。本包只负责解析/校验配置、把业务事件换算成进度
// 增量，以及按当前进度产出可领取档位；发奖仍由引擎的奖励管线完成。
package task

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
)

// 指标与聚合方式的默认值与取值。
const (
	// defaultMetricKey 是时长类任务的默认指标键。
	defaultMetricKey = "read_seconds"
	// defaultMetricEvent 是阅读时长的默认事件主题（与 campaign.TopicReadingHeartbeat 一致）。
	defaultMetricEvent = "reading.heartbeat"

	// AggregateSum 累加（默认），用于时长/次数累计。
	AggregateSum = "sum"
	// AggregateCount 计数，每次事件固定 +1，忽略事件自带增量。
	AggregateCount = "count"
	// AggregateMax 取最大值（当前以 sum 近似，见 mechanic.go 说明）。
	AggregateMax = "max"
)

// supportedRewardTypes 是 task 档位允许使用的奖励类型字符串。
//
// 这里只做「类型可识别」这一层校验，具体字段是否合法（如赠币必须为正）
// 交给 campaign.RewardRegistry 在保存/发奖时处理，避免配置层复制奖励规则。
var supportedRewardTypes = map[string]bool{
	"bonus_coins":    true,
	"coupon":         true,
	"exposure_quota": true,
	"badge":          true,
	"external":       true,
}

// Config 是 task 机制的 rule_config 视图。
type Config struct {
	Metric   MetricConfig       `json:"metric"`
	Cycle    campaign.CycleSpec `json:"cycle"`
	Tiers    []Tier             `json:"tiers"`
	Audience json.RawMessage    `json:"audience,omitempty"`
}

// MetricConfig 描述进度指标：监听哪个事件、如何聚合、如何过滤。
type MetricConfig struct {
	// Key 是写入 user_campaign_progress 的指标键，默认 read_seconds。
	Key string `json:"key"`
	// Event 是订阅的事件主题，默认 reading.heartbeat。
	Event string `json:"event"`
	// Aggregate 是聚合方式，取 sum / count / max，默认 sum。
	Aggregate string `json:"aggregate"`
	// Filter 是事件属性白名单：事件 Props 中每个键值都需匹配才计入。
	Filter map[string]any `json:"filter,omitempty"`
	// DailyCap 是单日进度上限，0 表示不限（预留字段）。
	DailyCap int64 `json:"daily_cap,omitempty"`
}

// Tier 是一个奖励档位：进度达到 Target 即可领取 Reward。
type Tier struct {
	Key    string              `json:"key"`
	Target int64               `json:"target"`
	Reward campaign.RewardSpec `json:"reward"`
}

// ParseConfig 解析并校验 task 的 rule_config，返回补齐默认值后的配置。
//
// 空配置、脏 JSON、非法聚合、缺档位、重复档位键、非正目标、未知奖励类型、
// 非法周期都会报错——宁可让活动停摆，也不把「无限发奖」「0 目标也算达标」
// 这类事故静默上线。
//
// 兼容旧版阅读宝箱：迁移 00025 只把 campaign_type 改成 task，历史已种下的
// daily_read_chest 的 rule_config 仍是旧结构
// （{"tiers":[{"key":"read_5m","minutes":5,"coins":10,"expire_days":7}]}，
// 没有 metric 字段）。这里就地把它转换成新 schema，避免 task 机制解析失败。
func ParseConfig(raw json.RawMessage) (Config, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return Config{}, errors.New("task 机制配置不能为空")
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return Config{}, fmt.Errorf("解析 task 配置失败: %w", err)
	}
	if isLegacyChestConfig(raw) {
		c = convertLegacyChest(raw)
	}
	normalized, _, err := c.Normalize()
	if err != nil {
		return Config{}, err
	}
	return normalized, nil
}

// isLegacyChestConfig 判断 rule_config 是否为旧版阅读宝箱结构。
//
// 旧结构的特征：没有 metric 字段，且档位用 minutes 描述（或把赠币放在档位
// 顶层的 coins 而非 reward.coins）。新结构一定带 metric 或把赠币放在
// tiers[].reward 里，因此不会被误判——例如只写 target + reward 的合法新
// 配置（无 metric）仍然走新路径。
func isLegacyChestConfig(raw json.RawMessage) bool {
	var probe struct {
		Metric json.RawMessage `json:"metric"`
		Tiers  []struct {
			Minutes *int  `json:"minutes"`
			Coins   int64 `json:"coins"`
		} `json:"tiers"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return false
	}
	if len(bytes.TrimSpace(probe.Metric)) > 0 {
		return false
	}
	if len(probe.Tiers) == 0 {
		return false
	}
	for _, t := range probe.Tiers {
		if t.Minutes != nil || t.Coins != 0 {
			return true
		}
	}
	return false
}

// convertLegacyChest 把旧版阅读宝箱配置转换成新的 task 配置：
//   - metric = read_seconds / reading.heartbeat / sum
//   - cycle  = daily
//   - 每档：Target = minutes*60（已给出 target 则沿用），
//     Reward = {type: bonus_coins, coins, expire_days}
//
// 同时兼容「tiers[].target 已存在但奖励仍用旧 coins/expire_days」的过渡结构。
func convertLegacyChest(raw json.RawMessage) Config {
	var legacy struct {
		Tiers []struct {
			Key        string          `json:"key"`
			Minutes    *int            `json:"minutes"`
			Coins      int64           `json:"coins"`
			ExpireDays int             `json:"expire_days"`
			Target     int64           `json:"target"`
			Reward     json.RawMessage `json:"reward"`
		} `json:"tiers"`
	}
	_ = json.Unmarshal(raw, &legacy)

	cfg := Config{
		Metric: MetricConfig{Key: defaultMetricKey, Event: defaultMetricEvent, Aggregate: AggregateSum},
		Cycle:  campaign.CycleSpec{Kind: campaign.CycleDaily},
		Tiers:  make([]Tier, 0, len(legacy.Tiers)),
	}
	for _, lt := range legacy.Tiers {
		target := lt.Target
		if lt.Minutes != nil {
			target = int64(*lt.Minutes) * 60
		}
		reward := campaign.RewardSpec{Type: "bonus_coins", Coins: lt.Coins, ExpireDays: lt.ExpireDays}
		// 过渡结构：档位带了新的 reward 对象（如已迁移一半的数据），以它为准。
		if reward.Coins == 0 && len(bytes.TrimSpace(lt.Reward)) > 0 {
			var rs campaign.RewardSpec
			if json.Unmarshal(lt.Reward, &rs) == nil && rs.Type != "" {
				reward = rs
			}
		}
		cfg.Tiers = append(cfg.Tiers, Tier{Key: lt.Key, Target: target, Reward: reward})
	}
	return cfg
}

// Normalize 补齐默认值、完成校验，并返回归一化后的配置与 JSON。
//
// 默认值：metric.key=read_seconds、metric.event=reading.heartbeat、
// metric.aggregate=sum、cycle.kind=daily（时区回落到 time.Local）。
func (c Config) Normalize() (Config, json.RawMessage, error) {
	if c.Metric.Key == "" {
		c.Metric.Key = defaultMetricKey
	}
	if c.Metric.Event == "" {
		c.Metric.Event = defaultMetricEvent
	}
	if c.Metric.Aggregate == "" {
		c.Metric.Aggregate = AggregateSum
	}
	switch c.Metric.Aggregate {
	case AggregateSum, AggregateCount, AggregateMax:
	default:
		return Config{}, nil, fmt.Errorf("非法的聚合方式: %s（只能取 sum/count/max）", c.Metric.Aggregate)
	}

	cycle, err := c.Cycle.Normalize(time.Local)
	if err != nil {
		return Config{}, nil, err
	}
	c.Cycle = cycle

	if len(c.Tiers) == 0 {
		return Config{}, nil, errors.New("task 机制至少需要一个档位")
	}
	seen := make(map[string]bool, len(c.Tiers))
	for i := range c.Tiers {
		t := &c.Tiers[i]
		if t.Key == "" {
			return Config{}, nil, fmt.Errorf("第 %d 个档位缺少 key", i+1)
		}
		if seen[t.Key] {
			return Config{}, nil, fmt.Errorf("档位 key 重复: %s", t.Key)
		}
		seen[t.Key] = true
		if t.Target <= 0 {
			return Config{}, nil, fmt.Errorf("档位 %s 的 target 必须为正", t.Key)
		}
		if !supportedRewardTypes[t.Reward.Type] {
			return Config{}, nil, fmt.Errorf("档位 %s 的奖励类型非法: %q", t.Key, t.Reward.Type)
		}
	}

	normalized, err := json.Marshal(c)
	if err != nil {
		return Config{}, nil, fmt.Errorf("序列化 task 配置失败: %w", err)
	}
	return c, normalized, nil
}
