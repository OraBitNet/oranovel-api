//go:build integration

package engagement_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/engagement"
	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// 集成测试覆盖单元测试碰不到的两处 SQL 语义：
//   - user_histories 的 ON CONFLICT ... WHERE last_viewed_at <= EXCLUDED（防回退）
//   - 追更红点的集合式 UPDATE

func newService(t *testing.T) (*engagement.Service, *miniredis.Miniredis, *redis.Client) {
	t.Helper()
	svc, mr, rc, _ := newServiceWithBus(t)
	return svc, mr, rc
}

func newServiceWithBus(t *testing.T) (*engagement.Service, *miniredis.Miniredis, *redis.Client, *event.Bus) {
	t.Helper()
	db := testdb.Start(t)
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	bus := event.New(log)
	svc := engagement.NewService(engagement.Options{
		DB: db, Redis: rc, Events: bus, Log: log,
	})
	return svc, mr, rc, bus
}

func TestHistoryFlushPersistsToPostgres(t *testing.T) {
	svc, _, _ := newService(t)
	ctx := context.Background()

	if err := svc.ReportHistory(ctx, 501, engagement.HistoryInput{
		TargetType: "novel", TargetID: 9001, SubTargetID: 12,
		ProgressLabel: "第 12 章", ProgressPercent: 40,
		Metadata: engagement.HistoryMetadata{Title: "测试作品", Href: "/books/9001"},
	}); err != nil {
		t.Fatalf("ReportHistory: %v", err)
	}
	if n, err := svc.Flush(ctx, 100); err != nil || n != 1 {
		t.Fatalf("Flush = %d, %v", n, err)
	}

	rows, err := svc.ListHistory(ctx, 501, 10)
	if err != nil {
		t.Fatalf("ListHistory: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("应有 1 行，实际 %d", len(rows))
	}
	if rows[0].ProgressPercent != 40 || rows[0].SubTargetID != 12 {
		t.Fatalf("落库内容不符: %+v", rows[0])
	}
	if string(rows[0].Metadata) == "" || string(rows[0].Metadata) == "{}" {
		t.Fatalf("metadata 快照应被保留，实际 %q", rows[0].Metadata)
	}
}

// TestHistoryUpsertNeverRegressesLastViewedAt 验证 ON CONFLICT 的 WHERE 子句：
// 用一条更早的记录覆盖时必须被忽略。
func TestHistoryUpsertNeverRegressesLastViewedAt(t *testing.T) {
	svc, mr, rc := newService(t)
	ctx := context.Background()
	newer := time.Now().UTC().Truncate(time.Second)

	if _, err := rc.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.HSet(ctx, "engagement:history:buf:601", "novel:1",
			`{"t":"novel","id":1,"pp":90,"at":"`+newer.Format(time.RFC3339)+`"}`)
		p.HSet(ctx, "engagement:history:buf:601", "novel:2",
			`{"t":"novel","id":2,"pp":10,"at":"`+newer.Add(-time.Hour).Format(time.RFC3339)+`"}`)
		p.SAdd(ctx, "engagement:history:dirty_users", 601)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Flush(ctx, 10); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// 再塞一条更早的同一目标记录。
	older := newer.Add(-48 * time.Hour)
	if err := rc.HSet(ctx, "engagement:history:buf:601", "novel:1",
		`{"t":"novel","id":1,"pp":1,"at":"`+older.Format(time.RFC3339)+`"}`).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rc.SAdd(ctx, "engagement:history:dirty_users", 601).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Flush(ctx, 10); err != nil {
		t.Fatalf("第二次 Flush: %v", err)
	}

	rows, err := svc.ListHistory(ctx, 601, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.TargetID == 1 && r.ProgressPercent != 90 {
			t.Fatalf("更早的记录不得覆盖较新的进度，实际 %d", r.ProgressPercent)
		}
	}
	_ = mr
}

func TestBookmarkRedDotRoundTrip(t *testing.T) {
	svc, _, _, bus := newServiceWithBus(t)
	ctx := context.Background()

	for _, uid := range []int64{701, 702} {
		if err := svc.AddBookmark(ctx, uid, "novel", 4242, ""); err != nil {
			t.Fatalf("AddBookmark: %v", err)
		}
	}
	bus.Publish(ctx, event.TopicContentEpisodePublished, contract.EpisodePublished{
		ContentType: "novel", SeriesID: 4242, EpisodeID: 1, EpisodeNo: 1,
	})

	for _, uid := range []int64{701, 702} {
		rows, err := svc.ListBookmarks(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || !rows[0].HasUpdate {
			t.Fatalf("用户 %d 的红点应被点亮: %+v", uid, rows)
		}
	}

	if err := svc.MarkRead(ctx, 701, "novel", 4242, 999); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}
	rows, _ := svc.ListBookmarks(ctx, 701)
	if rows[0].HasUpdate || rows[0].LastReadSubID != 999 {
		t.Fatalf("读到最新章后应熄灭并记录进度: %+v", rows[0])
	}
	// 另一位读者的红点不受影响。
	rows, _ = svc.ListBookmarks(ctx, 702)
	if !rows[0].HasUpdate {
		t.Fatal("其他读者的红点不应被误清")
	}
}

func TestCuratedListLikeAndCounts(t *testing.T) {
	svc, _, _ := newService(t)
	ctx := context.Background()

	l, err := svc.CreateList(ctx, 801, engagement.ListInput{Title: "集成书单"})
	if err != nil {
		t.Fatalf("CreateList: %v", err)
	}
	if err := svc.AddListItem(ctx, 801, l.ID, "novel", 11, "很好", 1); err != nil {
		t.Fatalf("AddListItem: %v", err)
	}
	if err := svc.AddListItem(ctx, 801, l.ID, "novel", 12, "也不错", 2); err != nil {
		t.Fatalf("AddListItem: %v", err)
	}
	if changed, err := svc.LikeList(ctx, 802, l.ID); err != nil || !changed {
		t.Fatalf("LikeList = %v, %v", changed, err)
	}
	if changed, err := svc.LikeList(ctx, 802, l.ID); err != nil || changed {
		t.Fatalf("重复点赞应幂等: %v, %v", changed, err)
	}

	got, items, err := svc.ListDetail(ctx, 802, l.ID)
	if err != nil {
		t.Fatalf("ListDetail: %v", err)
	}
	if got.ItemsCount != 2 || got.LikesCount != 1 || len(items) != 2 {
		t.Fatalf("计数不符: items=%d likes=%d rows=%d", got.ItemsCount, got.LikesCount, len(items))
	}

	if err := svc.RemoveListItem(ctx, 801, l.ID, "novel", 11); err != nil {
		t.Fatalf("RemoveListItem: %v", err)
	}
	got, _, _ = svc.ListDetail(ctx, 802, l.ID)
	if got.ItemsCount != 1 {
		t.Fatalf("移除后 items_count 应为 1，实际 %d", got.ItemsCount)
	}

	if _, err := svc.UnlikeList(ctx, 802, l.ID); err != nil {
		t.Fatal(err)
	}
	got, _, _ = svc.ListDetail(ctx, 802, l.ID)
	if got.LikesCount != 0 {
		t.Fatalf("取消点赞后 likes_count 应为 0，实际 %d", got.LikesCount)
	}
}
