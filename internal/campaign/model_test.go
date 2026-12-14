package campaign

import (
	"testing"
	"time"
)

// 心跳熵校验是防挂机的第一道闸门，全部是纯函数，穷举边界。

func validInput() HeartbeatInput {
	return HeartbeatInput{
		MediaType: "novel", SeriesID: 1, EpisodeID: 2,
		Seconds: 60, ScrollCount: 12, TurnCount: 0, IsVisible: true,
	}
}

func TestValidateEffectiveSeconds(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*HeartbeatInput)
		want int
	}{
		{"正常滚动阅读", func(in *HeartbeatInput) {}, 60},
		{"翻页阅读（滚动 0）", func(in *HeartbeatInput) { in.ScrollCount = 0; in.TurnCount = 3 }, 60},
		{"页面不可见", func(in *HeartbeatInput) { in.IsVisible = false }, 0},
		{"秒数过短", func(in *HeartbeatInput) { in.Seconds = 9 }, 0},
		{"零交互减半", func(in *HeartbeatInput) { in.ScrollCount, in.TurnCount = 0, 0 }, 30},
		{"零交互且短于 60 秒", func(in *HeartbeatInput) { in.Seconds = 40; in.ScrollCount = 0 }, 20},
		{"秒数超上限被夹紧", func(in *HeartbeatInput) { in.Seconds = 9999 }, 120},
		{"滚动次数伪造", func(in *HeartbeatInput) { in.ScrollCount = maxScrollCount + 1 }, 0},
		{"翻页次数伪造", func(in *HeartbeatInput) { in.TurnCount = maxTurnCount + 1 }, 0},
		{"滚动为负", func(in *HeartbeatInput) { in.ScrollCount = -1 }, 0},
		{"秒数为负", func(in *HeartbeatInput) { in.Seconds = -5 }, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := validInput()
			c.mod(&in)
			got, err := in.Validate()
			if err != nil {
				t.Fatalf("不应报错: %v", err)
			}
			if got != c.want {
				t.Fatalf("有效秒数 = %d, want %d", got, c.want)
			}
		})
	}
}

func TestValidateRejectsInvalidParams(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*HeartbeatInput)
	}{
		{"媒体类型非法", func(in *HeartbeatInput) { in.MediaType = "video" }},
		{"作品无效", func(in *HeartbeatInput) { in.SeriesID = 0 }},
		{"章节无效", func(in *HeartbeatInput) { in.EpisodeID = -1 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := validInput()
			c.mod(&in)
			if _, err := in.Validate(); err == nil {
				t.Fatal("应报参数错误")
			}
		})
	}
}

func TestParseRuleConfig(t *testing.T) {
	t.Run("脏 JSON 必须报错", func(t *testing.T) {
		if _, err := ParseRuleConfig([]byte(`{oops`)); err == nil {
			t.Fatal("脏 JSON 不应被当成空规则放行")
		}
	})
	t.Run("空规则", func(t *testing.T) {
		rc, err := ParseRuleConfig(nil)
		if err != nil {
			t.Fatal(err)
		}
		norm, err := rc.Normalize()
		if err != nil {
			t.Fatal(err)
		}
		if norm.FullStreakDays != defaultFullStreakDays || norm.MinWordsPerDay != defaultMinWordsPerDay {
			t.Fatalf("默认值未补齐: %+v", norm)
		}
	})
	t.Run("档位排序", func(t *testing.T) {
		rc, err := ParseRuleConfig([]byte(`{"tiers":[
			{"key":"read_60m","minutes":60,"coins":80},
			{"key":"read_5m","minutes":5,"coins":10}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if len(rc.Tiers) != 2 || rc.Tiers[0].Minutes != 5 {
			t.Fatalf("档位未按分钟升序: %+v", rc.Tiers)
		}
	})
	t.Run("档位非法必须报错", func(t *testing.T) {
		cases := []string{
			`{"tiers":[{"key":"","minutes":5,"coins":10}]}`,
			`{"tiers":[{"key":"x","minutes":0,"coins":10}]}`,
			`{"tiers":[{"key":"x","minutes":5,"coins":0}]}`,
			`{"tiers":[{"key":"x","minutes":1500,"coins":10}]}`,
		}
		for _, raw := range cases {
			rc, err := ParseRuleConfig([]byte(raw))
			if err != nil {
				continue
			}
			if _, err := rc.Normalize(); err == nil {
				t.Fatalf("非法档位应报错: %s", raw)
			}
		}
	})
	t.Run("未配置 ExpireDays 补 7 天", func(t *testing.T) {
		rc, err := ParseRuleConfig([]byte(`{"tiers":[{"key":"x","minutes":5,"coins":10}]}`))
		if err != nil {
			t.Fatal(err)
		}
		norm, err := rc.Normalize()
		if err != nil {
			t.Fatal(err)
		}
		if norm.Tiers[0].ExpireDays != 7 {
			t.Fatalf("ExpireDays = %d, want 7", norm.Tiers[0].ExpireDays)
		}
	})
}

func TestTiersFind(t *testing.T) {
	ts := Tiers{{Key: "a", Minutes: 5}, {Key: "b", Minutes: 30}}
	if tier, ok := ts.Find("b"); !ok || tier.Minutes != 30 {
		t.Fatal("Find 未命中正确档位")
	}
	if _, ok := ts.Find("c"); ok {
		t.Fatal("不存在的档位不应命中")
	}
}

func TestTierTargetSeconds(t *testing.T) {
	if got := (Tier{Minutes: 5}).TargetSeconds(); got != 300 {
		t.Fatalf("5 分钟 = %d 秒", got)
	}
}

// TestCampaignInputValidate 运营入参校验：脏数据不许进库。
func TestCampaignInputValidate(t *testing.T) {
	base := func() CampaignInput {
		return CampaignInput{
			Code: "daily_chest", Title: "宝箱", CampaignType: TypeReaderTask,
			StartAt: time.Now(), EndAt: time.Now().Add(24 * time.Hour),
			RuleConfig: []byte(`{"tiers":[]}`),
		}
	}
	if err := func() error { in := base(); return in.Validate() }(); err != nil {
		t.Fatalf("合法入参不应报错: %v", err)
	}
	cases := []struct {
		name string
		mod  func(*CampaignInput)
	}{
		{"code 为空", func(in *CampaignInput) { in.Code = "" }},
		{"code 含大写", func(in *CampaignInput) { in.Code = "DailyChest" }},
		{"标题为空", func(in *CampaignInput) { in.Title = "" }},
		{"类型非法", func(in *CampaignInput) { in.CampaignType = "lottery" }},
		{"时间窗反了", func(in *CampaignInput) { in.StartAt, in.EndAt = in.EndAt, in.StartAt }},
		{"预算为负", func(in *CampaignInput) { in.MaxBudgetAmount = -1 }},
		{"规则不是 JSON", func(in *CampaignInput) { in.RuleConfig = []byte(`{`) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := base()
			c.mod(&in)
			if err := in.Validate(); err == nil {
				t.Fatal("应报校验错误")
			}
		})
	}
}
