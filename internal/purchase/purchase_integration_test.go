//go:build integration

package purchase_test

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
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
	"git.orabit.net/orabit/oranovel-api/internal/purchase"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

type fixture struct {
	svc *purchase.Service
	led *ledger.Service
	db  *gorm.DB
	ctx context.Context
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db := testdb.Start(t)
	for _, stmt := range []string{
		"TRUNCATE TABLE user_bonus_coin_lots RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE media_episode_purchases, media_full_buyouts RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE ledger_entries, ledger_transactions, ledger_accounts, financial_flows RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE novel_chapters, novel_volumes, novel_books RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE content_categories RESTART IDENTITY CASCADE",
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
	svc := purchase.NewService(purchase.Options{
		DB: db, Ledger: led, Log: log,
		Resolver:   paywall.NewResolver(nil),
		ShareRatio: func(context.Context, int64, int64) int64 { return 5000 },
	})
	return &fixture{svc: svc, led: led, db: db, ctx: context.Background()}
}

func (f *fixture) seedUsers(t *testing.T) {
	t.Helper()
	for _, id := range []int64{1, 2} {
		if err := f.db.Table("users").Create(map[string]any{
			"id": id, "username": fmt.Sprintf("u%d", id),
			"email": fmt.Sprintf("u%d@example.com", id),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// seedBook 造一本已签约、前 1 章免费、后续每章 100 书币的小说。
func (f *fixture) seedBook(t *testing.T) {
	t.Helper()
	cat := map[string]any{"id": 1, "content_type": "novel", "name": "玄幻", "slug": "fantasy", "path": "/1/"}
	if err := f.db.Table("content_categories").Create(cat).Error; err != nil {
		t.Fatal(err)
	}
	book := map[string]any{
		"id": 1, "author_id": 2, "category_id": 1, "title": "测试书",
		"is_vip_contract": true, "paywall_mode": "free_n_then_paid",
		"free_chapter_count": 1, "price_per_thousand": 5,
		"vip_discount_bp": 8000, "buyout_price_coins": 500,
	}
	if err := f.db.Table("novel_books").Create(book).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Table("novel_volumes").Create(map[string]any{
		"id": 1, "book_id": 1, "title": "第一卷", "sort_order": 1,
	}).Error; err != nil {
		t.Fatal(err)
	}
	for _, ch := range []map[string]any{
		{"id": 1, "book_id": 1, "volume_id": 1, "chapter_no": 1, "title": "免费章",
			"access_type": "free", "price_coins": 0, "status": "published"},
		{"id": 2, "book_id": 1, "volume_id": 1, "chapter_no": 2, "title": "付费章",
			"access_type": "paid", "price_coins": 100, "status": "published"},
	} {
		if err := f.db.Table("novel_chapters").Create(ch).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func (f *fixture) credit(t *testing.T, userID, amount int64) {
	t.Helper()
	if _, err := f.led.Post(f.ctx, &ledger.Command{
		OperationKey: fmt.Sprintf("test:buy:credit:%d:%d", userID, time.Now().UnixNano()),
		Reason:       "test_credit",
		Entries: []ledger.Entry{{
			UserID: userID, Asset: string(money.AssetCoinsPaid),
			DeltaMinor: amount, EntryType: "credit",
		}},
	}, ledger.Options{}); err != nil {
		t.Fatal(err)
	}
}

func TestBuyFreeChapterDoesNotCharge(t *testing.T) {
	f := newFixture(t)
	f.seedUsers(t)
	f.seedBook(t)
	f.credit(t, 1, 1000)

	rc, err := f.svc.Buy(f.ctx, purchase.Request{
		UserID: 1, OperationKey: "buy:free", Kind: purchase.KindChapter,
		MediaType: purchase.MediaNovel, EpisodeID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rc.Unlocked || rc.UnlockReason != "free_tier" {
		t.Errorf("免费章应放行，实际 %#v", rc)
	}
	var paid int64
	f.db.Raw("SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = 1 AND asset = 'coins_paid'").Scan(&paid)
	if paid != 1000 {
		t.Errorf("免费章不应扣款，余额 = %d", paid)
	}
}

func TestBuyPaidChapterFIFOAndReceipt(t *testing.T) {
	f := newFixture(t)
	f.seedUsers(t)
	f.seedBook(t)
	f.credit(t, 1, 1000)
	if _, err := f.led.GrantBonusCoins(f.ctx, &ledger.GrantBonusRequest{
		UserID: 1, SourceOpKey: "buy:lot", InitialCoins: 60,
		ExpiresAt: time.Now().Add(time.Hour),
	}, ledger.Options{}); err != nil {
		t.Fatal(err)
	}

	rc, err := f.svc.Buy(f.ctx, purchase.Request{
		UserID: 1, OperationKey: "buy:paid", Kind: purchase.KindChapter,
		MediaType: purchase.MediaNovel, EpisodeID: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 章节价 100：赠币 60 优先，真金补 40。
	if rc.BonusConsumedMinor != 60 || rc.PaidConsumedMinor != 40 {
		t.Errorf("拆分错误: bonus=%d paid=%d", rc.BonusConsumedMinor, rc.PaidConsumedMinor)
	}
	if rc.CashShareMinor != 20 { // 40 * 50%
		t.Errorf("作者现金 = %d，期望 20", rc.CashShareMinor)
	}
	if rc.SubsidyShareMinor != 60 {
		t.Errorf("作者补贴 = %d，期望 60", rc.SubsidyShareMinor)
	}

	var receipt struct {
		PaidCoinsUsed  int64
		BonusCoinsUsed int64
		LedgerEntryID  int64
	}
	if err := f.db.Raw(`SELECT paid_coins_used, bonus_coins_used, ledger_entry_id
		FROM media_episode_purchases WHERE user_id = 1 AND media_type = 'novel' AND episode_id = 2`).
		Scan(&receipt).Error; err != nil {
		t.Fatal(err)
	}
	if receipt.PaidCoinsUsed != 40 || receipt.BonusCoinsUsed != 60 || receipt.LedgerEntryID == 0 {
		t.Errorf("凭证落库错误: %#v", receipt)
	}

	// 再买一次：付费墙 L2 已购凭证应直接放行，且不再扣款。
	rc2, err := f.svc.Buy(f.ctx, purchase.Request{
		UserID: 1, OperationKey: "buy:paid:again", Kind: purchase.KindChapter,
		MediaType: purchase.MediaNovel, EpisodeID: 2,
	})
	if err != nil {
		t.Fatalf("已购章节应直接放行: %v", err)
	}
	if !rc2.Unlocked || rc2.UnlockReason != "already_purchased" {
		t.Errorf("已购章节放行原因 = %q，期望 already_purchased", rc2.UnlockReason)
	}
	if rc2.PaidConsumedMinor != 0 || rc2.BonusConsumedMinor != 0 {
		t.Errorf("已购章节不应再扣款: %#v", rc2)
	}
	var paid int64
	f.db.Raw("SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = 1 AND asset = 'coins_paid'").Scan(&paid)
	if paid != 960 {
		t.Errorf("重复购买导致多扣：余额 = %d，期望 960", paid)
	}
	var receipts int64
	f.db.Table("media_episode_purchases").Where("media_type = ?", "novel").Count(&receipts)
	if receipts != 1 {
		t.Errorf("凭证数 = %d，期望 1", receipts)
	}
}

// TestConcurrentBuyChargesOnce 验证并发重复购买不会双扣。
//
// 付费墙的「已购」判定在扣款前只是快速失败；真正的兜底是凭证表唯一约束：
// 第二个事务撞唯一键回滚，扣款一并回滚。
func TestConcurrentBuyChargesOnce(t *testing.T) {
	f := newFixture(t)
	f.seedUsers(t)
	f.seedBook(t)
	f.credit(t, 1, 10_000)

	const workers = 20
	var wg sync.WaitGroup
	var mu sync.Mutex
	var okCount int
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := f.svc.Buy(context.Background(), purchase.Request{
				UserID: 1, OperationKey: fmt.Sprintf("buy:concurrent:%d", idx),
				Kind: purchase.KindChapter, MediaType: purchase.MediaNovel, EpisodeID: 2,
			})
			if err == nil {
				mu.Lock()
				okCount++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()

	var receipts int64
	f.db.Table("media_episode_purchases").Where("media_type = ?", "novel").Count(&receipts)
	if receipts != 1 {
		t.Fatalf("并发购买产生了 %d 条凭证，期望 1", receipts)
	}
	var paid int64
	f.db.Raw("SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = 1 AND asset = 'coins_paid'").Scan(&paid)
	if paid != 10_000-100 {
		t.Errorf("余额 = %d，期望 %d（只能扣一次）", paid, 10_000-100)
	}
	if okCount < 1 {
		t.Error("至少应有一次购买成功")
	}
}

func TestBuySeriesBuyout(t *testing.T) {
	f := newFixture(t)
	f.seedUsers(t)
	f.seedBook(t)
	f.credit(t, 1, 1000)

	rc, err := f.svc.Buy(f.ctx, purchase.Request{
		UserID: 1, OperationKey: "buy:series", Kind: purchase.KindSeries,
		MediaType: purchase.MediaNovel, SeriesID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rc.Unlocked || rc.PaidConsumedMinor != 500 {
		t.Errorf("买断结果错误: %#v", rc)
	}
	var n int64
	f.db.Table("media_full_buyouts").Where("user_id = 1 AND media_type = 'novel' AND series_id = 1").Count(&n)
	if n != 1 {
		t.Errorf("买断凭证数 = %d，期望 1", n)
	}

	// 买断后单章应直接放行，不再扣款。
	rc2, err := f.svc.Buy(f.ctx, purchase.Request{
		UserID: 1, OperationKey: "buy:after", Kind: purchase.KindChapter,
		MediaType: purchase.MediaNovel, EpisodeID: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rc2.Unlocked || rc2.UnlockReason != "full_buyout" {
		t.Errorf("买断后应直接放行，实际 %#v", rc2)
	}
}

func TestBuyInsufficientFundsLeavesNoReceipt(t *testing.T) {
	f := newFixture(t)
	f.seedUsers(t)
	f.seedBook(t)
	f.credit(t, 1, 10) // 不够 100

	if _, err := f.svc.Buy(f.ctx, purchase.Request{
		UserID: 1, OperationKey: "buy:poor", Kind: purchase.KindChapter,
		MediaType: purchase.MediaNovel, EpisodeID: 2,
	}); err == nil {
		t.Fatal("余额不足应报错")
	}
	var n int64
	f.db.Table("media_episode_purchases").Where("media_type = ?", "novel").Count(&n)
	if n != 0 {
		t.Errorf("失败购买不应留下凭证，实际 %d 条", n)
	}
	var paid int64
	f.db.Raw("SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = 1 AND asset = 'coins_paid'").Scan(&paid)
	if paid != 10 {
		t.Errorf("失败购买扣了钱：余额 = %d", paid)
	}
}

// 阶段 9 榜单埋点测试复用的轻量构造器（与 newFixture 共享同一套测试库约定）。

func logger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func ledgerService(t *testing.T, db *gorm.DB) *ledger.Service {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.UTC
	}
	return ledger.NewService(db, loc, logger())
}

func newTestResolver() *paywall.Resolver { return paywall.NewResolver(nil) }
