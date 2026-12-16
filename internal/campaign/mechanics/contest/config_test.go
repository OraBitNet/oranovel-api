package contest

import (
	"encoding/json"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
)

func TestParseConfigEmptyUsesDefaults(t *testing.T) {
	cases := []string{``, `   `, `{}`}
	for _, raw := range cases {
		cfg, err := ParseConfig(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("空配置 %q 不应报错: %v", raw, err)
		}
		if cfg.MinWordsPerDay != 4000 {
			t.Fatalf("空配置 %q 的 min_words_per_day = %d, want 4000", raw, cfg.MinWordsPerDay)
		}
		if cfg.FullStreakDays != 30 {
			t.Fatalf("空配置 %q 的 full_streak_days = %d, want 30", raw, cfg.FullStreakDays)
		}
		if cfg.StreakReward.Type != "" {
			t.Fatalf("空配置 %q 不应有全勤奖励类型，实际 %q", raw, cfg.StreakReward.Type)
		}
	}
}

func TestParseConfigRejectsBadReward(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"bonus 缺 coins", `{"streak_reward":{"type":"bonus"}}`},
		{"bonus coins 为 0", `{"streak_reward":{"type":"bonus","coins":0}}`},
		{"bonus coins 为负", `{"streak_reward":{"type":"bonus","coins":-10}}`},
		{"exposure 缺 quota", `{"streak_reward":{"type":"exposure"}}`},
		{"exposure quota 为 0", `{"streak_reward":{"type":"exposure","quota":0}}`},
		{"exposure quota 为负", `{"streak_reward":{"type":"exposure","quota":-1}}`},
		{"未知奖励类型", `{"streak_reward":{"type":"diamond","coins":100}}`},
		{"脏 JSON", `{"streak_reward":`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseConfig(json.RawMessage(tc.raw)); err == nil {
				t.Fatalf("配置 %q 应被拒绝", tc.raw)
			}
		})
	}
}

func TestParseConfigNormalizes(t *testing.T) {
	raw := json.RawMessage(`{
		"min_words_per_day": 3000,
		"full_streak_days": 21,
		"streak_reward": {"type": "bonus", "coins": 500, "expire_days": 30},
		"tracks": ["fantasy", "urban"]
	}`)
	cfg, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("合法配置不应报错: %v", err)
	}
	if cfg.MinWordsPerDay != 3000 {
		t.Fatalf("min_words_per_day = %d, want 3000", cfg.MinWordsPerDay)
	}
	if cfg.FullStreakDays != 21 {
		t.Fatalf("full_streak_days = %d, want 21", cfg.FullStreakDays)
	}
	if cfg.StreakReward.Type != internalRewardBonus {
		t.Fatalf("内部奖励类型应映射为 %q，实际 %q", internalRewardBonus, cfg.StreakReward.Type)
	}
	if cfg.StreakReward.Coins != 500 {
		t.Fatalf("coins = %d, want 500", cfg.StreakReward.Coins)
	}
	if len(cfg.Tracks) != 2 || cfg.Tracks[0] != "fantasy" || cfg.Tracks[1] != "urban" {
		t.Fatalf("tracks = %+v, want [fantasy urban]", cfg.Tracks)
	}
}

func TestParseConfigAcceptsExposure(t *testing.T) {
	cfg, err := ParseConfig(json.RawMessage(`{"streak_reward":{"type":"exposure","quota":100}}`))
	if err != nil {
		t.Fatalf("合法 exposure 配置不应报错: %v", err)
	}
	if cfg.StreakReward.Type != internalRewardExposure {
		t.Fatalf("内部奖励类型 = %q, want %q", cfg.StreakReward.Type, internalRewardExposure)
	}
	if cfg.StreakReward.Quota != 100 {
		t.Fatalf("quota = %d, want 100", cfg.StreakReward.Quota)
	}
}

// TestParseConfigAcceptsNativeRewardTypes 验证奖励管线原生写法也能被接受。
func TestParseConfigAcceptsNativeRewardTypes(t *testing.T) {
	bonus, err := ParseConfig(json.RawMessage(`{"streak_reward":{"type":"bonus_coins","coins":100}}`))
	if err != nil {
		t.Fatalf("bonus_coins 应被接受: %v", err)
	}
	if bonus.StreakReward.Type != internalRewardBonus {
		t.Fatalf("bonus_coins 应归一化为 %q，实际 %q", internalRewardBonus, bonus.StreakReward.Type)
	}
	exposure, err := ParseConfig(json.RawMessage(`{"streak_reward":{"type":"exposure_quota","quota":50}}`))
	if err != nil {
		t.Fatalf("exposure_quota 应被接受: %v", err)
	}
	if exposure.StreakReward.Type != internalRewardExposure {
		t.Fatalf("exposure_quota 应归一化为 %q，实际 %q", internalRewardExposure, exposure.StreakReward.Type)
	}
}

// TestNormalizeKeepsLegacyRewardFields 验证归一化 JSON 保留 bonus/exposure 原字段，
// 而返回的 Config.StreakReward.Type 已是内部形态。
func TestNormalizeKeepsLegacyRewardFields(t *testing.T) {
	cfg, normalized, err := Config{
		StreakReward: campaign.RewardSpec{Type: "bonus", Coins: 500, ExpireDays: 30},
	}.Normalize()
	if err != nil {
		t.Fatalf("Normalize 不应报错: %v", err)
	}
	if cfg.StreakReward.Type != internalRewardBonus {
		t.Fatalf("内部类型 = %q, want %q", cfg.StreakReward.Type, internalRewardBonus)
	}

	var out struct {
		MinWordsPerDay int `json:"min_words_per_day"`
		FullStreakDays int `json:"full_streak_days"`
		StreakReward   struct {
			Type       string `json:"type"`
			Coins      int64  `json:"coins"`
			ExpireDays int    `json:"expire_days"`
		} `json:"streak_reward"`
	}
	if err := json.Unmarshal(normalized, &out); err != nil {
		t.Fatalf("归一化 JSON 解析失败: %v", err)
	}
	if out.StreakReward.Type != rewardTypeBonus {
		t.Fatalf("归一化 JSON 应保留 legacy 类型 %q，实际 %q", rewardTypeBonus, out.StreakReward.Type)
	}
	if out.StreakReward.Coins != 500 {
		t.Fatalf("归一化 JSON coins = %d, want 500", out.StreakReward.Coins)
	}
	if out.MinWordsPerDay != 4000 || out.FullStreakDays != 30 {
		t.Fatalf("归一化 JSON 默认值错误: %+v", out)
	}
}

func TestValidateReturnsNormalizedJSON(t *testing.T) {
	m := New()
	out, err := m.Validate(json.RawMessage(`{"streak_reward":{"type":"exposure","quota":100}}`))
	if err != nil {
		t.Fatalf("Validate 不应报错: %v", err)
	}
	var parsed struct {
		FullStreakDays int `json:"full_streak_days"`
		StreakReward   struct {
			Type  string `json:"type"`
			Quota int    `json:"quota"`
		} `json:"streak_reward"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("Validate 输出无法解析: %v", err)
	}
	if parsed.FullStreakDays != 30 {
		t.Fatalf("归一化 JSON full_streak_days = %d, want 30", parsed.FullStreakDays)
	}
	if parsed.StreakReward.Type != rewardTypeExposure || parsed.StreakReward.Quota != 100 {
		t.Fatalf("归一化 JSON streak_reward = %+v, want exposure/100", parsed.StreakReward)
	}
}

func TestReadConfig(t *testing.T) {
	c := &campaign.Campaign{ID: 1, RuleConfig: json.RawMessage(`{"min_words_per_day":5000}`)}
	cfg, err := ReadConfig(c)
	if err != nil {
		t.Fatalf("ReadConfig 不应报错: %v", err)
	}
	if cfg.MinWordsPerDay != 5000 || cfg.FullStreakDays != 30 {
		t.Fatalf("ReadConfig = %+v, want min 5000 / streak 30", cfg)
	}
	if _, err := ReadConfig(nil); err == nil {
		t.Fatal("活动为空时应报错")
	}
}

func TestMeta(t *testing.T) {
	m := New()
	if m.Type() != campaign.TypeWritingContest {
		t.Fatalf("Type = %q, want %q", m.Type(), campaign.TypeWritingContest)
	}
	meta := m.Meta()
	if meta.Name != "征文活动" || meta.Description != "主题征文与连续日更全勤" {
		t.Fatalf("Meta 文案不符: %+v", meta)
	}
	if len(meta.ConfigSchema) == 0 || string(meta.UISchema) != "{}" {
		t.Fatalf("Meta Schema 不符: schema=%d ui=%q", len(meta.ConfigSchema), string(meta.UISchema))
	}
}

func TestOnEventAndEvaluateReturnNil(t *testing.T) {
	m := New()
	c := &campaign.Campaign{ID: 1}
	if deltas, err := m.OnEvent(nil, nil, c, campaign.Event{}); err != nil || deltas != nil {
		t.Fatalf("OnEvent 应返回 nil,nil，实际 (%+v, %v)", deltas, err)
	}
	if nodes, err := m.Evaluate(nil, nil, c, 9, "20260101"); err != nil || nodes != nil {
		t.Fatalf("Evaluate 应返回 nil,nil，实际 (%+v, %v)", nodes, err)
	}
}
