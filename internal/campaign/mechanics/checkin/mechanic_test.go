package checkin

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// fakeProgressStore 是 campaign.ProgressStore 的内存实现，供 Evaluate 纯逻辑单测。
type fakeProgressStore struct {
	values map[string]int64
	err    error
}

func (f *fakeProgressStore) Add(_ context.Context, _ *gorm.DB, _, _ int64, _, _ string, _ int64, _ string, _ time.Time) error {
	return nil
}

func (f *fakeProgressStore) Set(_ context.Context, _ *gorm.DB, _, _ int64, _, _ string, _ int64, _ string, _ time.Time) error {
	return nil
}

func (f *fakeProgressStore) Get(_ context.Context, _, _ int64, _, _ string) (int64, error) {
	return 0, nil
}

func (f *fakeProgressStore) Snapshot(_ context.Context, _, _ int64, _ string) (map[string]int64, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := make(map[string]int64, len(f.values))
	for k, v := range f.values {
		out[k] = v
	}
	return out, nil
}

// newCampaign 用给定 rule_config 构造活动对象。
func newCampaign(t *testing.T, rule string) *campaign.Campaign {
	t.Helper()
	if !json.Valid([]byte(rule)) {
		t.Fatalf("测试配置不是合法 JSON: %s", rule)
	}
	return &campaign.Campaign{ID: 1, Code: "checkin_test", RuleConfig: json.RawMessage(rule)}
}

const validRule = `{
	"cycle": {"kind": "daily"},
	"daily_reward": {"type": "bonus_coins", "coins": 10},
	"streak": [
		{"days": 3, "reward": {"type": "bonus_coins", "coins": 30}},
		{"days": 7, "reward": {"type": "bonus_coins", "coins": 80}},
		{"days": 30, "reward": {"type": "bonus_coins", "coins": 500}}
	]
}`

func TestOnEventDelta(t *testing.T) {
	m := New()
	c := newCampaign(t, validRule)
	ctx := context.Background()

	t.Run("默认增量 1", func(t *testing.T) {
		deltas, err := m.OnEvent(ctx, nil, c, campaign.Event{Topic: "checkin.completed"})
		if err != nil {
			t.Fatalf("OnEvent 报错: %v", err)
		}
		if len(deltas) != 1 || deltas[0].MetricKey != metricCheckinDays || deltas[0].Delta != 1 {
			t.Fatalf("增量 = %+v, want checkin_days/1", deltas)
		}
	})

	t.Run("取 props.delta", func(t *testing.T) {
		deltas, err := m.OnEvent(ctx, nil, c, campaign.Event{
			Topic: "checkin.completed",
			Props: map[string]any{"delta": int64(5)},
		})
		if err != nil {
			t.Fatalf("OnEvent 报错: %v", err)
		}
		if len(deltas) != 1 || deltas[0].Delta != 5 {
			t.Fatalf("增量 = %+v, want delta=5", deltas)
		}
	})

	t.Run("其它主题忽略", func(t *testing.T) {
		deltas, err := m.OnEvent(ctx, nil, c, campaign.Event{Topic: "reading.heartbeat"})
		if err != nil || deltas != nil {
			t.Fatalf("其它主题应返回 nil,nil, 实际 (%+v, %v)", deltas, err)
		}
	})
}

func TestEvaluateNodes(t *testing.T) {
	m := New()
	c := newCampaign(t, validRule)
	ctx := context.Background()

	cases := []struct {
		streak int
		want   []string
	}{
		{0, nil},                           // 未签到：无节点
		{1, []string{"daily"}},             // 当天签到：仅每日奖励
		{2, []string{"daily"}},             // 连签 2 天：仍只有 daily
		{3, []string{"daily", "streak_3"}}, // 解锁 3 天
		{7, []string{"daily", "streak_3", "streak_7"}},
		{30, []string{"daily", "streak_3", "streak_7", "streak_30"}},
	}
	for _, tc := range cases {
		env := &campaign.Env{Progress: &fakeProgressStore{values: map[string]int64{metricCheckinDays: int64(tc.streak)}}}
		nodes, err := m.Evaluate(ctx, env, c, 9, "20260101")
		if err != nil {
			t.Fatalf("连签 %d 求值报错: %v", tc.streak, err)
		}
		if len(nodes) != len(tc.want) {
			t.Fatalf("连签 %d 节点数 = %d, want %d (%+v)", tc.streak, len(nodes), len(tc.want), nodes)
		}
		for i, k := range tc.want {
			if nodes[i].Key != k {
				t.Fatalf("连签 %d 第 %d 个节点 = %q, want %q", tc.streak, i, nodes[i].Key, k)
			}
		}
	}
}

func TestEvaluateNodeContent(t *testing.T) {
	m := New()
	c := newCampaign(t, validRule)
	env := &campaign.Env{Progress: &fakeProgressStore{values: map[string]int64{metricCheckinDays: 7}}}
	nodes, err := m.Evaluate(context.Background(), env, c, 9, "20260101")
	if err != nil {
		t.Fatalf("Evaluate 报错: %v", err)
	}
	// daily 节点：目标 1、奖励为每日奖励。
	if nodes[0].Key != "daily" || nodes[0].Target != 1 || nodes[0].Reward.Type != "bonus_coins" || nodes[0].Reward.Coins != 10 {
		t.Fatalf("daily 节点内容错误: %+v", nodes[0])
	}
	// streak_7 节点：目标 7、奖励 80 币。
	var s7 *campaign.ClaimNode
	for i := range nodes {
		if nodes[i].Key == "streak_7" {
			s7 = &nodes[i]
		}
	}
	if s7 == nil || s7.Target != 7 || s7.Reward.Coins != 80 {
		t.Fatalf("streak_7 节点内容错误: %+v", s7)
	}
}

func TestEvaluatePropagatesError(t *testing.T) {
	m := New()
	c := newCampaign(t, validRule)
	env := &campaign.Env{Progress: &fakeProgressStore{err: errSentinel}}
	if _, err := m.Evaluate(context.Background(), env, c, 9, "20260101"); err == nil {
		t.Fatal("进度存储报错应向上抛出")
	}
}

var errSentinel = &fakeError{"snapshot failed"}

type fakeError struct{ msg string }

func (e *fakeError) Error() string { return e.msg }

// cleanCheckins 清空签到表——testdb.reset 的 truncate 列表不含该表。
func cleanCheckins(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Exec("DELETE FROM user_campaign_checkins").Error; err != nil {
		t.Fatalf("清理签到表失败: %v", err)
	}
}

// envAt 构造带固定时刻与 DB 的运行环境。
func envAt(db *gorm.DB, at time.Time) *campaign.Env {
	fixed := at
	return &campaign.Env{DB: db, Loc: time.UTC, Now: func() time.Time { return fixed }}
}

// TestCheckinFlow 覆盖首次签到、同日幂等重放、连续签到递增、断签重置。
func TestCheckinFlow(t *testing.T) {
	db := testdb.Start(t)
	cleanCheckins(t, db)
	m := New()
	c := newCampaign(t, validRule)
	ctx := context.Background()
	day := func(d int) time.Time { return time.Date(2026, 1, d, 10, 0, 0, 0, time.UTC) }

	// 第 1 天：首次签到，连签 1。
	r1, err := m.Checkin(ctx, envAt(db, day(1)), c, 7)
	if err != nil {
		t.Fatalf("第 1 天签到报错: %v", err)
	}
	if r1.Replayed || r1.StreakDays != 1 || r1.Date != "2026-01-01" {
		t.Fatalf("第 1 天结果 = %+v, want streak=1 replayed=false", r1)
	}

	// 第 1 天重复签到：幂等重放，连签仍 1，不新增记录。
	r1b, err := m.Checkin(ctx, envAt(db, day(1)), c, 7)
	if err != nil {
		t.Fatalf("同日重复签到报错: %v", err)
	}
	if !r1b.Replayed || r1b.StreakDays != 1 {
		t.Fatalf("同日重复结果 = %+v, want replayed=true streak=1", r1b)
	}
	var cnt int64
	if err := db.Raw("SELECT count(*) FROM user_campaign_checkins WHERE campaign_id=? AND user_id=?", c.ID, 7).Row().Scan(&cnt); err != nil {
		t.Fatalf("统计签到记录失败: %v", err)
	}
	if cnt != 1 {
		t.Fatalf("同日重复后记录数 = %d, want 1", cnt)
	}

	// 第 2 天：连续签到，连签 2。
	r2, err := m.Checkin(ctx, envAt(db, day(2)), c, 7)
	if err != nil || r2.StreakDays != 2 || r2.Replayed {
		t.Fatalf("第 2 天结果 = %+v (err=%v), want streak=2", r2, err)
	}

	// 第 4 天（跳过第 3 天）：断签，连签重置为 1。
	r4, err := m.Checkin(ctx, envAt(db, day(4)), c, 7)
	if err != nil || r4.StreakDays != 1 || r4.Replayed {
		t.Fatalf("断签后结果 = %+v (err=%v), want streak=1", r4, err)
	}
}

// TestCheckinInvalidUser 验证无效用户被拒绝。
func TestCheckinInvalidUser(t *testing.T) {
	m := New()
	c := newCampaign(t, validRule)
	if _, err := m.Checkin(context.Background(), nil, c, 0); err == nil {
		t.Fatal("用户无效应报错")
	}
}

// TestState 覆盖签到日历的当月日期、连签天数与可领取节点。
func TestState(t *testing.T) {
	db := testdb.Start(t)
	cleanCheckins(t, db)
	m := New()
	c := newCampaign(t, validRule)
	ctx := context.Background()
	day := func(d int) time.Time { return time.Date(2026, 1, d, 10, 0, 0, 0, time.UTC) }

	// 连续签到 1、2、3 号，连签达到 3。
	for _, d := range []int{1, 2, 3} {
		if _, err := m.Checkin(ctx, envAt(db, day(d)), c, 42); err != nil {
			t.Fatalf("第 %d 天签到报错: %v", d, err)
		}
	}

	st, err := m.State(ctx, envAt(db, day(3)), c, 42)
	if err != nil {
		t.Fatalf("State 报错: %v", err)
	}
	if st.Month != "2026-01" {
		t.Fatalf("Month = %q, want 2026-01", st.Month)
	}
	if len(st.Days) != 3 || st.Days[0] != "2026-01-01" || st.Days[2] != "2026-01-03" {
		t.Fatalf("Days = %+v, want 01/02/03", st.Days)
	}
	if st.StreakDays != 3 {
		t.Fatalf("StreakDays = %d, want 3", st.StreakDays)
	}
	// daily + streak_3 两个节点。
	if len(st.Nodes) != 2 || st.Nodes[0].Key != "daily" || st.Nodes[1].Key != "streak_3" {
		t.Fatalf("Nodes = %+v, want daily/streak_3", st.Nodes)
	}
}
