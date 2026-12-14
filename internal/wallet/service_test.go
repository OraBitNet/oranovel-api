package wallet_test

import (
	"context"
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
	"git.orabit.net/orabit/oranovel-api/internal/wallet"
)

func fixture(t *testing.T) (*wallet.Service, *ledger.Service, *gorm.DB) {
	t.Helper()
	db := testdb.Start(t)
	for _, stmt := range []string{
		"TRUNCATE TABLE wallet_escrows, idempotency_keys, user_bonus_coin_lots RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE ledger_entries, ledger_transactions, ledger_accounts, financial_flows RESTART IDENTITY CASCADE",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range []int64{1, 2} {
		db.Exec(`INSERT INTO users (id, username, email, status) VALUES (?, ?, ?, 'active')`, u, fmt.Sprintf("user%d", u), fmt.Sprintf("user%d@example.com", u))
	}
	db.Exec(`INSERT INTO users (id, username, email, status) VALUES (99, 'jio_platform', 'platform@example.com', 'disabled')`)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ls := ledger.NewService(db, time.UTC, log)
	ws := wallet.NewService(wallet.Options{DB: db, Ledger: ls, Loc: time.UTC, Log: log})
	return ws, ls, db
}

func credit(t *testing.T, ls *ledger.Service, user int64, asset money.AssetType, amount int64, key string) {
	t.Helper()
	_, err := ls.Post(context.Background(), &ledger.Command{
		OperationKey: key, Reason: "test_credit",
		Entries: []ledger.Entry{{UserID: user, Asset: string(asset), DeltaMinor: amount, EntryType: "credit"}},
	}, ledger.Options{})
	if err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentChargeAndSplitFIFO(t *testing.T) {
	ws, ls, db := fixture(t)
	credit(t, ls, 1, money.AssetCoinsPaid, 1000, "wallet:test:paid")
	if err := ws.GrantBonus(context.Background(), 1, 500, 30, "wallet:test:bonus"); err != nil {
		t.Fatal(err)
	}

	const workers = 50
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []error
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := ws.ChargeAndSplit(context.Background(), wallet.ChargeSplitReq{
				OperationKey: fmt.Sprintf("wallet:test:charge:%d", i), BuyerID: 1, AuthorID: 2,
				TotalCoins: 30, AuthorSplitBP: 7000, BizType: "chapter_purchase", BizTargetID: int64(i),
			})
			if err != nil {
				mu.Lock()
				failures = append(failures, err)
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if len(failures) != 0 {
		t.Fatalf("并发扣款失败 %d 笔，首个错误: %v", len(failures), failures[0])
	}

	var got struct{ Bonus, Paid, Cash, Subsidy int64 }
	db.Raw(`SELECT
		COALESCE((SELECT balance_minor FROM ledger_accounts WHERE user_id=1 AND asset='coins_bonus'),0) AS bonus,
		COALESCE((SELECT balance_minor FROM ledger_accounts WHERE user_id=1 AND asset='coins_paid'),0) AS paid,
		COALESCE((SELECT balance_minor FROM ledger_accounts WHERE user_id=2 AND asset='royalty_cash'),0) AS cash,
		COALESCE((SELECT balance_minor FROM ledger_accounts WHERE user_id=2 AND asset='subsidy_pool'),0) AS subsidy`).Scan(&got)
	if got.Bonus != 0 || got.Paid != 0 {
		t.Fatalf("出现超扣或未扣完：bonus=%d paid=%d", got.Bonus, got.Paid)
	}
	if got.Cash != 700 || got.Subsidy != 500 {
		t.Fatalf("隔离分账错误：cash=%d subsidy=%d", got.Cash, got.Subsidy)
	}
	var bad int64
	db.Raw(`SELECT COUNT(*) FROM ledger_accounts WHERE balance_minor < 0`).Scan(&bad)
	if bad != 0 {
		t.Fatalf("出现负余额账户: %d", bad)
	}
	var remaining int64
	db.Raw(`SELECT COALESCE(SUM(remaining_coins),0) FROM user_bonus_coin_lots WHERE status='active'`).Scan(&remaining)
	if remaining != 0 {
		t.Fatalf("FIFO 批次仍有余量: %d", remaining)
	}
}

func TestEscrowCAS(t *testing.T) {
	ws, ls, db := fixture(t)
	credit(t, ls, 1, money.AssetBalance, 1000, "wallet:test:balance")
	escrowNo, err := ws.HoldEscrow(context.Background(), wallet.EscrowHoldReq{
		OperationKey: "wallet:test:hold", PayerID: 1, ReceiverID: 2, AmountMinor: 500,
		CurrencyType: "cny_minor", BizOrderNo: "order:cas",
	})
	if err != nil {
		t.Fatal(err)
	}

	const workers = 50
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []error
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := ws.SettleEscrow(context.Background(), escrowNo, true, 1000, fmt.Sprintf("wallet:test:settle:%d", i))
			if err != nil {
				mu.Lock()
				failures = append(failures, err)
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if len(failures) != 0 {
		t.Fatalf("同方向 CAS 重试不应失败: %v", failures[0])
	}

	var row struct {
		Status  string
		Version int32
	}
	db.Raw(`SELECT status, version FROM wallet_escrows WHERE escrow_no = ?`, escrowNo).Scan(&row)
	if row.Status != "settled" || row.Version != 2 {
		t.Fatalf("托管状态错误: status=%s version=%d", row.Status, row.Version)
	}
	var payer, receiver, held int64
	db.Raw(`SELECT balance_minor FROM ledger_accounts WHERE user_id=1 AND asset='balance'`).Scan(&payer)
	db.Raw(`SELECT balance_minor FROM ledger_accounts WHERE user_id=2 AND asset='balance'`).Scan(&receiver)
	db.Raw(`SELECT balance_minor FROM ledger_accounts WHERE user_id=99 AND asset='service_escrow'`).Scan(&held)
	if payer != 500 || receiver != 450 || held != 50 {
		t.Fatalf("托管分账错误: payer=%d receiver=%d platform_escrow=%d", payer, receiver, held)
	}
	if err := ws.SettleEscrow(context.Background(), escrowNo, false, 0, "wallet:test:refund-opposite"); err == nil {
		t.Fatal("已结算托管反向退款应冲突")
	}
}
