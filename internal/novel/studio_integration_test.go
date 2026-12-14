//go:build integration

package novel_test

import (
	"context"
	"testing"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/novel"
)

// LatestChapter 是新建章节页「上次写到哪」的取数口径。
//
// 要点不是「能查出章节」，而是按 updated_at 而不是章号取最近的一行：
// 作者回头改旧章时，最近动过的可能是一个很小的章号；另外空书必须返回 nil，
// 前端据此不显示提示（否则会提示一章 id=0 的「第 0 章」）。
func TestLatestChapter(t *testing.T) {
	svc, db := stage5Fixture(t)
	const author int64 = 9821
	bookID := seedBook(t, db, author, "free", 0)
	ctx := context.Background()

	empty, err := svc.LatestChapter(ctx, bookID)
	if err != nil {
		t.Fatalf("空书取最近章节失败: %v", err)
	}
	if empty != nil {
		t.Fatalf("空书应返回 nil，实际 id=%d", empty.ID)
	}

	first, err := svc.SaveChapter(ctx, bookID, author, novel.ChapterInput{
		Title: "第一章", ContentText: "第一章的正文。",
	})
	if err != nil {
		t.Fatalf("建第一章失败: %v", err)
	}
	// 两章的 updated_at 必须能区分先后；默认精度足够，这里只隔开 20ms 以防
	// 时钟精度把两行写成同一时刻。
	time.Sleep(20 * time.Millisecond)
	second, err := svc.SaveChapter(ctx, bookID, author, novel.ChapterInput{
		Title: "第二章", ContentText: "第二章的正文。",
	})
	if err != nil {
		t.Fatalf("建第二章失败: %v", err)
	}

	got, err := svc.LatestChapter(ctx, bookID)
	if err != nil {
		t.Fatalf("取最近章节失败: %v", err)
	}
	if got == nil || got.ID != second.ID {
		t.Fatalf("最近改动应是第二章（id=%d），实际 %+v", second.ID, got)
	}
	if got.ChapterNo != 2 || got.Title != "第二章" || got.Status != novel.ChapterDraft {
		t.Fatalf("返回字段不对: %+v", got)
	}

	// 作者回头改旧章：最近改动变成第一章，章号更小 —— 这一条正是「按章号取
	// 最大」会答错的地方。
	if _, err := svc.UpdateChapter(ctx, first.ID, author, novel.ChapterInput{
		Title: "第一章", ContentText: "回头补了一段的第一章。",
	}); err != nil {
		t.Fatalf("改第一章失败: %v", err)
	}
	got, err = svc.LatestChapter(ctx, bookID)
	if err != nil {
		t.Fatalf("取最近章节失败: %v", err)
	}
	if got == nil || got.ID != first.ID {
		t.Fatalf("改过第一章后最近改动应是它（id=%d），实际 %+v", first.ID, got)
	}
}
