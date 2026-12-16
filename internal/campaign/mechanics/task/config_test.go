package task

import (
	"encoding/json"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
)

// validTiersJSON 是各用例复用的合法档位片段。
const validTiersJSON = `"tiers":[
	{"key":"read_5m","target":300,"reward":{"type":"bonus_coins","coins":10}},
	{"key":"read_30m","target":1800,"reward":{"type":"bonus_coins","coins":40}}
]`

func TestParseConfigRejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"空配置", ``},
		{"空白配置", `   `},
		{"无 tiers", `{"metric":{"key":"read_seconds"},"tiers":[]}`},
		{"target 非正", `{"tiers":[{"key":"t1","target":0,"reward":{"type":"bonus_coins","coins":10}}]}`},
		{"target 为负", `{"tiers":[{"key":"t1","target":-1,"reward":{"type":"bonus_coins","coins":10}}]}`},
		{"重复档位 key", `{"tiers":[
			{"key":"dup","target":300,"reward":{"type":"bonus_coins","coins":10}},
			{"key":"dup","target":600,"reward":{"type":"bonus_coins","coins":20}}
		]}`},
		{"非法 aggregate", `{"metric":{"aggregate":"avg"},"tiers":[{"key":"t1","target":300,"reward":{"type":"bonus_coins","coins":10}}]}`},
		{"非法 cycle", `{"cycle":{"kind":"yearly"},"tiers":[{"key":"t1","target":300,"reward":{"type":"bonus_coins","coins":10}}]}`},
		{"未知奖励类型", `{"tiers":[{"key":"t1","target":300,"reward":{"type":"diamond"}}]}`},
		{"空奖励类型", `{"tiers":[{"key":"t1","target":300,"reward":{}}]}`},
		{"档位缺 key", `{"tiers":[{"target":300,"reward":{"type":"bonus_coins","coins":10}}]}`},
		{"脏 JSON", `{"tiers":`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseConfig(json.RawMessage(tc.raw)); err == nil {
				t.Fatalf("配置 %q 应被拒绝", tc.raw)
			}
		})
	}
}

func TestParseConfigFillsDefaults(t *testing.T) {
	raw := json.RawMessage(`{` + validTiersJSON + `}`)
	cfg, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("合法配置不应报错: %v", err)
	}
	if cfg.Metric.Key != "read_seconds" {
		t.Fatalf("metric.key = %q, want read_seconds", cfg.Metric.Key)
	}
	if cfg.Metric.Event != "reading.heartbeat" {
		t.Fatalf("metric.event = %q, want reading.heartbeat", cfg.Metric.Event)
	}
	if cfg.Metric.Aggregate != AggregateSum {
		t.Fatalf("metric.aggregate = %q, want sum", cfg.Metric.Aggregate)
	}
	if cfg.Cycle.Kind != campaign.CycleDaily {
		t.Fatalf("cycle.kind = %q, want daily", cfg.Cycle.Kind)
	}
	if len(cfg.Tiers) != 2 {
		t.Fatalf("tiers 数量 = %d, want 2", len(cfg.Tiers))
	}
}

func TestNormalizeReturnsDefaultsAndJSON(t *testing.T) {
	// 只给 tiers，metric/cycle 全部交给 Normalize 补默认。
	cfg, normalized, err := Config{
		Tiers: []Tier{{Key: "t1", Target: 300, Reward: campaign.RewardSpec{Type: "bonus_coins", Coins: 10}}},
	}.Normalize()
	if err != nil {
		t.Fatalf("Normalize 不应报错: %v", err)
	}
	if cfg.Metric.Key != defaultMetricKey || cfg.Metric.Event != defaultMetricEvent || cfg.Metric.Aggregate != AggregateSum {
		t.Fatalf("默认指标未补齐: %+v", cfg.Metric)
	}
	if cfg.Cycle.Kind != campaign.CycleDaily {
		t.Fatalf("默认周期未补齐: %+v", cfg.Cycle)
	}
	if len(normalized) == 0 {
		t.Fatal("Normalize 应返回归一化 JSON")
	}

	var roundTrip Config
	if err := json.Unmarshal(normalized, &roundTrip); err != nil {
		t.Fatalf("归一化 JSON 无法回解析: %v", err)
	}
	if roundTrip.Metric.Key != defaultMetricKey || roundTrip.Cycle.Kind != campaign.CycleDaily {
		t.Fatalf("归一化 JSON 未包含默认值: %+v", roundTrip)
	}
}

func TestParseConfigAcceptsSupportedRewardTypes(t *testing.T) {
	for _, typ := range []string{"bonus_coins", "coupon", "exposure_quota", "badge"} {
		raw := json.RawMessage(`{"tiers":[{"key":"t1","target":300,"reward":{"type":"` + typ + `"}}]}`)
		if _, err := ParseConfig(raw); err != nil {
			t.Fatalf("奖励类型 %q 应被接受: %v", typ, err)
		}
	}
}

// TestParseConfigLegacyChest 守住旧版阅读宝箱 rule_config 的兼容。
//
// 迁移 00025 只改 campaign_type，历史 daily_read_chest 的 rule_config 仍是
// {"tiers":[{minutes,coins,expire_days}]} 旧结构；若不兼容，task 机制会在
// 心跳/GM 后台直接解析失败。这里验证 4 档能正确换算成 target 秒数与赠币。
func TestParseConfigLegacyChest(t *testing.T) {
	raw := json.RawMessage(`{"tiers":[
		{"key":"read_5m","minutes":5,"coins":10,"expire_days":7},
		{"key":"read_30m","minutes":30,"coins":40,"expire_days":7},
		{"key":"read_60m","minutes":60,"coins":80,"expire_days":7},
		{"key":"read_120m","minutes":120,"coins":200,"expire_days":7}]}`)
	cfg, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("旧版宝箱配置应能解析: %v", err)
	}
	if cfg.Metric.Key != defaultMetricKey || cfg.Metric.Event != defaultMetricEvent || cfg.Metric.Aggregate != AggregateSum {
		t.Fatalf("旧配置应补齐 metric 默认值, 实际 %+v", cfg.Metric)
	}
	if cfg.Cycle.Kind != campaign.CycleDaily {
		t.Fatalf("旧配置应补齐 daily 周期, 实际 %q", cfg.Cycle.Kind)
	}
	if len(cfg.Tiers) != 4 {
		t.Fatalf("旧配置应解析出 4 档, 实际 %d", len(cfg.Tiers))
	}
	wantTargets := []int64{300, 1800, 3600, 7200}
	wantCoins := []int64{10, 40, 80, 200}
	for i, tier := range cfg.Tiers {
		if tier.Target != wantTargets[i] {
			t.Errorf("第 %d 档 target = %d, want %d", i+1, tier.Target, wantTargets[i])
		}
		if tier.Reward.Type != "bonus_coins" || tier.Reward.Coins != wantCoins[i] {
			t.Errorf("第 %d 档 reward = %+v, want bonus_coins/%d", i+1, tier.Reward, wantCoins[i])
		}
	}
}

// TestParseConfigLegacyTargetReward 兼容「target 已存在但奖励仍用旧 coins 字段」的过渡结构。
func TestParseConfigLegacyTargetReward(t *testing.T) {
	raw := json.RawMessage(`{"tiers":[
		{"key":"read_5m","target":300,"coins":10,"expire_days":7}]}`)
	cfg, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("过渡结构应能解析: %v", err)
	}
	if len(cfg.Tiers) != 1 || cfg.Tiers[0].Target != 300 || cfg.Tiers[0].Reward.Coins != 10 {
		t.Fatalf("过渡结构解析错误: %+v", cfg.Tiers)
	}
}
