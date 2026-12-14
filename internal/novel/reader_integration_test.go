//go:build integration

package novel_test

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
	"git.orabit.net/orabit/oranovel-api/internal/purchase"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// 阅读器与自动订阅：真实账本扣费、FIFO 双轨扣减、并发不双扣。

type readerFixture struct {
	svc      *novel.Service
	led      *ledger.Service
	buyer    *purchase.Service
	db       *gorm.DB
	bookID   int64
	chapter  *novel.NovelChapter
	authorID int64
	userID   int64
}

func newReaderFixture(t *testing.T, authorID, userID int64, freeCount int) *readerFixture {
	t.Helper()
	db := testdb.Start(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	led := ledger.NewService(db, time.UTC, log)
	resolver := paywall.NewResolver(nil)
	svc := novel.NewService(novel.Options{DB: db, Events: event.New(log), Loc: time.UTC, Resolver: resolver})
	buyer := purchase.NewService(purchase.Options{
		DB: db, Ledger: led, Resolver: resolver, Log: log,
		// 作者分成 70%。
		ShareRatio: func(context.Context, int64, int64) int64 { return 7000 },
	})

	bookID := seedBook(t, db, authorID, "free_n_then_paid", freeCount)

	// 读者：coins_paid 余额与一笔赠币批次（FIFO 会先扣赠币）。
	if err := db.Exec(`INSERT INTO users (id, username, email, password_hash)
		VALUES (?, ?, ?, 'x')`, userID, "reader"+itoa(userID), "r"+itoa(userID)+"@x.test").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := led.GrantBonusCoins(context.Background(), &ledger.GrantBonusRequest{
		UserID: userID, SourceOpKey: "test-bonus-" + itoa(userID), InitialCoins: 5,
		ExpiresAt: time.Now().Add(time.Hour),
	}, ledger.Options{}); err != nil {
		t.Fatalf("发放赠币: %v", err)
	}
	// coins_paid 通过账本入账，保证账户余额与批次两条口径都成立。
	postPaid(t, led, userID, 100)

	ch, err := svc.SaveChapter(context.Background(), bookID, authorID, novel.ChapterInput{
		Title: "付费章", ContentText: content(4, 600),
		AccessType: "paid", PriceCoins: 10,
	})
	if err != nil {
		t.Fatalf("SaveChapter: %v", err)
	}
	// 第 1 章落在付费区间之外？freeCount=0 时第 1 章即付费。
	if _, err := svc.PublishChapter(context.Background(), ch.ID, authorID); err != nil {
		t.Fatal(err)
	}
	return &readerFixture{
		svc: svc, led: led, buyer: buyer, db: db,
		bookID: bookID, chapter: ch, authorID: authorID, userID: userID,
	}
}

// postPaid 直接给用户 coins_paid 入账（测试夹具，不经任何业务路径）。
func postPaid(t *testing.T, led *ledger.Service, userID, amount int64) {
	t.Helper()
	cmd := &ledger.Command{
		OperationKey: "test-credit-" + itoa(userID),
		Reason:       "test_credit",
		Entries: []ledger.Entry{{
			UserID: userID, Asset: "coins_paid", DeltaMinor: amount, EntryType: "test_credit",
		}},
	}
	if _, err := led.Post(context.Background(), cmd, ledger.Options{}); err != nil {
		t.Fatalf("充值测试币失败: %v", err)
	}
}

func TestReaderLockedWithoutPurchase(t *testing.T) {
	f := newReaderFixture(t, 200, 201, 0)
	view, err := f.svc.LoadReader(context.Background(), novel.ReaderRequest{
		UserID: f.userID, BookID: f.bookID, ChapterID: f.chapter.ID,
	})
	if err != nil {
		t.Fatalf("LoadReader: %v", err)
	}
	if view.Decision.Allowed {
		t.Fatal("未购买不应放行")
	}
	if !view.Truncated || len(view.Paragraphs) != 3 {
		t.Fatalf("应只返回前三段试读，实际 %d 段（Truncated=%v）", len(view.Paragraphs), view.Truncated)
	}
	if view.Decision.FinalCoins != 10 {
		t.Fatalf("单章价应为 10，实际 %d", view.Decision.FinalCoins)
	}
}

func TestReaderUnlocksAfterPurchase(t *testing.T) {
	f := newReaderFixture(t, 202, 203, 0)
	ctx := context.Background()

	receipt, err := f.buyer.Buy(ctx, purchase.Request{
		UserID: f.userID, OperationKey: "buy-1", Kind: purchase.KindChapter,
		MediaType: purchase.MediaNovel, SeriesID: f.bookID, EpisodeID: f.chapter.ID,
	})
	if err != nil {
		t.Fatalf("Buy: %v", err)
	}
	if !receipt.Unlocked {
		t.Fatal("购买后应解锁")
	}
	// 赠币 5 先扣，剩余 5 扣真金。
	if receipt.BonusConsumedMinor != 5 || receipt.PaidConsumedMinor != 5 {
		t.Fatalf("双轨拆分错误：bonus=%d paid=%d", receipt.BonusConsumedMinor, receipt.PaidConsumedMinor)
	}

	view, err := f.svc.LoadReader(ctx, novel.ReaderRequest{
		UserID: f.userID, BookID: f.bookID, ChapterID: f.chapter.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !view.Decision.Allowed || view.Truncated {
		t.Fatalf("购买后应返回全文，实际 %+v truncated=%v", view.Decision, view.Truncated)
	}
	if view.Decision.Rule != paywall.RuleEpisodePurchased {
		t.Fatalf("命中规则应为 L2 已购，实际 %q", view.Decision.Rule)
	}
}

func TestAutoSubscribeChargesOnce(t *testing.T) {
	f := newReaderFixture(t, 204, 205, 0)
	ctx := context.Background()

	if err := f.svc.SetAutoSubscribe(ctx, f.userID, f.bookID, true); err != nil {
		t.Fatal(err)
	}
	view, err := f.svc.LoadReader(ctx, novel.ReaderRequest{
		UserID: f.userID, BookID: f.bookID, ChapterID: f.chapter.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !view.AutoSubscribe || !view.Decision.CanAutoSubscribe {
		t.Fatalf("自动订阅应可用：shelf=%v decision=%+v", view.AutoSubscribe, view.Decision)
	}

	opKey := paywall.AutoSubscribeOpKey(f.userID, f.chapter.ID)
	for i := 0; i < 3; i++ {
		if _, err := f.buyer.Buy(ctx, purchase.Request{
			UserID: f.userID, OperationKey: opKey, Kind: purchase.KindChapter,
			MediaType: purchase.MediaNovel, SeriesID: f.bookID, EpisodeID: f.chapter.ID,
		}); err != nil {
			t.Fatalf("第 %d 次自动订阅失败: %v", i+1, err)
		}
	}

	var purchases int64
	f.db.Raw(`SELECT COUNT(*) FROM media_episode_purchases WHERE user_id = ? AND media_type = 'novel' AND episode_id = ?`,
		f.userID, f.chapter.ID).Scan(&purchases)
	if purchases != 1 {
		t.Fatalf("同一幂等键应只落一张凭证，实际 %d", purchases)
	}

	// 账户余额：赠币 5 已耗尽，真金从 100 扣到 95。
	var bonus, paid int64
	f.db.Raw(`SELECT COALESCE(MAX(CASE WHEN asset='coins_bonus' THEN balance_minor END),0),
	                  COALESCE(MAX(CASE WHEN asset='coins_paid' THEN balance_minor END),0)
	           FROM ledger_accounts WHERE user_id = ?`, f.userID).Row().Scan(&bonus, &paid)
	if bonus != 0 || paid != 95 {
		t.Fatalf("重复自动订阅不应重复扣款：bonus=%d paid=%d", bonus, paid)
	}
}

func TestConcurrentBuyAndAutoSubscribeNoDoubleCharge(t *testing.T) {
	f := newReaderFixture(t, 206, 207, 0)
	ctx := context.Background()

	const workers = 6
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// 一半用自动订阅的确定性键，一半用各自的手动键，模拟「静默扣费 vs 点击购买」。
			key := paywall.AutoSubscribeOpKey(f.userID, f.chapter.ID)
			if i%2 == 1 {
				key = "manual-" + itoa(int64(i))
			}
			_, errs[i] = f.buyer.Buy(ctx, purchase.Request{
				UserID: f.userID, OperationKey: key, Kind: purchase.KindChapter,
				MediaType: purchase.MediaNovel, SeriesID: f.bookID, EpisodeID: f.chapter.ID,
			})
		}(i)
	}
	wg.Wait()

	// 所有调用都应「成功或明确告知已购」，不能出现「扣两次钱只给一章」。
	for i, err := range errs {
		if err != nil {
			t.Logf("worker %d: %v", i, err)
		}
	}
	var purchases, txCount int64
	f.db.Raw(`SELECT COUNT(*) FROM media_episode_purchases WHERE user_id = ? AND media_type = 'novel' AND episode_id = ?`,
		f.userID, f.chapter.ID).Scan(&purchases)
	f.db.Raw(`SELECT COUNT(*) FROM ledger_transactions WHERE reason = 'media_purchase'`).Scan(&txCount)
	if purchases != 1 {
		t.Fatalf("并发购买应只落一张凭证，实际 %d", purchases)
	}
	// 只有真正落凭证的那一次扣款能留在账本里；其余事务必须整体回滚。
	if txCount != 1 {
		t.Fatalf("并发购买应只产生 1 笔扣款交易，实际 %d", txCount)
	}

	var paid int64
	f.db.Raw(`SELECT COALESCE(MAX(CASE WHEN asset='coins_paid' THEN balance_minor END),0)
	           FROM ledger_accounts WHERE user_id = ?`, f.userID).Scan(&paid)
	if paid != 95 {
		t.Fatalf("只应扣 5 真金（赠币 5 抵扣），实际余额 %d", paid)
	}
}

func TestReaderReturnsNothingForDraftChapter(t *testing.T) {
	f := newReaderFixture(t, 208, 209, 0)
	ctx := context.Background()

	draft, err := f.svc.SaveChapter(ctx, f.bookID, f.authorID, novel.ChapterInput{
		Title: "草稿", ContentText: content(2, 400),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.LoadReader(ctx, novel.ReaderRequest{
		UserID: f.userID, BookID: f.bookID, ChapterID: draft.ID,
	}); err == nil {
		t.Fatal("未发布章节对读者不可见")
	}
}
