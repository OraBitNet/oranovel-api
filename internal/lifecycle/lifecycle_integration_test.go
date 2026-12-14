//go:build integration

package lifecycle_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/lifecycle"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

type fixture struct {
	svc *lifecycle.Service
	led *ledger.Service
	db  *gorm.DB
	ctx context.Context
	loc *time.Location
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db := testdb.Start(t)
	for _, stmt := range []string{
		"TRUNCATE TABLE service_instances, user_bonus_coin_lots RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE ledger_entries, ledger_transactions, ledger_accounts, financial_flows RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE user_memberships, membership_events RESTART IDENTITY CASCADE",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("准备数据失败: %v", err)
		}
	}
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	led := ledger.NewService(db, loc, log)
	vip := &lifecycle.VIPProvisioner{DB: db}
	svc := lifecycle.NewService(lifecycle.Options{
		DB: db, Ledger: led, Log: log, Loc: loc,
		Provisioners: func(_ context.Context, id string) (contract.Provisioner, bool) {
			if id == "vip_membership" {
				return vip, true
			}
			return nil, false
		},
	})
	return &fixture{svc: svc, led: led, db: db, ctx: context.Background(), loc: loc}
}

func (f *fixture) seedUser(t *testing.T, id int64) {
	t.Helper()
	u := map[string]any{
		"id": id, "username": fmt.Sprintf("user%d", id),
		"email": fmt.Sprintf("user%d@example.com", id),
	}
	if err := f.db.Table("users").Create(u).Error; err != nil {
		t.Fatalf("创建用户失败: %v", err)
	}
}

func (f *fixture) credit(t *testing.T, userID, amount int64) {
	t.Helper()
	if _, err := f.led.Post(f.ctx, &ledger.Command{
		OperationKey: fmt.Sprintf("test:lc:credit:%d:%d", userID, time.Now().UnixNano()),
		Reason:       "test_credit",
		Entries: []ledger.Entry{{
			UserID: userID, Asset: string(money.AssetCoinsPaid),
			DeltaMinor: amount, EntryType: "credit",
		}},
	}, ledger.Options{}); err != nil {
		t.Fatalf("充值失败: %v", err)
	}
}

func (f *fixture) instance(t *testing.T, id int64) *lifecycle.Instance {
	t.Helper()
	var inst lifecycle.Instance
	if err := f.db.Take(&inst, id).Error; err != nil {
		t.Fatalf("读取实例失败: %v", err)
	}
	return &inst
}

func TestCreateAndActivateCAS(t *testing.T) {
	f := newFixture(t)
	f.seedUser(t, 1)

	inst, err := f.svc.CreateAndActivate(f.ctx, lifecycle.CreateRequest{
		UserID: 1, ProductType: lifecycle.ProductVIPMembership, ProductID: 10,
		SourceOrderID: 9001, ProvisionerID: "vip_membership",
		BillingCycle: lifecycle.CycleMonthly, RenewPriceMinor: 1000,
		Metadata: map[string]any{"vip_level": int64(1)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if inst.Status != lifecycle.StatusActive {
		t.Errorf("状态 = %s，期望 active", inst.Status)
	}
	if inst.ActivatedAt == nil || inst.ExpiresAt == nil {
		t.Error("激活时间与到期时间必须写入")
	}
	if inst.Version < 2 {
		t.Errorf("version = %d，期望至少 2（pending→active 至少一次 CAS）", inst.Version)
	}

	// 唯一索引兜底：同订单同商品重复开通不产生第二个实例。
	again, err := f.svc.CreateAndActivate(f.ctx, lifecycle.CreateRequest{
		UserID: 1, ProductType: lifecycle.ProductVIPMembership, ProductID: 10,
		SourceOrderID: 9001, ProvisionerID: "vip_membership",
		BillingCycle: lifecycle.CycleMonthly,
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != inst.ID {
		t.Errorf("重复开通产生了新实例: %d vs %d", again.ID, inst.ID)
	}
	var count int64
	f.db.Table("service_instances").Count(&count)
	if count != 1 {
		t.Errorf("实例数 = %d，期望 1", count)
	}
}

func TestRenewCASConflict(t *testing.T) {
	f := newFixture(t)
	f.seedUser(t, 1)
	f.credit(t, 1, 100_000)

	inst, err := f.svc.CreateAndActivate(f.ctx, lifecycle.CreateRequest{
		UserID: 1, ProductType: lifecycle.ProductSaaSLicense, ProductID: 5,
		SourceOrderID: 1, BillingCycle: lifecycle.CycleMonthly, RenewPriceMinor: 500,
	})
	if err != nil {
		t.Fatal(err)
	}
	before := *inst.ExpiresAt

	renewed, err := f.svc.Renew(f.ctx, lifecycle.RenewRequest{InstanceID: inst.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !renewed.ExpiresAt.After(before) {
		t.Errorf("续费未顺延: %v -> %v", before, *renewed.ExpiresAt)
	}
	if renewed.Version <= inst.Version {
		t.Errorf("续费后 version 未递增: %d -> %d", inst.Version, renewed.Version)
	}

	// 陈旧 version 的 CAS 必须失败——模拟另一个 worker 抢先推进。
	res := f.db.Exec(
		"UPDATE service_instances SET status = 'active', version = version + 1 WHERE id = ? AND version = ?",
		inst.ID, inst.Version)
	if res.RowsAffected != 0 {
		t.Error("陈旧 version 的 CAS 不应命中")
	}

	// 续费扣款确实发生，且优先消耗赠币。
	var paid int64
	f.db.Raw("SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = 1 AND asset = 'coins_paid'").Scan(&paid)
	if paid != 99_500 {
		t.Errorf("真金余额 = %d，期望 99500", paid)
	}
}

func TestSweepAutoRenewSuspendTerminate(t *testing.T) {
	f := newFixture(t)
	for _, id := range []int64{1, 2, 3, 4} {
		f.seedUser(t, id)
		f.credit(t, id, 100_000)
	}

	now := time.Now().UTC()
	mk := func(userID, orderID int64, cycle string, autoRenew bool, expires time.Time) *lifecycle.Instance {
		inst, err := f.svc.CreateAndActivate(f.ctx, lifecycle.CreateRequest{
			UserID: userID, ProductType: lifecycle.ProductSaaSLicense, ProductID: orderID,
			SourceOrderID: orderID, BillingCycle: cycle, AutoRenew: autoRenew, RenewPriceMinor: 500,
			Metadata: map[string]any{"expires_at": expires.Format(time.RFC3339)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return inst
	}

	// 1) 3 天内到期 + auto_renew → 应续费并顺延。
	dueSoon := mk(1, 101, lifecycle.CycleMonthly, true, now.AddDate(0, 0, 2))
	// 2) 已到期 + 无 auto_renew → 应挂起。
	expired := mk(2, 102, lifecycle.CycleMonthly, false, now.Add(-time.Hour))
	// 3) 已挂起 8 天 → 应销毁。
	oldSuspended := mk(3, 103, lifecycle.CycleMonthly, false, now.Add(-time.Hour))
	if _, err := f.svc.Suspend(f.ctx, oldSuspended.ID, "测试挂起"); err != nil {
		t.Fatal(err)
	}
	f.db.Exec("UPDATE service_instances SET suspended_at = ? WHERE id = ?",
		now.AddDate(0, 0, -8), oldSuspended.ID)
	// 4) 一次性商品：即使 auto_renew 也不参与续费。
	onceInst := mk(4, 104, lifecycle.CycleOnce, true, now.AddDate(0, 0, 1))

	stats, err := f.svc.Sweep(f.ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Renewed != 1 {
		t.Errorf("续费数 = %d，期望 1", stats.Renewed)
	}
	if stats.Suspended != 1 {
		t.Errorf("挂起数 = %d，期望 1", stats.Suspended)
	}
	if stats.Terminated != 1 {
		t.Errorf("销毁数 = %d，期望 1", stats.Terminated)
	}

	if got := f.instance(t, dueSoon.ID); !got.ExpiresAt.After(now.AddDate(0, 0, 2)) {
		t.Errorf("自动续费未顺延: %v", *got.ExpiresAt)
	}
	if got := f.instance(t, expired.ID); got.Status != lifecycle.StatusSuspended {
		t.Errorf("到期实例状态 = %s，期望 suspended", got.Status)
	}
	if got := f.instance(t, oldSuspended.ID); got.Status != lifecycle.StatusTerminated {
		t.Errorf("挂起超期实例状态 = %s，期望 terminated", got.Status)
	}
	if got := f.instance(t, onceInst.ID); got.Status != lifecycle.StatusActive {
		t.Errorf("一次性商品不应被巡检改动，实际 %s", got.Status)
	}
}

func TestSweepAutoRenewInsufficientFunds(t *testing.T) {
	f := newFixture(t)
	f.seedUser(t, 1)
	// 不充值：续费必然余额不足。

	now := time.Now().UTC()
	inst, err := f.svc.CreateAndActivate(f.ctx, lifecycle.CreateRequest{
		UserID: 1, ProductType: lifecycle.ProductSaaSLicense, ProductID: 1,
		SourceOrderID: 1, BillingCycle: lifecycle.CycleMonthly,
		AutoRenew: true, RenewPriceMinor: 500,
		Metadata: map[string]any{"expires_at": now.AddDate(0, 0, 2).Format(time.RFC3339)},
	})
	if err != nil {
		t.Fatal(err)
	}
	before := *inst.ExpiresAt

	stats, err := f.svc.Sweep(f.ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if stats.RenewFailed != 1 {
		t.Errorf("续费失败数 = %d，期望 1", stats.RenewFailed)
	}

	got := f.instance(t, inst.ID)
	if got.Status != lifecycle.StatusActive {
		t.Errorf("状态 = %s，期望保持 active", got.Status)
	}
	if !got.ExpiresAt.Equal(before) {
		t.Errorf("余额不足时不应顺延: %v -> %v", before, *got.ExpiresAt)
	}
	if got.Metadata == nil || got.Metadata["auto_renew_failed_at"] == nil {
		t.Errorf("应记录 auto_renew_failed_at，实际 %#v", got.Metadata)
	}
}

func TestRenewPrefersBonusCoins(t *testing.T) {
	f := newFixture(t)
	f.seedUser(t, 1)
	f.credit(t, 1, 10_000)
	if _, err := f.led.GrantBonusCoins(f.ctx, &ledger.GrantBonusRequest{
		UserID: 1, SourceOpKey: "test:lc:bonus", InitialCoins: 2000,
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}, ledger.Options{}); err != nil {
		t.Fatal(err)
	}

	inst, err := f.svc.CreateAndActivate(f.ctx, lifecycle.CreateRequest{
		UserID: 1, ProductType: lifecycle.ProductSaaSLicense, ProductID: 1,
		SourceOrderID: 1, BillingCycle: lifecycle.CycleMonthly, RenewPriceMinor: 500,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Renew(f.ctx, lifecycle.RenewRequest{InstanceID: inst.ID}); err != nil {
		t.Fatal(err)
	}

	var bonus, paid int64
	f.db.Raw("SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = 1 AND asset = 'coins_bonus'").Scan(&bonus)
	f.db.Raw("SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = 1 AND asset = 'coins_paid'").Scan(&paid)
	if bonus != 1500 {
		t.Errorf("赠币余额 = %d，期望 1500（续费优先扣赠币）", bonus)
	}
	if paid != 10_000 {
		t.Errorf("真金余额 = %d，期望 10000（不应被扣）", paid)
	}
}

func TestSuspendRevokesVIPPrivilege(t *testing.T) {
	f := newFixture(t)
	f.seedUser(t, 1)

	inst, err := f.svc.CreateAndActivate(f.ctx, lifecycle.CreateRequest{
		UserID: 1, ProductType: lifecycle.ProductVIPMembership, ProductID: 1,
		SourceOrderID: 1, ProvisionerID: "vip_membership",
		BillingCycle: lifecycle.CycleMonthly,
		Metadata:     map[string]any{"vip_level": int64(2)},
	})
	if err != nil {
		t.Fatal(err)
	}
	var level int
	f.db.Raw("SELECT COALESCE(level,0) FROM user_memberships WHERE user_id = 1").Scan(&level)
	if level != 2 {
		t.Fatalf("开通后 VIP 等级 = %d，期望 2", level)
	}

	if _, err := f.svc.Suspend(f.ctx, inst.ID, "到期未续费"); err != nil {
		t.Fatal(err)
	}
	f.db.Raw("SELECT COALESCE(level,0) FROM user_memberships WHERE user_id = 1").Scan(&level)
	if level != 0 {
		t.Errorf("挂起后 VIP 等级 = %d，期望回落到 0", level)
	}

	var events int64
	f.db.Table("membership_events").Where("user_id = 1").Count(&events)
	if events < 2 {
		t.Errorf("membership_events = %d，期望至少 2（开通+挂起）", events)
	}
}

func TestConcurrentRenewOnlyChargesOnce(t *testing.T) {
	f := newFixture(t)
	f.seedUser(t, 1)
	f.credit(t, 1, 100_000)

	inst, err := f.svc.CreateAndActivate(f.ctx, lifecycle.CreateRequest{
		UserID: 1, ProductType: lifecycle.ProductSaaSLicense, ProductID: 1,
		SourceOrderID: 1, BillingCycle: lifecycle.CycleMonthly, RenewPriceMinor: 500,
	})
	if err != nil {
		t.Fatal(err)
	}
	before := *inst.ExpiresAt

	// 20 个协程并发续费同一实例，且都携带同一个已观察版本：
	// 幂等键相同，只有一笔真正扣款，其余命中账本重放或版本冲突。
	const workers = 20
	var wg sync.WaitGroup
	var mu sync.Mutex
	var succeeded int
	var conflicts int
	var other []error
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.svc.Renew(context.Background(), lifecycle.RenewRequest{
				InstanceID: inst.ID, ExpectedVersion: inst.Version,
			})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				succeeded++
				return
			}
			if ae, ok := err.(*httpx.APIError); ok && ae.Status == 409 {
				conflicts++
				return
			}
			other = append(other, err)
		}()
	}
	wg.Wait()

	if len(other) > 0 {
		t.Fatalf("出现非 409 的错误 %d 笔，首个: %v", len(other), other[0])
	}

	// opKey 含续费前到期时间，并发续费只会有一笔真正扣款；
	// 其余要么命中 CAS 冲突，要么在账本幂等上重放（同样只扣一次）。
	var paid int64
	f.db.Raw("SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = 1 AND asset = 'coins_paid'").Scan(&paid)
	charged := int64(100_000) - paid
	if charged != 500 {
		t.Errorf("扣款 = %d，期望恰好 500（并发续费不得重复扣款）", charged)
	}
	if succeeded+conflicts != workers {
		t.Errorf("结果分类不全: succeeded=%d conflicts=%d total=%d", succeeded, conflicts, workers)
	}

	got := f.instance(t, inst.ID)
	if got.Version != inst.Version+1 {
		t.Errorf("version = %d，期望 %d（只应推进一次）", got.Version, inst.Version+1)
	}
	if !got.ExpiresAt.After(before) {
		t.Errorf("到期时间未顺延: %v -> %v", before, *got.ExpiresAt)
	}
}
