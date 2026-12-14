package ledger_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// 稿费（royalty_cash）结转为可消费余额（balance）：
// 两行分录借贷相等，且不触碰 coins_paid / subsidy_pool。
func TestSettleRoyaltyToBalance(t *testing.T) {
	db := testdb.Start(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := ledger.NewService(db, time.UTC, log)
	ctx := context.Background()

	const uid = int64(8801)
	// 先造一笔稿费收入（真金分成的结果）。
	if _, err := svc.Post(ctx, &ledger.Command{
		OperationKey: "test-royalty-income",
		Reason:       "test_credit",
		Entries: []ledger.Entry{{
			UserID: uid, Asset: string(money.AssetRoyaltyCash), DeltaMinor: 1234, EntryType: "royalty_cash",
		}},
	}, ledger.Options{}); err != nil {
		t.Fatalf("造稿费失败: %v", err)
	}

	res, err := svc.SettleRoyaltyToBalance(ctx, &ledger.RoyaltySettleRequest{
		UserID: uid, AmountMinor: 1234, OperationKey: "royalty-settle-test-1",
	}, ledger.Options{})
	if err != nil {
		t.Fatalf("结转失败: %v", err)
	}
	if res.Replayed {
		t.Fatal("首次结转不应是重放")
	}
	if got := res.Balances[uid][string(money.AssetRoyaltyCash)]; got != 0 {
		t.Fatalf("royalty_cash = %d，期望 0", got)
	}
	if got := res.Balances[uid][string(money.AssetBalance)]; got != 1234 {
		t.Fatalf("balance = %d，期望 1234", got)
	}

	// 幂等：同键同载荷返回同一结果。
	again, err := svc.SettleRoyaltyToBalance(ctx, &ledger.RoyaltySettleRequest{
		UserID: uid, AmountMinor: 1234, OperationKey: "royalty-settle-test-1",
	}, ledger.Options{})
	if err != nil {
		t.Fatalf("重放失败: %v", err)
	}
	if !again.Replayed {
		t.Fatal("相同操作键应走重放")
	}

	// 余额不足：royalty_cash 已清零，再转 1 分必须 402。
	_, err = svc.SettleRoyaltyToBalance(ctx, &ledger.RoyaltySettleRequest{
		UserID: uid, AmountMinor: 1, OperationKey: "royalty-settle-test-2",
	}, ledger.Options{})
	le, ok := ledger.IsError(err)
	if !ok || le.Status != 402 {
		t.Fatalf("余额不足应返回 402，实际 %v", err)
	}

	// 金额非法：0 / 负数直接 400。
	if _, err := svc.SettleRoyaltyToBalance(ctx, &ledger.RoyaltySettleRequest{
		UserID: uid, AmountMinor: 0, OperationKey: "royalty-settle-test-3",
	}, ledger.Options{}); err == nil {
		t.Fatal("金额为 0 应报错")
	}
}
