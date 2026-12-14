//go:build integration

package novel_test

import (
	"context"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/novel"
)

// 付费墙批量重算的 SQL 语义：单事务生效、跳过 override、按字数定价。

func seedChapter(t *testing.T, svc *novel.Service, bookID, authorID int64,
	title string, words int, access string, price int64, override bool) *novel.NovelChapter {
	t.Helper()
	// 单段正文，字数即目标字数，便于断言千字价。
	body := content(1, words)
	ch, err := svc.SaveChapter(context.Background(), bookID, authorID, novel.ChapterInput{
		Title: title, ContentText: body, AccessType: access, PriceCoins: price,
		IsAccessOverride: override,
	})
	if err != nil {
		t.Fatalf("seedChapter(%s): %v", title, err)
	}
	return ch
}

func publishAll(t *testing.T, svc *novel.Service, authorID int64, chapters ...*novel.NovelChapter) {
	t.Helper()
	for _, ch := range chapters {
		if _, err := svc.PublishChapter(context.Background(), ch.ID, authorID); err != nil {
			t.Fatalf("publish %d: %v", ch.ID, err)
		}
	}
}

func TestBatchRecalculateAppliesFreeNThenPaid(t *testing.T) {
	svc, db := stage5Fixture(t)
	bookID := seedBook(t, db, 110, "free_n_then_paid", 20)

	// 12 章、每章约 1000 字。
	chapters := make([]*novel.NovelChapter, 0, 12)
	for i := 1; i <= 12; i++ {
		chapters = append(chapters, seedChapter(t, svc, bookID, 110, "第"+itoa(int64(i))+"章", 1000, "paid", 99, false))
	}
	publishAll(t, svc, 110, chapters...)

	// 作者把「前 20 章免费」改成「前 5 章免费」。
	affected, err := svc.RecalculatePaywallForAuthor(context.Background(), bookID, 110)
	if err != nil {
		t.Fatalf("RecalculatePaywallForAuthor: %v", err)
	}
	if affected != 12 {
		t.Fatalf("应重算 12 章，实际 %d", affected)
	}

	// 但由于 settings 还是 20，所有章节仍是免费；真正改设置要调 UpdatePaywallSettings。
	free := 20
	in := novel.PaywallInput{FreeChapterCount: &free}
	if _, n, err := svc.UpdatePaywallSettings(context.Background(), bookID, 110, in); err != nil {
		t.Fatalf("UpdatePaywallSettings: %v", err)
	} else if n != 12 {
		t.Fatalf("设置变更应重算 12 章，实际 %d", n)
	}

	five := 5
	if _, n, err := svc.UpdatePaywallSettings(context.Background(), bookID, 110,
		novel.PaywallInput{FreeChapterCount: &five}); err != nil {
		t.Fatalf("UpdatePaywallSettings(5): %v", err)
	} else if n != 12 {
		t.Fatalf("应重算 12 章，实际 %d", n)
	}

	var rows []struct {
		No     int    `gorm:"column:no"`
		Access string `gorm:"column:access"`
		Price  int64  `gorm:"column:price"`
	}
	if err := db.Raw(`SELECT chapter_no AS no, access_type AS access, price_coins AS price
		FROM novel_chapters WHERE book_id = ? ORDER BY chapter_no`, bookID).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.No <= 5 {
			if r.Access != "free" || r.Price != 0 {
				t.Fatalf("第 %d 章应免费，实际 %+v", r.No, r)
			}
			continue
		}
		if r.Access != "paid" {
			t.Fatalf("第 %d 章应收费，实际 %+v", r.No, r)
		}
		// 千字价 5：1000 字 → 5 币（向上取整）。
		if r.Price != 5 {
			t.Fatalf("第 %d 章价格应为 5，实际 %d", r.No, r.Price)
		}
	}
}

func TestBatchRecalculateSkipsOverrideAndShortChapters(t *testing.T) {
	svc, db := stage5Fixture(t)
	// 前 0 章免费：真正考察「非免费区间」的定价。
	bookID := seedBook(t, db, 111, "free_n_then_paid", 0)

	normal := seedChapter(t, svc, bookID, 111, "正常章", 1000, "paid", 99, false)
	short := seedChapter(t, svc, bookID, 111, "请假条", 100, "paid", 99, false) // <300 字
	special := seedChapter(t, svc, bookID, 111, "福利番外", 1000, "free", 0, true)
	publishAll(t, svc, 111, normal, short, special)

	if _, err := svc.BatchRecalculatePaywall(context.Background(), bookID); err != nil {
		t.Fatalf("BatchRecalculatePaywall: %v", err)
	}

	var rows []struct {
		ID     int64  `gorm:"column:id"`
		Access string `gorm:"column:access"`
		Price  int64  `gorm:"column:price"`
	}
	db.Raw(`SELECT id, access_type AS access, price_coins AS price FROM novel_chapters
		WHERE book_id = ? ORDER BY chapter_no`, bookID).Scan(&rows)
	for _, r := range rows {
		switch r.ID {
		case normal.ID:
			if r.Access != "paid" || r.Price != 5 {
				t.Fatalf("正常章应按千字价收费，实际 %+v", r)
			}
		case short.ID:
			if r.Access != "free" || r.Price != 0 {
				t.Fatalf("不足 %d 字的通告章应自动免费，实际 %+v", 300, r)
			}
		case special.ID:
			if r.Access != "free" || r.Price != 0 {
				t.Fatalf("override 章节不应被批量重算改写，实际 %+v", r)
			}
		}
	}
}

func TestBatchRecalculateVIPSetsVipAccess(t *testing.T) {
	svc, db := stage5Fixture(t)
	bookID := seedBook(t, db, 112, "free_n_then_vip", 0)
	ch := seedChapter(t, svc, bookID, 112, "VIP 章", 2000, "free", 0, false)
	publishAll(t, svc, 112, ch)

	if _, err := svc.BatchRecalculatePaywall(context.Background(), bookID); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Access string `gorm:"column:access"`
		Price  int64  `gorm:"column:price"`
	}
	db.Raw(`SELECT access_type AS access, price_coins AS price FROM novel_chapters WHERE id = ?`, ch.ID).
		Scan(&got)
	if got.Access != "vip" || got.Price != 10 {
		t.Fatalf("VIP 模式应落 vip 且按千字价 10，实际 %+v", got)
	}
}

func TestBatchRecalculateManualModeLeavesChaptersAlone(t *testing.T) {
	svc, db := stage5Fixture(t)
	bookID := seedBook(t, db, 113, "manual", 0)
	ch := seedChapter(t, svc, bookID, 113, "手定价", 1000, "paid", 77, false)
	publishAll(t, svc, 113, ch)

	if _, err := svc.BatchRecalculatePaywall(context.Background(), bookID); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Access string `gorm:"column:access"`
		Price  int64  `gorm:"column:price"`
	}
	db.Raw(`SELECT access_type AS access, price_coins AS price FROM novel_chapters WHERE id = ?`, ch.ID).Scan(&got)
	if got.Price != 77 || got.Access != "paid" {
		t.Fatalf("manual 模式不应改动章节定价，实际 %+v", got)
	}
}

func TestBatchRecalculateRejectsForeignAuthor(t *testing.T) {
	svc, db := stage5Fixture(t)
	bookID := seedBook(t, db, 114, "free_n_then_paid", 0)
	if _, err := svc.RecalculatePaywallForAuthor(context.Background(), bookID, 999); err == nil {
		t.Fatal("非作者不应能重算他人作品")
	}
}
