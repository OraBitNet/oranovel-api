package campaign_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// engineCycle 返回站点 UTC 当日周期键（与 newRegistryService 的 Loc=UTC 一致）。
func engineCycle() string { return time.Now().UTC().Format("20060102") }

// cleanEngineTables 清空引擎新增、但 testdb.reset 未纳入 truncate 列表的表。
func cleanEngineTables(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, tbl := range []string{"user_campaign_progress", "campaign_event_ledger", "user_campaign_checkins"} {
		if err := db.Exec("DELETE FROM " + tbl).Error; err != nil {
			t.Fatalf("清理表 %s 失败: %v", tbl, err)
		}
	}
}

// seedEngineCampaign 插入一个 active 的 task 活动（周期 daily，两档 60/120 秒），返回快照。
func seedEngineCampaign(t *testing.T, db *gorm.DB, code string, budget int64) *campaign.Campaign {
	t.Helper()
	rule := `{"metric":{"key":"read_seconds","event":"reading.heartbeat","aggregate":"sum"},` +
		`"cycle":{"kind":"daily"},"tiers":[` +
		`{"key":"t1","target":60,"reward":{"type":"bonus_coins","coins":10}},` +
		`{"key":"t2","target":120,"reward":{"type":"bonus_coins","coins":20}}]}`
	var c campaign.Campaign
	err := db.Raw(`
		INSERT INTO campaigns (code, title, campaign_type, status, start_at, end_at,
		                       max_budget_amount, rule_config)
		VALUES (?, '引擎测试活动', 'task', 'active',
		        now() - interval '1 day', now() + interval '1 day', ?, ?::jsonb)
		RETURNING id, code, campaign_type, status`, code, budget, rule).Scan(&c).Error
	if err != nil {
		t.Fatalf("建活动失败: %v", err)
	}
	return &c
}

// setEngineProgress 直接写入某用户某周期的进度行。
func setEngineProgress(t *testing.T, db *gorm.DB, campaignID, userID int64, metric, cycle string, value int64) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO user_campaign_progress (campaign_id, user_id, metric_key, cycle_key, value, updated_at)
		VALUES (?, ?, ?, ?, ?, now())
		ON CONFLICT (campaign_id, user_id, metric_key, cycle_key)
		DO UPDATE SET value = EXCLUDED.value`,
		campaignID, userID, metric, cycle, value).Error; err != nil {
		t.Fatalf("写进度失败: %v", err)
	}
}

// TestEngineListAndDetail 覆盖活动列表与详情：全量档位、进度与状态、匿名访问。
func TestEngineListAndDetail(t *testing.T) {
	db := testdb.Start(t)
	cleanEngineTables(t, db)
	svc := newRegistryService(t, db, nil)
	camp := seedEngineCampaign(t, db, "engine_list", 0)
	cycle := engineCycle()
	setEngineProgress(t, db, camp.ID, 7, "read_seconds", cycle, 60)

	ctx := context.Background()

	// 登录态列表：返回全部档位，t1 达标可领取、t2 进行中。
	views, err := svc.ListCampaignViews(ctx, 7)
	if err != nil {
		t.Fatalf("ListCampaignViews: %v", err)
	}
	if len(views) != 1 {
		t.Fatalf("活动数 = %d, want 1", len(views))
	}
	v := views[0]
	if v.CycleKey != cycle {
		t.Fatalf("cycle_key = %q, want %q", v.CycleKey, cycle)
	}
	if len(v.Nodes) != 2 {
		t.Fatalf("档位数 = %d, want 2（应展示全部档位）", len(v.Nodes))
	}
	if v.Nodes[0].Key != "t1" || v.Nodes[0].Status != campaign.ClaimClaimable || v.Nodes[0].Progress != 60 {
		t.Fatalf("t1 节点 = %+v, want claimable/60", v.Nodes[0])
	}
	if v.Nodes[1].Key != "t2" || v.Nodes[1].Status != campaign.ClaimInProgress {
		t.Fatalf("t2 节点 = %+v, want in_progress", v.Nodes[1])
	}

	// 匿名列表：progress 为空，节点按 0 进度为 in_progress。
	anon, err := svc.ListCampaignViews(ctx, 0)
	if err != nil {
		t.Fatalf("匿名 ListCampaignViews: %v", err)
	}
	if len(anon) != 1 || len(anon[0].Progress) != 0 {
		t.Fatalf("匿名 progress 应为空: %+v", anon)
	}
	if anon[0].Nodes[0].Status != campaign.ClaimInProgress {
		t.Fatalf("匿名 t1 状态 = %q, want in_progress", anon[0].Nodes[0].Status)
	}

	// 详情：进度与状态应与列表一致。
	detail, err := svc.CampaignView(ctx, 7, camp.Code)
	if err != nil {
		t.Fatalf("CampaignView: %v", err)
	}
	if detail.Nodes[0].Progress != 60 || detail.Nodes[0].Status != campaign.ClaimClaimable {
		t.Fatalf("详情 t1 = %+v, want claimable/60", detail.Nodes[0])
	}
}

// TestEngineClaimIdempotent 覆盖领取成功与重复领取幂等（只发一次币）。
func TestEngineClaimIdempotent(t *testing.T) {
	db := testdb.Start(t)
	cleanEngineTables(t, db)
	svc := newRegistryService(t, db, nil)
	camp := seedEngineCampaign(t, db, "engine_claim", 100)
	cycle := engineCycle()
	setEngineProgress(t, db, camp.ID, 5, "read_seconds", cycle, 60)
	ctx := context.Background()

	res, err := svc.ClaimNode(ctx, 5, camp.Code, "t1")
	if err != nil {
		t.Fatalf("首次领取失败: %v", err)
	}
	if res.TierKey != "t1" || res.Coins != 10 {
		t.Fatalf("领取结果 = %+v, want t1/10", res)
	}

	// 重复领取：返回 ErrAlreadyClaimed。
	if _, err := svc.ClaimNode(ctx, 5, camp.Code, "t1"); !errors.Is(err, campaign.ErrAlreadyClaimed) {
		t.Fatalf("重复领取 err = %v, want ErrAlreadyClaimed", err)
	}

	var lots int64
	db.Raw(`SELECT COUNT(*) FROM user_bonus_coin_lots WHERE user_id = 5`).Scan(&lots)
	if lots != 1 {
		t.Fatalf("赠币批次数 = %d, want 1（绝不重复发币）", lots)
	}
	var used int64
	db.Raw(`SELECT used_budget_amount FROM campaigns WHERE id = ?`, camp.ID).Scan(&used)
	if used != 10 {
		t.Fatalf("已用预算 = %d, want 10（只扣一次）", used)
	}
}

// TestEngineClaimBudgetExhausted 覆盖预算耗尽：第一个用户成功，第二个用户熔断。
func TestEngineClaimBudgetExhausted(t *testing.T) {
	db := testdb.Start(t)
	cleanEngineTables(t, db)
	svc := newRegistryService(t, db, nil)
	camp := seedEngineCampaign(t, db, "engine_budget", 15)
	cycle := engineCycle()
	setEngineProgress(t, db, camp.ID, 1, "read_seconds", cycle, 60)
	setEngineProgress(t, db, camp.ID, 2, "read_seconds", cycle, 60)
	ctx := context.Background()

	if _, err := svc.ClaimNode(ctx, 1, camp.Code, "t1"); err != nil {
		t.Fatalf("用户 1 领取应成功: %v", err)
	}
	if _, err := svc.ClaimNode(ctx, 2, camp.Code, "t1"); !errors.Is(err, campaign.ErrCircuitBroken) {
		t.Fatalf("用户 2 领取 err = %v, want ErrCircuitBroken", err)
	}

	var used int64
	db.Raw(`SELECT used_budget_amount FROM campaigns WHERE id = ?`, camp.ID).Scan(&used)
	if used != 10 {
		t.Fatalf("已用预算 = %d, want 10（绝不超发）", used)
	}
}

// TestEngineClaimNotReached 未达标不能领取。
func TestEngineClaimNotReached(t *testing.T) {
	db := testdb.Start(t)
	cleanEngineTables(t, db)
	svc := newRegistryService(t, db, nil)
	camp := seedEngineCampaign(t, db, "engine_not_reached", 0)
	ctx := context.Background()

	if _, err := svc.ClaimNode(ctx, 9, camp.Code, "t1"); !errors.Is(err, campaign.ErrTierNotReached) {
		t.Fatalf("未达标领取 err = %v, want ErrTierNotReached", err)
	}
}

// seedCheckinCampaign 插入一个 active 的 checkin 活动（日签 + 3 天连签），返回快照。
func seedCheckinCampaign(t *testing.T, db *gorm.DB, code string) *campaign.Campaign {
	t.Helper()
	rule := `{"cycle":{"kind":"daily"},` +
		`"daily_reward":{"type":"bonus_coins","coins":10,"expire_days":7},` +
		`"streak":[{"days":3,"reward":{"type":"bonus_coins","coins":30,"expire_days":7}}]}`
	var c campaign.Campaign
	err := db.Raw(`
		INSERT INTO campaigns (code, title, campaign_type, status, start_at, end_at,
		                       max_budget_amount, rule_config)
		VALUES (?, '签到引擎测试活动', 'checkin', 'active',
		        now() - interval '1 day', now() + interval '1 day', 0, ?::jsonb)
		RETURNING id, code, campaign_type, status`, code, rule).Scan(&c).Error
	if err != nil {
		t.Fatalf("建签到活动失败: %v", err)
	}
	return &c
}

// TestEngineCheckinAutoClaim 覆盖签到后自动发奖：
// 签到落库 + 生成 daily 领取记录（已领/待发），重复签到幂等不再重复发。
func TestEngineCheckinAutoClaim(t *testing.T) {
	db := testdb.Start(t)
	cleanEngineTables(t, db)
	svc := newRegistryService(t, db, nil)
	camp := seedCheckinCampaign(t, db, "engine_checkin")
	ctx := context.Background()

	res, err := svc.Checkin(ctx, 11, camp.Code)
	if err != nil {
		t.Fatalf("签到失败: %v", err)
	}
	if res == nil || res.StreakDays != 1 || res.Replayed {
		t.Fatalf("签到结果 = %+v, want 首次签到 streak=1", res)
	}

	// 签到记录已落库。
	var checkins int64
	db.Raw(`SELECT COUNT(*) FROM user_campaign_checkins WHERE campaign_id = ? AND user_id = ?`,
		camp.ID, 11).Scan(&checkins)
	if checkins != 1 {
		t.Fatalf("签到记录数 = %d, want 1", checkins)
	}

	// 自动发奖：daily 领取记录存在且状态为 claimed（或 grant_pending，取决于奖励配置）。
	var daily struct {
		Status string `gorm:"column:status"`
	}
	if err := db.Raw(`
		SELECT status FROM user_campaign_claims
		WHERE campaign_id = ? AND user_id = ? AND tier_key = 'daily'`,
		camp.ID, 11).Scan(&daily).Error; err != nil {
		t.Fatalf("查询 daily 领取记录失败: %v", err)
	}
	if daily.Status == "" {
		t.Fatalf("未生成 daily 领取记录（自动发奖未生效）")
	}
	if daily.Status != campaign.ClaimClaimed && daily.Status != campaign.ClaimGrantPending {
		t.Fatalf("daily 领取状态 = %q, want claimed 或 grant_pending", daily.Status)
	}

	// 同日重复签到：幂等返回，不报错、不产生第二条 daily 领取记录。
	res2, err := svc.Checkin(ctx, 11, camp.Code)
	if err != nil {
		t.Fatalf("重复签到不应报错: %v", err)
	}
	if !res2.Replayed {
		t.Fatalf("重复签到应标记 Replayed: %+v", res2)
	}
	var claims int64
	db.Raw(`SELECT COUNT(*) FROM user_campaign_claims WHERE campaign_id = ? AND user_id = ? AND tier_key = 'daily'`,
		camp.ID, 11).Scan(&claims)
	if claims != 1 {
		t.Fatalf("daily 领取记录数 = %d, want 1（不重复领取）", claims)
	}
}

// TestEngineCheckinViewProgress 验证签到活动详情页的 checkin_days 进度取自
// user_campaign_checkins 的连签天数，使 daily/streak 节点进度与状态保持一致。
func TestEngineCheckinViewProgress(t *testing.T) {
	db := testdb.Start(t)
	cleanEngineTables(t, db)
	svc := newRegistryService(t, db, nil)
	camp := seedCheckinCampaign(t, db, "engine_checkin_view")
	// 直接写入一条连签 3 天的签到记录（权威来源是 user_campaign_checkins）。
	if err := db.Exec(`
		INSERT INTO user_campaign_checkins (campaign_id, user_id, checkin_date, streak_days)
		VALUES (?, ?, current_date, 3)`, camp.ID, 31).Error; err != nil {
		t.Fatalf("写签到记录失败: %v", err)
	}
	ctx := context.Background()

	view, err := svc.CampaignView(ctx, 31, camp.Code)
	if err != nil {
		t.Fatalf("CampaignView: %v", err)
	}
	if view.Progress["checkin_days"] != 3 {
		t.Fatalf("checkin_days = %d, want 3", view.Progress["checkin_days"])
	}
	var daily, streak *campaign.NodeView
	for i := range view.Nodes {
		switch view.Nodes[i].Key {
		case "daily":
			daily = &view.Nodes[i]
		case "streak_3":
			streak = &view.Nodes[i]
		}
	}
	if daily == nil || daily.Progress != 3 || daily.Status != campaign.ClaimClaimable {
		t.Fatalf("daily 节点 = %+v, want progress=3/claimable", daily)
	}
	if streak == nil || streak.Progress != 3 || streak.Status != campaign.ClaimClaimable {
		t.Fatalf("streak_3 节点 = %+v, want progress=3/claimable", streak)
	}

	// 匿名用户：无 checkin_days，节点按 0 进度为 in_progress。
	anon, err := svc.CampaignView(ctx, 0, camp.Code)
	if err != nil {
		t.Fatalf("匿名 CampaignView: %v", err)
	}
	if _, ok := anon.Progress["checkin_days"]; ok {
		t.Fatalf("匿名 progress 不应包含 checkin_days: %+v", anon.Progress)
	}
	for _, n := range anon.Nodes {
		if n.Key == "daily" && n.Status != campaign.ClaimInProgress {
			t.Fatalf("匿名 daily 状态 = %q, want in_progress", n.Status)
		}
	}
}

// TestHandleEventHeartbeatUsesHotCount 验证阅读心跳走 Redis 热计数：
// 不写 DB 进度表、不写事件账本，但快照（DB + 热计数）能读到该增量。
func TestHandleEventHeartbeatUsesHotCount(t *testing.T) {
	db := testdb.Start(t)
	cleanEngineTables(t, db)
	svc := newRegistryService(t, db, newMiniRedis(t))
	camp := seedEngineCampaign(t, db, "engine_hb", 0)
	cycle := engineCycle()
	ctx := context.Background()

	n, err := svc.HandleEvent(ctx, campaign.Event{
		Key:        "hb:1",
		Topic:      campaign.TopicReadingHeartbeat,
		UserID:     21,
		OccurredAt: time.Now().UTC(),
		Props:      map[string]any{"effective_seconds": int64(30)},
	})
	if err != nil {
		t.Fatalf("HandleEvent: %v", err)
	}
	if n != 1 {
		t.Fatalf("处理活动数 = %d, want 1", n)
	}

	// 高频路径：不直接写 DB 进度表，也不写事件账本。
	var dbRows int64
	db.Raw(`SELECT COUNT(*) FROM user_campaign_progress WHERE campaign_id = ? AND user_id = ?`,
		camp.ID, 21).Scan(&dbRows)
	if dbRows != 0 {
		t.Fatalf("阅读心跳不应直接写 DB 进度, 实际行数 = %d", dbRows)
	}
	var ledgerRows int64
	db.Raw(`SELECT COUNT(*) FROM campaign_event_ledger WHERE campaign_id = ?`, camp.ID).Scan(&ledgerRows)
	if ledgerRows != 0 {
		t.Fatalf("阅读心跳不应写事件账本, 实际行数 = %d", ledgerRows)
	}

	// 热计数可见：快照读到的就是热计数增量。
	snap, err := svc.ProgressStore().Snapshot(ctx, camp.ID, 21, cycle)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap["read_seconds"] != 30 {
		t.Fatalf("热计数 read_seconds = %d, want 30", snap["read_seconds"])
	}
}
