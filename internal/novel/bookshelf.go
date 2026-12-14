package novel

import (
	"context"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 书架：收藏关系 + 自动订阅开关 + 段落级阅读进度。
//
// bookmark_count（作品维度）与 total_read_seconds/fan_exp_points（粉丝维度）
// 不属于本文件：阶段 4 的 engagement 与后续粉丝体系各自维护，避免双写。

// validShelfTarget 校验书架主键。用户/作品 id 非法时直接拒绝，
// 否则 ON CONFLICT 会为不存在的主体建出一行孤儿书架。
func validShelfTarget(userID, bookID int64) error {
	if userID <= 0 {
		return httpx.BadRequest("invalid_user", "用户无效")
	}
	if bookID <= 0 {
		return httpx.BadRequest("invalid_book", "作品无效")
	}
	return nil
}

// UpsertShelf 把作品加入书架并标记为主动收藏。
//
// 重复「加入书架」必须是幂等的：读者可能连点两次按钮，也可能从多个入口
// （详情页、阅读器、历史足迹）同时触发。
//
// 与 TouchProgress 的区别：后者只是记录阅读位置，会建行但 bookmarked=false；
// 只有这里（以及 UI 上的「加入书架」）才计入收藏与转化率。
func (s *Service) UpsertShelf(ctx context.Context, userID, bookID int64) (*NovelBookshelf, error) {
	return s.SetBookmarked(ctx, userID, bookID, true, "detail")
}

// SetBookmarked 显式加入/移出书架，并记一条增删事件。
//
// 事件表是「净收藏」的唯一依据：书架行本身没有删除路径，单看 created_at
// 会把「打开过一章就自动建行」也算成收藏。
func (s *Service) SetBookmarked(ctx context.Context, userID, bookID int64, on bool, channel string) (*NovelBookshelf, error) {
	if err := validShelfTarget(userID, bookID); err != nil {
		return nil, err
	}
	if channel == "" {
		channel = "detail"
	}
	var out NovelBookshelf
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// RETURNING 里带上切换前的状态，只有「真的变了」才记事件，
		// 避免读者反复点同一个按钮把净收藏刷成负数。
		var was bool
		if err := tx.Raw(`
			SELECT COALESCE((SELECT bookmarked FROM novel_bookshelves WHERE user_id = ? AND book_id = ?), FALSE)`,
			userID, bookID).Scan(&was).Error; err != nil {
			return err
		}
		if err := tx.Raw(`
			INSERT INTO novel_bookshelves (user_id, book_id, bookmarked, bookmarked_at, last_read_at)
			VALUES (?, ?, ?, CASE WHEN ? THEN now() END, now())
			ON CONFLICT (user_id, book_id) DO UPDATE SET
				bookmarked = EXCLUDED.bookmarked,
				bookmarked_at = CASE
					WHEN EXCLUDED.bookmarked THEN COALESCE(novel_bookshelves.bookmarked_at, now())
					ELSE novel_bookshelves.bookmarked_at
				END,
				last_read_at = now()
			RETURNING *`, userID, bookID, on, on).Scan(&out).Error; err != nil {
			return err
		}
		if was == on {
			return nil
		}
		action := "remove"
		if on {
			action = "add"
		}
		// chapter_id 取读者当前进度：章节明细里的「本章新增收藏」由此而来。
		// 新加的书架行没有进度（last_chapter_id=0），此时记 0，不计入任何章节。
		return tx.Exec(`
			INSERT INTO novel_shelf_events (user_id, book_id, chapter_id, action, channel)
			VALUES (?, ?, ?, ?, ?)`,
			userID, bookID, out.LastChapterID, action, channel).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// IsBookmarked 读取主动收藏状态（不含阅读进度行）。
func (s *Service) IsBookmarked(ctx context.Context, userID, bookID int64) bool {
	if userID <= 0 || bookID <= 0 {
		return false
	}
	var on bool
	_ = s.db.WithContext(ctx).Raw(
		`SELECT COALESCE((SELECT bookmarked FROM novel_bookshelves WHERE user_id = ? AND book_id = ?), FALSE)`,
		userID, bookID).Scan(&on).Error
	return on
}

// GetShelf 读取书架行；未收藏返回 (nil, nil)，由调用方决定展示逻辑。
func (s *Service) GetShelf(ctx context.Context, userID, bookID int64) (*NovelBookshelf, error) {
	if err := validShelfTarget(userID, bookID); err != nil {
		return nil, err
	}
	var out NovelBookshelf
	if err := s.db.WithContext(ctx).Raw(
		`SELECT * FROM novel_bookshelves WHERE user_id = ? AND book_id = ?`,
		userID, bookID).Scan(&out).Error; err != nil {
		return nil, err
	}
	if out.ID == 0 {
		return nil, nil
	}
	return &out, nil
}

// SetAutoSubscribe 设置自动订阅开关。
//
// 用 upsert 而不是 UPDATE：阅读器允许未收藏的读者直接开启自动订阅，
// 此时应当顺便建出书架行，否则开关会静默丢失。
func (s *Service) SetAutoSubscribe(ctx context.Context, userID, bookID int64, on bool) error {
	if err := validShelfTarget(userID, bookID); err != nil {
		return err
	}
	return s.db.WithContext(ctx).Exec(`
		INSERT INTO novel_bookshelves (user_id, book_id, auto_subscribe)
		VALUES (?, ?, ?)
		ON CONFLICT (user_id, book_id) DO UPDATE SET auto_subscribe = EXCLUDED.auto_subscribe`,
		userID, bookID, on).Error
}

// ToggleAutoSubscribe 翻转自动订阅并返回新值。
//
// 在一条语句里读改写：先查再写会在并发点击下丢更新，且多一次往返。
func (s *Service) ToggleAutoSubscribe(ctx context.Context, userID, bookID int64) (bool, error) {
	if err := validShelfTarget(userID, bookID); err != nil {
		return false, err
	}
	var on bool
	err := s.db.WithContext(ctx).Raw(`
		INSERT INTO novel_bookshelves (user_id, book_id, auto_subscribe)
		VALUES (?, ?, TRUE)
		ON CONFLICT (user_id, book_id) DO UPDATE
			SET auto_subscribe = NOT novel_bookshelves.auto_subscribe
		RETURNING auto_subscribe`, userID, bookID).Scan(&on).Error
	if err != nil {
		return false, err
	}
	return on, nil
}

// TouchProgress 记录段落级阅读进度并清掉追更红点。
//
// 这里直接写库（而不是走 engagement 的 Redis 写缓冲）：书架进度是「恢复
// 阅读位置」的强一致数据，读者关掉页面立刻重进必须能定位到原段落。
//
// 新行显式写 bookmarked=false：打开章节不等于收藏，收藏只由 SetBookmarked 产生。
func (s *Service) TouchProgress(ctx context.Context, userID, bookID, chapterID int64, chapterNo int, paraHash string) error {
	if err := validShelfTarget(userID, bookID); err != nil {
		return err
	}
	if chapterID <= 0 {
		return httpx.BadRequest("invalid_chapter", "章节无效")
	}
	if chapterNo < 0 {
		chapterNo = 0
	}
	// 调用方通常只有章节 id（路由参数就是 cid），章号在这里补齐，
	// 避免每个调用点都先查一次。
	if chapterNo == 0 {
		_ = s.db.WithContext(ctx).Raw(
			`SELECT chapter_no FROM novel_chapters WHERE id = ? AND book_id = ?`,
			chapterID, bookID).Scan(&chapterNo).Error
	}
	// last_para_hash 是 VARCHAR(16)：段评哈希固定 8 位十六进制，这里再兜一次，
	// 防止客户端传入超长值直接触发数据库长度错误。
	paraHash = truncateRunes(paraHash, 16)
	return s.db.WithContext(ctx).Exec(`
		INSERT INTO novel_bookshelves
			(user_id, book_id, last_chapter_id, last_chapter_no, last_para_hash, has_unread_update, last_read_at, bookmarked)
		VALUES (?, ?, ?, ?, ?, FALSE, now(), FALSE)
		ON CONFLICT (user_id, book_id) DO UPDATE SET
			last_chapter_id = EXCLUDED.last_chapter_id,
			last_chapter_no = EXCLUDED.last_chapter_no,
			last_para_hash = EXCLUDED.last_para_hash,
			has_unread_update = FALSE,
			last_read_at = now()`,
		userID, bookID, chapterID, chapterNo, paraHash).Error
}

// MarkChapterOpened 记录「读者打开了这一章」。
//
// 与 TouchProgress 的分工：这里只有服务端知道的章节级位置；段落锚点由阅读
// 心跳带着客户端上报的 para_hash 写入。换章时清空锚点，同一章重进则保留 ——
// 否则「上次读到」会把读者带到另一章的某个不存在的段落。
//
// 每打开一章一次 UPSERT：书架进度是「关掉页面立刻重进还能定位」的强一致
// 数据，不能像阅读时长那样进 Redis 缓冲。
func (s *Service) MarkChapterOpened(ctx context.Context, userID, bookID, chapterID int64, chapterNo int) error {
	if err := validShelfTarget(userID, bookID); err != nil {
		return err
	}
	if chapterID <= 0 {
		return httpx.BadRequest("invalid_chapter", "章节无效")
	}
	if chapterNo < 0 {
		chapterNo = 0
	}
	return s.db.WithContext(ctx).Exec(`
		INSERT INTO novel_bookshelves
			(user_id, book_id, last_chapter_id, last_chapter_no, last_para_hash, has_unread_update, last_read_at, bookmarked)
		VALUES (?, ?, ?, ?, '', FALSE, now(), FALSE)
		ON CONFLICT (user_id, book_id) DO UPDATE SET
			last_chapter_id = EXCLUDED.last_chapter_id,
			last_chapter_no = EXCLUDED.last_chapter_no,
			last_para_hash = CASE
				WHEN novel_bookshelves.last_chapter_id = EXCLUDED.last_chapter_id
				THEN novel_bookshelves.last_para_hash ELSE '' END,
			has_unread_update = FALSE,
			last_read_at = now()`,
		userID, bookID, chapterID, chapterNo).Error
}

// truncateRunes 按字符（而非字节）截断，避免把多字节字符切成乱码。
func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
