//go:build integration

package ledger_test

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

	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

func newService(t *testing.T) (*ledger.Service, *gorm.DB) {
	t.Helper()
	db := testdb.Start(t)
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	return ledger.NewService(db, loc, slog.New(slog.NewTextHandler(io.Discard, nil))), db
}

func seedUser(t *testing.T, db *gorm.DB, id int64) {
	t.Helper()
	u := map[string]any{
		"id": id, "username": fmt.Sprintf("user%d", id), "email": fmt.Sprintf("user%d@example.com", id),
	}
	if err := db.Table("users").Create(u).Error; err != nil {
		t.Fatalf("创建用户失败: %v", err)
	}
}

func credit(t *testing.T, svc *ledger.Service, user int64, asset money.AssetType, amount int64, key string) *ledger.Result {
	t.Helper()
	res, err := svc.Post(context.Background(), &ledger.Command{
		OperationKey: key, Reason: "test_credit",
		Entries: []ledger.Entry{{UserID: user, Asset: string(asset), DeltaMinor: amount, EntryType: "credit"}},
	}, ledger.Options{})
	if err != nil {
		t.Fatalf("credit 失败: %v", err)
	}
	return res
}

func TestPostCreditAndBalance(t *testing.T) {
	svc, db := newService(t)
	seedUser(t, db, 1)
	res := credit(t, svc, 1, money.AssetBalance, 5000, "test:credit:1")
	if res.Replayed {
		t.Error("首次提交不应是重放")
	}
	if res.Balance(1, "balance") != 5000 {
		t.Errorf("余额 = %d 期望 5000", res.Balance(1, "balance"))
	}
	if res.FlowNumber == "" || len(res.FlowNumber) != 22 {
		t.Errorf("流水号异常: %q", res.FlowNumber)
	}
	var entries int64
	db.Table("ledger_entries").Count(&entries)
	if entries != 1 {
		t.Errorf("分录数 = %d 期望 1", entries)
	}
	var flowEntries int64
	db.Table("financial_flow_entries").Count(&flowEntries)
	if flowEntries != 1 {
		t.Errorf("流水视图分录数 = %d 期望 1", flowEntries)
	}
}

func TestIdempotentReplay(t *testing.T) {
	svc, db := newService(t)
	seedUser(t, db, 1)
	first := credit(t, svc, 1, money.AssetBalance, 1000, "test:replay")
	second := credit(t, svc, 1, money.AssetBalance, 1000, "test:replay")
	if !second.Replayed {
		t.Error("同键同载荷应是重放")
	}
	if second.TransactionID != first.TransactionID {
		t.Error("重放必须返回同一事务")
	}
	var entries int64
	db.Table("ledger_entries").Count(&entries)
	if entries != 1 {
		t.Errorf("重放不应新增分录，实际 %d", entries)
	}
}

func TestIdempotencyConflict(t *testing.T) {
	svc, db := newService(t)
	seedUser(t, db, 1)
	credit(t, svc, 1, money.AssetBalance, 1000, "test:conflict")
	_, err := svc.Post(context.Background(), &ledger.Command{
		OperationKey: "test:conflict", Reason: "test_credit",
		Entries: []ledger.Entry{{UserID: 1, Asset: "balance", DeltaMinor: 2000, EntryType: "credit"}},
	}, ledger.Options{})
	e, ok := ledger.IsError(err)
	if !ok || e.Code != ledger.CodeIdempotencyConflict || e.Status != 409 {
		t.Fatalf("期望 idempotency_conflict/409，实际 %#v", err)
	}
}

func TestInsufficientFunds(t *testing.T) {
	svc, db := newService(t)
	seedUser(t, db, 1)
	credit(t, svc, 1, money.AssetPoints, 100, "test:fund:1")
	_, err := svc.Post(context.Background(), &ledger.Command{
		OperationKey: "test:fund:2", Reason: "test_debit",
		Entries: []ledger.Entry{{UserID: 1, Asset: "points", DeltaMinor: -500, EntryType: "debit"}},
	}, ledger.Options{})
	e, ok := ledger.IsError(err)
	if !ok || e.Status != 402 {
		t.Fatalf("期望 402，实际 %#v", err)
	}
	if e.Details["balance_minor"] != int64(100) || e.Details["required_minor"] != int64(500) {
		t.Errorf("细节缺失: %#v", e.Details)
	}
	// 失败事务不得留下任何分录或余额变化。
	var entries int64
	db.Table("ledger_entries").Count(&entries)
	if entries != 1 {
		t.Errorf("失败事务污染了分录，实际 %d 条", entries)
	}
}

func TestTransferFeeSplit(t *testing.T) {
	svc, db := newService(t)
	seedUser(t, db, 10)
	seedUser(t, db, 20)
	credit(t, svc, 10, money.AssetBalance, 1000, "test:tr:seed")
	cmd, err := ledger.TransferCommand("test:tr:1", "transfer", 10, 20, money.AssetBalance, 1000, 125, "", "", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.Post(context.Background(), cmd, ledger.Options{})
	if err != nil {
		t.Fatalf("转账失败: %v", err)
	}
	if res.Balance(10, "balance") != 0 {
		t.Errorf("发送方余额 = %d 期望 0", res.Balance(10, "balance"))
	}
	if res.Balance(20, "balance") != 875 {
		t.Errorf("接收方余额 = %d 期望 875", res.Balance(20, "balance"))
	}
	// 每笔交易分录自洽：转账事务求和 = -手续费。
	var sum int64
	db.Table("ledger_entries").Where("transaction_id = ?", res.TransactionID).Select("COALESCE(SUM(delta_minor),0)").Scan(&sum)
	if sum != -125 {
		t.Errorf("分录求和 = %d 期望 -125", sum)
	}
}

func TestConcurrentTransfersConserve(t *testing.T) {
	svc, db := newService(t)
	const users = 4
	for i := int64(1); i <= users; i++ {
		seedUser(t, db, i)
		credit(t, svc, i, money.AssetPoints, 1000, fmt.Sprintf("test:conc:seed:%d", i))
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []error
	for i := int64(1); i <= users; i++ {
		for j := int64(1); j <= users; j++ {
			if i == j {
				continue
			}
			wg.Add(1)
			go func(from, to int64) {
				defer wg.Done()
				cmd, err := ledger.TransferCommand(
					fmt.Sprintf("test:conc:%d:%d", from, to), "transfer", from, to, money.AssetPoints, 10, 0, "", "", "", "", nil)
				if err != nil {
					mu.Lock()
					failures = append(failures, err)
					mu.Unlock()
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if _, err := svc.Post(ctx, cmd, ledger.Options{}); err != nil {
					mu.Lock()
					failures = append(failures, err)
					mu.Unlock()
				}
			}(i, j)
		}
	}
	wg.Wait()
	if len(failures) > 0 {
		t.Fatalf("并发转账失败 %d 笔，首个错误: %v", len(failures), failures[0])
	}
	var total int64
	db.Table("ledger_accounts").Where("asset = ?", "points").Select("COALESCE(SUM(balance_minor),0)").Scan(&total)
	if total != users*1000 {
		t.Errorf("总量 = %d 期望 %d（守恒被破坏）", total, users*1000)
	}
	var negative int64
	db.Table("ledger_accounts").Where("balance_minor < 0").Count(&negative)
	if negative != 0 {
		t.Errorf("出现负余额账户")
	}
}

func TestReconcileAccountsAgainstEntries(t *testing.T) {
	svc, db := newService(t)
	seedUser(t, db, 1)
	seedUser(t, db, 2)
	credit(t, svc, 1, money.AssetBalance, 500, "test:rec:1")
	cmd, _ := ledger.TransferCommand("test:rec:2", "transfer", 1, 2, money.AssetBalance, 200, 10, "", "", "", "", nil)
	if _, err := svc.Post(context.Background(), cmd, ledger.Options{}); err != nil {
		t.Fatal(err)
	}

	type row struct {
		UserID       int64
		Asset        string
		BalanceMinor int64
	}
	var mismatches []row
	err := db.Raw(`
		SELECT a.user_id, a.asset, a.balance_minor
		FROM ledger_accounts a
		JOIN LATERAL (
			SELECT balance_after_minor FROM ledger_entries e
			WHERE e.user_id = a.user_id AND e.asset = a.asset
			ORDER BY e.id DESC LIMIT 1
		) last ON true
		WHERE a.balance_minor <> last.balance_after_minor`).Scan(&mismatches).Error
	if err != nil {
		t.Fatal(err)
	}
	if len(mismatches) != 0 {
		t.Fatalf("对账差异 %d 条: %#v", len(mismatches), mismatches)
	}
}

func TestGuardAndMutationRunInTransaction(t *testing.T) {
	svc, db := newService(t)
	seedUser(t, db, 1)
	guardCalled, mutationCalled := false, false
	_, err := svc.Post(context.Background(), &ledger.Command{
		OperationKey: "test:hooks", Reason: "test_credit",
		Entries: []ledger.Entry{{UserID: 1, Asset: "balance", DeltaMinor: 100, EntryType: "credit"}},
	}, ledger.Options{
		Guard: func(_ context.Context, _ *gorm.DB, balances map[int64]map[string]int64) error {
			guardCalled = true
			if _, ok := balances[1]["balance"]; !ok {
				t.Error("guard 应拿到已加锁的余额")
			}
			return nil
		},
		Mutation: func(_ context.Context, _ *gorm.DB, _ *ledger.Result) error {
			mutationCalled = true
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !guardCalled || !mutationCalled {
		t.Errorf("回调未执行 guard=%v mutation=%v", guardCalled, mutationCalled)
	}
}

func TestGuardFailureRollsBack(t *testing.T) {
	svc, db := newService(t)
	seedUser(t, db, 1)
	sentinel := errors.New("guard_rejected")
	_, err := svc.Post(context.Background(), &ledger.Command{
		OperationKey: "test:guardfail", Reason: "test_credit",
		Entries: []ledger.Entry{{UserID: 1, Asset: "balance", DeltaMinor: 100, EntryType: "credit"}},
	}, ledger.Options{Guard: func(context.Context, *gorm.DB, map[int64]map[string]int64) error { return sentinel }})
	if err == nil {
		t.Fatal("guard 失败应返回错误")
	}
	var txCount int64
	db.Table("ledger_transactions").Count(&txCount)
	if txCount != 0 {
		t.Errorf("回滚后不应留下事务头，实际 %d", txCount)
	}
}

func TestOverflowRejected(t *testing.T) {
	svc, db := newService(t)
	seedUser(t, db, 1)
	credit(t, svc, 1, money.AssetPoints, 100, "test:ovf:seed")
	// 直接构造一个超出 int64 残余空间的加数无法经由解析达成，
	// 这里用一个足够大的正数验证余额非负与溢出路劲：先充到极大再叠加。
	if _, err := svc.Post(context.Background(), &ledger.Command{
		OperationKey: "test:ovf:1", Reason: "test_credit",
		Entries: []ledger.Entry{{UserID: 1, Asset: "points", DeltaMinor: 1<<62 - 1, EntryType: "credit"}},
	}, ledger.Options{}); err != nil {
		t.Fatal(err)
	}
	_, err := svc.Post(context.Background(), &ledger.Command{
		OperationKey: "test:ovf:2", Reason: "test_credit",
		Entries: []ledger.Entry{{UserID: 1, Asset: "points", DeltaMinor: 1<<62 - 1, EntryType: "credit"}},
	}, ledger.Options{})
	e, ok := ledger.IsError(err)
	if !ok || e.Code != ledger.CodeOverflow {
		t.Fatalf("期望 overflow 错误，实际 %#v", err)
	}
}
