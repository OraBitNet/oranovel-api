package task

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
)

// fakeProgressStore 是 campaign.ProgressStore 的内存实现，供单测使用。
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
	return &campaign.Campaign{ID: 1, Code: "test", RuleConfig: json.RawMessage(rule)}
}

func singleDelta(t *testing.T, deltas []campaign.ProgressDelta) campaign.ProgressDelta {
	t.Helper()
	if len(deltas) != 1 {
		t.Fatalf("进度增量条数 = %d, want 1 (%+v)", len(deltas), deltas)
	}
	return deltas[0]
}

func TestOnEventFilterAndDelta(t *testing.T) {
	const rule = `{
		"metric": {"key": "read_seconds", "event": "reading.heartbeat", "aggregate": "sum",
			"filter": {"media_type": "novel", "series_id": 42}},
		"tiers": [{"key": "t1", "target": 300, "reward": {"type": "bonus_coins", "coins": 10}}]
	}`
	m := New()
	c := newCampaign(t, rule)
	ctx := context.Background()

	t.Run("主题匹配且 filter 命中，取 effective_seconds", func(t *testing.T) {
		deltas, err := m.OnEvent(ctx, nil, c, campaign.Event{
			Topic: "reading.heartbeat",
			Props: map[string]any{"media_type": "novel", "series_id": int64(42), "effective_seconds": int64(60)},
		})
		if err != nil {
			t.Fatalf("OnEvent 报错: %v", err)
		}
		d := singleDelta(t, deltas)
		if d.MetricKey != "read_seconds" || d.Delta != 60 {
			t.Fatalf("增量 = %+v, want read_seconds/60", d)
		}
	})

	t.Run("filter 不匹配（媒体类型不符）丢弃", func(t *testing.T) {
		deltas, err := m.OnEvent(ctx, nil, c, campaign.Event{
			Topic: "reading.heartbeat",
			Props: map[string]any{"media_type": "comic", "series_id": int64(42), "effective_seconds": int64(60)},
		})
		if err != nil || deltas != nil {
			t.Fatalf("filter 不匹配应返回 nil,nil, 实际 (%+v, %v)", deltas, err)
		}
	})

	t.Run("filter 数字比较不匹配（series_id 不同）丢弃", func(t *testing.T) {
		deltas, err := m.OnEvent(ctx, nil, c, campaign.Event{
			Topic: "reading.heartbeat",
			Props: map[string]any{"media_type": "novel", "series_id": int64(43), "effective_seconds": int64(60)},
		})
		if err != nil || deltas != nil {
			t.Fatalf("series_id 不符应返回 nil,nil, 实际 (%+v, %v)", deltas, err)
		}
	})

	t.Run("主题不匹配丢弃", func(t *testing.T) {
		deltas, err := m.OnEvent(ctx, nil, c, campaign.Event{
			Topic: "chapter.finished",
			Props: map[string]any{"media_type": "novel", "series_id": int64(42), "effective_seconds": int64(60)},
		})
		if err != nil || deltas != nil {
			t.Fatalf("主题不符应返回 nil,nil, 实际 (%+v, %v)", deltas, err)
		}
	})

	t.Run("优先取 delta", func(t *testing.T) {
		deltas, err := m.OnEvent(ctx, nil, c, campaign.Event{
			Topic: "reading.heartbeat",
			Props: map[string]any{"media_type": "novel", "series_id": int64(42), "delta": int64(5), "effective_seconds": int64(60)},
		})
		if err != nil {
			t.Fatalf("OnEvent 报错: %v", err)
		}
		if d := singleDelta(t, deltas); d.Delta != 5 {
			t.Fatalf("应优先取 delta=5, 实际 %d", d.Delta)
		}
	})
}

func TestOnEventCountAggregate(t *testing.T) {
	const rule = `{
		"metric": {"key": "chapter_count", "event": "reading.heartbeat", "aggregate": "count"},
		"tiers": [{"key": "t1", "target": 10, "reward": {"type": "bonus_coins", "coins": 10}}]
	}`
	m := New()
	c := newCampaign(t, rule)
	deltas, err := m.OnEvent(context.Background(), nil, c, campaign.Event{
		Topic: "reading.heartbeat",
		Props: map[string]any{"effective_seconds": int64(60)},
	})
	if err != nil {
		t.Fatalf("OnEvent 报错: %v", err)
	}
	d := singleDelta(t, deltas)
	if d.MetricKey != "chapter_count" || d.Delta != 1 {
		t.Fatalf("count 聚合增量 = %+v, want chapter_count/1", d)
	}
}

func TestEvaluateNodeCounts(t *testing.T) {
	const rule = `{
		"metric": {"key": "read_seconds", "event": "reading.heartbeat", "aggregate": "sum"},
		"tiers": [
			{"key": "t300", "target": 300, "reward": {"type": "bonus_coins", "coins": 10}},
			{"key": "t600", "target": 600, "reward": {"type": "bonus_coins", "coins": 20}}
		]
	}`
	m := New()
	c := newCampaign(t, rule)
	ctx := context.Background()

	cases := []struct {
		progress int64
		want     int
	}{
		{299, 0},
		{300, 1},
		{600, 2},
	}
	for _, tc := range cases {
		env := &campaign.Env{Progress: &fakeProgressStore{values: map[string]int64{"read_seconds": tc.progress}}}
		nodes, err := m.Evaluate(ctx, env, c, 9, "20260101")
		if err != nil {
			t.Fatalf("进度 %d 求值报错: %v", tc.progress, err)
		}
		if len(nodes) != tc.want {
			t.Fatalf("进度 %d 节点数 = %d, want %d (%+v)", tc.progress, len(nodes), tc.want, nodes)
		}
	}
}

func TestEvaluateNodeContent(t *testing.T) {
	const rule = `{
		"metric": {"key": "read_seconds"},
		"tiers": [{"key": "t300", "target": 300, "reward": {"type": "bonus_coins", "coins": 10}}]
	}`
	m := New()
	c := newCampaign(t, rule)
	env := &campaign.Env{Progress: &fakeProgressStore{values: map[string]int64{"read_seconds": 500}}}
	nodes, err := m.Evaluate(context.Background(), env, c, 9, "20260101")
	if err != nil {
		t.Fatalf("Evaluate 报错: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("节点数 = %d, want 1", len(nodes))
	}
	n := nodes[0]
	if n.Key != "t300" || n.Target != 300 || n.Reward.Type != "bonus_coins" {
		t.Fatalf("节点内容 = %+v, want t300/300/bonus_coins", n)
	}
	if n.Meta["metric"] != "read_seconds" {
		t.Fatalf("节点 Meta.metric = %v, want read_seconds", n.Meta["metric"])
	}
}

func TestEvaluatePropagatesSnapshotError(t *testing.T) {
	const rule = `{"tiers":[{"key":"t1","target":300,"reward":{"type":"bonus_coins","coins":10}}]}`
	m := New()
	c := newCampaign(t, rule)
	env := &campaign.Env{Progress: &fakeProgressStore{err: errSentinel}}
	if _, err := m.Evaluate(context.Background(), env, c, 9, "20260101"); err == nil {
		t.Fatal("进度存储报错应向上抛出")
	}
}

// errSentinel 用于验证错误透传。
var errSentinel = &fakeError{"snapshot failed"}

type fakeError struct{ msg string }

func (e *fakeError) Error() string { return e.msg }
