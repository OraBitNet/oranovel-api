package engagement

import (
	"context"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/event"
)

func TestEpisodePublishedLightsUpRedDot(t *testing.T) {
	bus := event.New(testLogger())
	bstore := newMemBookmarkStore()
	svc := NewService(Options{Events: bus, Log: testLogger(), BookmarkStore: bstore})
	ctx := context.Background()

	// 三个读者收藏同一本书，另一个人收藏别的书。
	for _, uid := range []int64{1, 2, 3} {
		if err := svc.AddBookmark(ctx, uid, "novel", 500, ""); err != nil {
			t.Fatalf("AddBookmark: %v", err)
		}
	}
	if err := svc.AddBookmark(ctx, 4, "novel", 999, ""); err != nil {
		t.Fatalf("AddBookmark: %v", err)
	}

	bus.Publish(ctx, event.TopicContentEpisodePublished, contract.EpisodePublished{
		ContentType: "novel", SeriesID: 500, EpisodeID: 8001, EpisodeNo: 31,
	})

	for _, uid := range []int64{1, 2, 3} {
		b, ok := bstore.get(uid, "novel", 500)
		if !ok || !b.HasUpdate {
			t.Fatalf("读者 %d 的红点应被点亮", uid)
		}
	}
	if b, _ := bstore.get(4, "novel", 999); b.HasUpdate {
		t.Fatal("未收藏该作品的用户不应受影响")
	}

	// 重复发布只应影响仍为 FALSE 的行（幂等）。
	bus.Publish(ctx, event.TopicContentEpisodePublished, contract.EpisodePublished{
		ContentType: "novel", SeriesID: 500, EpisodeID: 8002, EpisodeNo: 32,
	})
	if bstore.markCalls != 2 {
		t.Fatalf("MarkUpdate 应被调用两次，实际 %d", bstore.markCalls)
	}
}

func TestEpisodePublishedAcceptsPointerPayload(t *testing.T) {
	bus := event.New(testLogger())
	bstore := newMemBookmarkStore()
	svc := NewService(Options{Events: bus, Log: testLogger(), BookmarkStore: bstore})
	ctx := context.Background()

	if err := svc.AddBookmark(ctx, 1, "novel", 7, ""); err != nil {
		t.Fatalf("AddBookmark: %v", err)
	}
	bus.Publish(ctx, event.TopicContentEpisodePublished, &contract.EpisodePublished{
		ContentType: "novel", SeriesID: 7,
	})
	if b, _ := bstore.get(1, "novel", 7); !b.HasUpdate {
		t.Fatal("指针载荷也应点亮红点")
	}
}

func TestEpisodePublishedIgnoresMalformedPayload(t *testing.T) {
	bus := event.New(testLogger())
	bstore := newMemBookmarkStore()
	svc := NewService(Options{Events: bus, Log: testLogger(), BookmarkStore: bstore})
	ctx := context.Background()

	if err := svc.AddBookmark(ctx, 1, "novel", 1, ""); err != nil {
		t.Fatal(err)
	}
	bus.Publish(ctx, event.TopicContentEpisodePublished, "not-a-payload")
	bus.Publish(ctx, event.TopicContentEpisodePublished, contract.EpisodePublished{ContentType: "novel", SeriesID: 0})
	if bstore.markCalls != 0 {
		t.Fatalf("非法载荷不应触发扇出，实际调用 %d 次", bstore.markCalls)
	}
}

func TestMarkReadResetsOnlyTargetRow(t *testing.T) {
	bstore := newMemBookmarkStore()
	svc := NewService(Options{Log: testLogger(), BookmarkStore: bstore})
	ctx := context.Background()

	for _, id := range []int64{10, 11} {
		if err := svc.AddBookmark(ctx, 9, "novel", id, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := bstore.MarkUpdate(ctx, "novel", 10); err != nil {
		t.Fatal(err)
	}
	if _, err := bstore.MarkUpdate(ctx, "novel", 11); err != nil {
		t.Fatal(err)
	}

	if err := svc.MarkRead(ctx, 9, "novel", 10, 404); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}
	a, _ := bstore.get(9, "novel", 10)
	b, _ := bstore.get(9, "novel", 11)
	if a.HasUpdate || a.LastReadSubID != 404 {
		t.Fatalf("目标行应熄灭并记录进度，实际 %+v", a)
	}
	if !b.HasUpdate {
		t.Fatal("其它作品的红点不应被误清")
	}
}

func TestBookmarkIsIdempotentAndKeepsFolder(t *testing.T) {
	bstore := newMemBookmarkStore()
	svc := NewService(Options{Log: testLogger(), BookmarkStore: bstore})
	ctx := context.Background()

	if err := svc.AddBookmark(ctx, 1, "novel", 3, "waiting"); err != nil {
		t.Fatal(err)
	}
	if err := svc.AddBookmark(ctx, 1, "novel", 3, "finished"); err != nil {
		t.Fatalf("重复收藏应幂等: %v", err)
	}
	b, _ := bstore.get(1, "novel", 3)
	if b.FolderName != "waiting" {
		t.Fatalf("重复收藏不应覆盖已有分组，实际 %q", b.FolderName)
	}

	if err := svc.MoveBookmarkFolder(ctx, 1, "novel", 3, "finished"); err != nil {
		t.Fatal(err)
	}
	b, _ = bstore.get(1, "novel", 3)
	if b.FolderName != "finished" {
		t.Fatalf("移动分组失败，实际 %q", b.FolderName)
	}

	ok, err := svc.IsBookmarked(ctx, 1, "novel", 3)
	if err != nil || !ok {
		t.Fatalf("IsBookmarked = %v, %v", ok, err)
	}

	if err := svc.RemoveBookmark(ctx, 1, "novel", 3); err != nil {
		t.Fatal(err)
	}
	if ok, _ := svc.IsBookmarked(ctx, 1, "novel", 3); ok {
		t.Fatal("取消收藏后不应再命中")
	}
	// 取消不存在的收藏也应成功（幂等）。
	if err := svc.RemoveBookmark(ctx, 1, "novel", 3); err != nil {
		t.Fatalf("重复取消应幂等: %v", err)
	}
}

func TestBookmarkRejectsInvalidTarget(t *testing.T) {
	svc := NewService(Options{Log: testLogger(), BookmarkStore: newMemBookmarkStore()})
	ctx := context.Background()
	if err := svc.AddBookmark(ctx, 0, "novel", 1, ""); err == nil {
		t.Fatal("未登录应拒绝")
	}
	if err := svc.AddBookmark(ctx, 1, "podcast", 1, ""); err == nil {
		t.Fatal("非法类型应拒绝")
	}
	if err := svc.AddBookmark(ctx, 1, "novel", 0, ""); err == nil {
		t.Fatal("非法 id 应拒绝")
	}
}

func TestNormalizeFolder(t *testing.T) {
	if got := normalizeFolder("  "); got != "default" {
		t.Errorf("空分组应回落 default，实际 %q", got)
	}
	if got := normalizeFolder(" 养肥区 "); got != "养肥区" {
		t.Errorf("应去除空白，实际 %q", got)
	}
	long := "很长的分组名很长的分组名很长的分组名很长的分组名很长很长很长很长很长很长很长很长"
	got := normalizeFolder(long)
	if n := len([]rune(got)); n != 32 {
		t.Errorf("超长分组应截断到 32 字符，实际 %d", n)
	}
}
