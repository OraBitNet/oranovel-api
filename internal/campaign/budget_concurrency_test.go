package campaign_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// 预算熔断的并发正确性：这是阶段 9 的核心验收项。
//
// 直接 `go test -race ./internal/campaign/...` 会执行本文件（不依赖
// integration 构建标记），无 Docker 时 testdb.Start 自动 t.Skip。

func logger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newLedger(t *testing.T, db *gorm.DB) *ledger.Service {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.UTC
	}
	return ledger.NewService(db, loc, logger())
}

func newService(t *testing.T, db *gorm.DB) *campaign.Service {
	t.Helper()
	return campaign.NewService(campaign.Options{
		DB:     db,
		Ledger: newLedger(t, db),
		Log:    logger(),
		Loc:    time.UTC,
	})
}

// seedCampaign 建一个 reader_task 活动，预算与单档奖励由调用方指定。
func seedCampaign(t *testing.T, db *gorm.DB, code string, maxBudget, coins int64) *campaign.Campaign {
	t.Helper()
	var c campaign.Campaign
	err := db.Raw(`
		INSERT INTO campaigns (code, title, campaign_type, status, start_at, end_at,
		                       max_budget_amount, rule_config)
		VALUES (?, '开发测试活动', 'reader_task', 'active',
		        now() - interval '1 day', now() + interval '1 day', ?,
		        ?::jsonb)
		RETURNING id, code, status, max_budget_amount, used_budget_amount`,
		code, maxBudget,
		fmt.Sprintf(`{"tiers":[{"key":"t","minutes":1,"coins":%d,"expire_days":7}]}`, coins)).
		Scan(&c).Error
	if err != nil {
		t.Fatalf("建活动失败: %v", err)
	}
	return &c
}

// markClaimable 直接写入可达标的进度行（跳过 Redis 心跳，专注测预算路径）。
func markClaimable(t *testing.T, db *gorm.DB, campaignID, userID int64, cycle string) {
	t.Helper()
	err := db.Exec(`
		INSERT INTO user_campaign_claims
			(campaign_id, user_id, tier_key, cycle_key, progress_val, target_val, status)
		VALUES (?, ?, 't', ?, 60, 60, 'claimable')
		ON CONFLICT (campaign_id, user_id, tier_key, cycle_key)
		DO UPDATE SET status = 'claimable'`,
		campaignID, userID, cycle).Error
	if err != nil {
		t.Fatalf("写入进度行失败: %v", err)
	}
}

// TestConcurrentClaimsNeverOverspend 是铁律 4 的验收测试：
// 20 个不同用户抢 10 个名额，恰好 10 个成功，账本总额绝不超发。
func TestConcurrentClaimsNeverOverspend(t *testing.T) {
	db := testdb.Start(t)
	svc := newService(t, db)
	camp := seedCampaign(t, db, "overspend_probe", 100, 10)

	const (
		users   = 20
		reward  = int64(10)
		budget  = int64(100)
		workers = users
	)
	cycle := "20261114"
	ctx := context.Background()
	for i := int64(1); i <= users; i++ {
		markClaimable(t, db, camp.ID, i, cycle)
	}

	var (
		mu       sync.Mutex
		okCount  int
		broken   int
		otherErr []error
	)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := int64(1); i <= users; i++ {
		wg.Add(1)
		go func(uid int64) {
			defer wg.Done()
			<-start // 同一时刻起跑，最大化 CAS 争用
			_, err := svc.ClaimTier(ctx, uid, camp.Code, "t", cycle)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				okCount++
			case errors.Is(err, campaign.ErrCircuitBroken):
				broken++
			default:
				otherErr = append(otherErr, fmt.Errorf("user %d: %w", uid, err))
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if len(otherErr) > 0 {
		t.Fatalf("出现非熔断类错误: %v", otherErr)
	}
	if want := int(budget / reward); okCount != want {
		t.Fatalf("成功领取 = %d, want %d（预算只够 %d 次）", okCount, want, want)
	}
	if broken != workers-okCount {
		t.Fatalf("熔断失败 = %d, want %d", broken, workers-okCount)
	}

	// 活动必须被精确熔断，且已用额度不超过上限。
	var got struct {
		Status string `gorm:"column:status"`
		Used   int64  `gorm:"column:used_budget_amount"`
	}
	if err := db.Raw(`SELECT status, used_budget_amount FROM campaigns WHERE id = ?`,
		camp.ID).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	if got.Used != budget {
		t.Fatalf("已用额度 = %d, want %d", got.Used, budget)
	}
	if got.Status != campaign.StatusCircuitBroken {
		t.Fatalf("活动状态 = %s, want %s", got.Status, campaign.StatusCircuitBroken)
	}

	// 账本对账：赠币入账总额必须等于已用额度。
	var bonus int64
	if err := db.Raw(`SELECT COALESCE(SUM(delta_minor),0) FROM ledger_entries
		WHERE asset = 'coins_bonus' AND delta_minor > 0`).Scan(&bonus).Error; err != nil {
		t.Fatal(err)
	}
	if bonus != budget {
		t.Fatalf("赠币总额 = %d, want %d（绝不超发）", bonus, budget)
	}

	// 批次表对账：批次总额同样必须等于预算。
	var lots int64
	if err := db.Raw(`SELECT COALESCE(SUM(initial_coins),0) FROM user_bonus_coin_lots`).
		Scan(&lots).Error; err != nil {
		t.Fatal(err)
	}
	if lots != budget {
		t.Fatalf("赠币批次总额 = %d, want %d", lots, budget)
	}

	// 失败用户的档位必须留在 claimable（未占额度、未被误标已领取）。
	var stillClaimable int64
	if err := db.Raw(`SELECT COUNT(*) FROM user_campaign_claims
		WHERE campaign_id = ? AND status = 'claimable'`, camp.ID).Scan(&stillClaimable).Error; err != nil {
		t.Fatal(err)
	}
	if stillClaimable != int64(workers-okCount) {
		t.Fatalf("剩余可领取档位 = %d, want %d", stillClaimable, workers-okCount)
	}

	// 断言没有任何一次「先查后改」造成的超发：已用额度、账本、批次三者相等。
	var claimed int64
	if err := db.Raw(`SELECT COUNT(*) FROM user_campaign_claims
		WHERE campaign_id = ? AND status = 'claimed'`, camp.ID).Scan(&claimed).Error; err != nil {
		t.Fatal(err)
	}
	if claimed != int64(okCount) {
		t.Fatalf("已领取记录 = %d, want %d", claimed, okCount)
	}
}

// TestConcurrentSameUserClaimsOnce 同一用户并发狂点只成功一次。
func TestConcurrentSameUserClaimsOnce(t *testing.T) {
	db := testdb.Start(t)
	svc := newService(t, db)
	camp := seedCampaign(t, db, "single_user_probe", 1000, 10)

	const workers = 20
	cycle := "20261114"
	ctx := context.Background()
	markClaimable(t, db, camp.ID, 7, cycle)

	var (
		mu      sync.Mutex
		okCount int
		errs    []error
	)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := svc.ClaimTier(ctx, 7, camp.Code, "t", cycle)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				okCount++
				return
			}
			if !errors.Is(err, campaign.ErrAlreadyClaimed) {
				errs = append(errs, err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("非预期错误: %v", errs)
	}
	if okCount != 1 {
		t.Fatalf("成功领取 = %d, want 1", okCount)
	}

	var used int64
	if err := db.Raw(`SELECT used_budget_amount FROM campaigns WHERE id = ?`, camp.ID).
		Scan(&used).Error; err != nil {
		t.Fatal(err)
	}
	if used != 10 {
		t.Fatalf("已用额度 = %d, want 10（只该扣一次）", used)
	}
	var lots int64
	if err := db.Raw(`SELECT COUNT(*) FROM user_bonus_coin_lots WHERE user_id = 7`).
		Scan(&lots).Error; err != nil {
		t.Fatal(err)
	}
	if lots != 1 {
		t.Fatalf("赠币批次数 = %d, want 1", lots)
	}
}

// TestClaimNotReached 未达标不能领。
func TestClaimNotReached(t *testing.T) {
	db := testdb.Start(t)
	svc := newService(t, db)
	camp := seedCampaign(t, db, "not_reached_probe", 0, 10)
	cycle := "20261114"
	ctx := context.Background()

	if err := db.Exec(`
		INSERT INTO user_campaign_claims
			(campaign_id, user_id, tier_key, cycle_key, progress_val, target_val, status)
		VALUES (?, 5, 't', ?, 0, 60, 'in_progress')`, camp.ID, cycle).Error; err != nil {
		t.Fatal(err)
	}
	_, err := svc.ClaimTier(ctx, 5, camp.Code, "t", cycle)
	if !errors.Is(err, campaign.ErrTierNotReached) {
		t.Fatalf("err = %v, want ErrTierNotReached", err)
	}
	var used int64
	db.Raw(`SELECT used_budget_amount FROM campaigns WHERE id = ?`, camp.ID).Scan(&used)
	if used != 0 {
		t.Fatalf("未达标却占用了预算: %d", used)
	}
}

// TestClaimUnknownTier 档位不存在时报错。
func TestClaimUnknownTier(t *testing.T) {
	db := testdb.Start(t)
	svc := newService(t, db)
	camp := seedCampaign(t, db, "unknown_tier_probe", 0, 10)
	if _, err := svc.ClaimTier(context.Background(), 1, camp.Code, "nope", "20261114"); !errors.Is(err, campaign.ErrTierUnknown) {
		t.Fatalf("err = %v, want ErrTierUnknown", err)
	}
}

// TestClaimInactiveCampaign 暂停中的活动不能发放。
func TestClaimInactiveCampaign(t *testing.T) {
	db := testdb.Start(t)
	svc := newService(t, db)
	camp := seedCampaign(t, db, "inactive_probe", 0, 10)
	if err := db.Exec(`UPDATE campaigns SET status = 'paused' WHERE id = ?`, camp.ID).Error; err != nil {
		t.Fatal(err)
	}
	cycle := "20261114"
	markClaimable(t, db, camp.ID, 1, cycle)
	if _, err := svc.ClaimTier(context.Background(), 1, camp.Code, "t", cycle); !errors.Is(err, campaign.ErrCampaignInactive) {
		t.Fatalf("err = %v, want ErrCampaignInactive", err)
	}
}

// TestBudgetRejectsPartialWithoutCircuit 剩余额度不够本次奖励时拒绝，
// 但**不**把活动置为熔断（剩下的小额奖励仍然可以发）。
func TestBudgetRejectsPartialWithoutCircuit(t *testing.T) {
	db := testdb.Start(t)
	svc := newService(t, db)
	// 预算 15，单档 10：第一次成功（剩 5），第二次放不进去。
	camp := seedCampaign(t, db, "partial_probe", 15, 10)
	cycle := "20261114"
	ctx := context.Background()
	markClaimable(t, db, camp.ID, 1, cycle)
	markClaimable(t, db, camp.ID, 2, cycle)

	if _, err := svc.ClaimTier(ctx, 1, camp.Code, "t", cycle); err != nil {
		t.Fatalf("第一次领取应成功: %v", err)
	}
	if _, err := svc.ClaimTier(ctx, 2, camp.Code, "t", cycle); !errors.Is(err, campaign.ErrCircuitBroken) {
		t.Fatalf("第二次应因额度不足失败, err = %v", err)
	}
	var got struct {
		Status string `gorm:"column:status"`
		Used   int64  `gorm:"column:used_budget_amount"`
	}
	db.Raw(`SELECT status, used_budget_amount FROM campaigns WHERE id = ?`, camp.ID).Scan(&got)
	if got.Used != 10 {
		t.Fatalf("已用额度 = %d, want 10", got.Used)
	}
	if got.Status != campaign.StatusActive {
		t.Fatalf("状态 = %s，额度不足不该熔断（仍有 5 币可发小额奖励）", got.Status)
	}
}

// TestRepairPendingGrants 发币失败留在 grant_pending 的记录会被补发且不重复。
func TestRepairPendingGrants(t *testing.T) {
	db := testdb.Start(t)
	svc := newService(t, db)
	camp := seedCampaign(t, db, "repair_probe", 0, 25)
	cycle := "20261114"
	ctx := context.Background()

	// 模拟「额度已占、发币失败」：直接写 grant_pending。
	if err := db.Exec(`
		INSERT INTO user_campaign_claims
			(campaign_id, user_id, tier_key, cycle_key, progress_val, target_val, status)
		VALUES (?, 3, 't', ?, 1, 0, 'grant_pending')`, camp.ID, cycle).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`UPDATE campaigns SET used_budget_amount = 25 WHERE id = ?`, camp.ID).Error; err != nil {
		t.Fatal(err)
	}

	n, err := svc.RepairPendingGrants(ctx, 100)
	if err != nil {
		t.Fatalf("RepairPendingGrants: %v", err)
	}
	if n != 1 {
		t.Fatalf("补发条数 = %d, want 1", n)
	}
	// 再跑一次：已经 claimed，不应重复补发。
	if n, err := svc.RepairPendingGrants(ctx, 100); err != nil || n != 0 {
		t.Fatalf("二次补发 = (%d, %v), want (0, nil)", n, err)
	}
	var lots int64
	db.Raw(`SELECT COUNT(*) FROM user_bonus_coin_lots WHERE user_id = 3`).Scan(&lots)
	if lots != 1 {
		t.Fatalf("赠币批次数 = %d, want 1（绝不重复发币）", lots)
	}
	var used int64
	db.Raw(`SELECT used_budget_amount FROM campaigns WHERE id = ?`, camp.ID).Scan(&used)
	if used != 25 {
		t.Fatalf("已用额度 = %d, want 25（补发不再占用额度）", used)
	}
}

// TestSetStatusAndResetBudget 熔断后必须先重置预算才能恢复。
func TestSetStatusAndResetBudget(t *testing.T) {
	db := testdb.Start(t)
	svc := newService(t, db)
	camp := seedCampaign(t, db, "status_probe", 100, 10)
	ctx := context.Background()

	if err := db.Exec(`UPDATE campaigns SET status = 'circuit_broken', used_budget_amount = 100 WHERE id = ?`,
		camp.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetStatus(ctx, camp.ID, campaign.StatusActive); err == nil {
		t.Fatal("熔断中的活动不允许直接恢复为 active")
	}
	c, err := svc.ResetBudget(ctx, camp.ID)
	if err != nil {
		t.Fatalf("ResetBudget: %v", err)
	}
	if c.Status != campaign.StatusActive || c.UsedBudgetAmount != 0 {
		t.Fatalf("重置后 = %+v，期望 active 且额度归零", c)
	}
	if _, err := svc.SetStatus(ctx, camp.ID, campaign.StatusPaused); err != nil {
		t.Fatalf("正常状态切换失败: %v", err)
	}
}

// TestAdminInputRejectsReaderTaskWithBadTiers 阅读宝箱的档位非法时不许建活动。
func TestAdminInputRejectsReaderTaskWithBadTiers(t *testing.T) {
	db := testdb.Start(t)
	svc := newService(t, db)
	_, err := svc.CreateCampaign(context.Background(), campaign.CampaignInput{
		Code: "bad_chest", Title: "坏宝箱", CampaignType: campaign.TypeReaderTask,
		StartAt: time.Now(), EndAt: time.Now().Add(time.Hour),
		RuleConfig: []byte(`{"tiers":[{"key":"x","minutes":5,"coins":0}]}`),
	})
	if err == nil {
		t.Fatal("档位赠币为 0 的活动应被拒绝")
	}
}
