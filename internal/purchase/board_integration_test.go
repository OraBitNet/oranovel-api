//go:build integration

package purchase_test

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"git.orabit.net/orabit/oranovel-api/internal/leaderboard"
	"git.orabit.net/orabit/oranovel-api/internal/purchase"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// TestPurchaseRecordsBestsellerBoard 验证购买成功后会实时写入畅销榜，
// 且**只认真金**：赠币部分不得出现在 bestseller，但会进 fan 榜。
func TestPurchaseRecordsBestsellerBoard(t *testing.T) {
	db := testdb.Start(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	loc := time.UTC
	log := logger()
	led := ledgerService(t, db)
	board := leaderboard.NewService(leaderboard.Options{DB: db, Redis: rdb, Log: log, Loc: loc})

	f := &fixture{svc: purchase.NewService(purchase.Options{
		DB: db, Ledger: led, Log: log,
		Resolver:   newTestResolver(),
		ShareRatio: func(context.Context, int64, int64) int64 { return 7000 },
	}), led: led, db: db, ctx: context.Background()}
	f.svc.SetBoardRecorder(board)
	f.seedUsers(t)
	f.seedBook(t)
	f.credit(t, 1, 1000)

	rec, err := f.svc.Buy(f.ctx, purchase.Request{
		UserID: 1, OperationKey: "test-buy-board-1", Kind: purchase.KindChapter,
		MediaType: purchase.MediaNovel, SeriesID: 1, EpisodeID: 2,
	})
	if err != nil {
		t.Fatalf("购买失败: %v", err)
	}
	if rec.PaidConsumedMinor <= 0 {
		t.Fatalf("应消耗真金: %+v", rec)
	}

	entries, err := board.TopN(f.ctx, leaderboard.Query{
		Board: leaderboard.BoardBestseller, Media: leaderboard.MediaNovel,
		Period: leaderboard.PeriodDaily, Limit: 10,
	})
	if err != nil {
		t.Fatalf("读取畅销榜: %v", err)
	}
	if len(entries) != 1 || entries[0].MemberID != 1 {
		t.Fatalf("畅销榜 = %+v, want 作品 1", entries)
	}
	if entries[0].Score != rec.PaidConsumedMinor {
		t.Fatalf("畅销榜分值 = %d, want %d（只认真金）", entries[0].Score, rec.PaidConsumedMinor)
	}

	fans, err := board.TopN(f.ctx, leaderboard.Query{
		Board: leaderboard.BoardFan, Media: leaderboard.MediaNovel,
		Period: leaderboard.PeriodTotal, Limit: 10, SeriesID: 1,
	})
	if err != nil {
		t.Fatalf("读取粉丝榜: %v", err)
	}
	if len(fans) != 1 || fans[0].MemberID != 1 {
		t.Fatalf("粉丝榜 = %+v, want 读者 1", fans)
	}
	want := rec.PaidConsumedMinor + rec.BonusConsumedMinor
	if fans[0].Score != want {
		t.Fatalf("粉丝榜分值 = %d, want %d（真金+赠币）", fans[0].Score, want)
	}
}
