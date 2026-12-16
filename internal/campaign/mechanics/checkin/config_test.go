package checkin

import (
	"encoding/json"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
)

func TestParseConfigRejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"空配置", ``},
		{"空白配置", `   `},
		{"缺少每日奖励", `{"streak":[]}`},
		{"非 daily 周期", `{"cycle":{"kind":"weekly"},"daily_reward":{"type":"bonus_coins","coins":10}}`},
		{"非法周期", `{"cycle":{"kind":"yearly"},"daily_reward":{"type":"bonus_coins","coins":10}}`},
		{"空每日奖励类型", `{"daily_reward":{}}`},
		{"连签天数非正", `{"daily_reward":{"type":"bonus_coins","coins":10},"streak":[{"days":0,"reward":{"type":"bonus_coins","coins":30}}]}`},
		{"连签天数重复", `{"daily_reward":{"type":"bonus_coins","coins":10},"streak":[
			{"days":3,"reward":{"type":"bonus_coins","coins":30}},
			{"days":3,"reward":{"type":"bonus_coins","coins":50}}
		]}`},
		{"连签天数非递增", `{"daily_reward":{"type":"bonus_coins","coins":10},"streak":[
			{"days":7,"reward":{"type":"bonus_coins","coins":30}},
			{"days":3,"reward":{"type":"bonus_coins","coins":50}}
		]}`},
		{"空连签奖励类型", `{"daily_reward":{"type":"bonus_coins","coins":10},"streak":[{"days":3,"reward":{}}]}`},
		{"脏 JSON", `{"daily_reward":`},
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
	cfg, err := ParseConfig(json.RawMessage(`{
		"daily_reward": {"type": "bonus_coins", "coins": 10},
		"streak": [
			{"days": 3, "reward": {"type": "bonus_coins", "coins": 30}},
			{"days": 7, "reward": {"type": "bonus_coins", "coins": 80}}
		]
	}`))
	if err != nil {
		t.Fatalf("合法配置不应报错: %v", err)
	}
	if cfg.Cycle.Kind != campaign.CycleDaily {
		t.Fatalf("cycle.kind = %q, want daily", cfg.Cycle.Kind)
	}
	if cfg.DailyReward.Type != "bonus_coins" || cfg.DailyReward.Coins != 10 {
		t.Fatalf("每日奖励解析错误: %+v", cfg.DailyReward)
	}
	if len(cfg.Streak) != 2 || cfg.Streak[0].Days != 3 || cfg.Streak[1].Days != 7 {
		t.Fatalf("连签配置解析错误: %+v", cfg.Streak)
	}
}

func TestNormalizeReturnsDefaultsAndJSON(t *testing.T) {
	cfg, normalized, err := Config{
		DailyReward: campaign.RewardSpec{Type: "bonus_coins", Coins: 10},
	}.Normalize()
	if err != nil {
		t.Fatalf("Normalize 不应报错: %v", err)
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
	if roundTrip.Cycle.Kind != campaign.CycleDaily || roundTrip.DailyReward.Type != "bonus_coins" {
		t.Fatalf("归一化 JSON 未包含默认值: %+v", roundTrip)
	}
}
