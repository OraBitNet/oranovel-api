package engagement

import (
	"context"
	"strings"

	"gorm.io/gorm"
)

// 本文件把「存储细节」收窄成三组小接口。
//
// 这样 Service 只依赖接口，单测可以注入内存假实现（照 internal/extension.Store
// + memstore_test.go 的先例），而生产路径由 GORM 实现。历史足迹写入
// 强制经过 Redis 缓冲，再由 Asynq 批量落库。

// historyStore 是历史足迹的持久化接口。
type historyStore interface {
	// UpsertHistory 批量幂等写入：同 (user_id,target_type,target_id) 覆盖，
	// 且不会让 last_viewed_at 回退（防止重试把更早的记录写回去）。
	UpsertHistory(ctx context.Context, rows []UserHistory) error
	ListHistory(ctx context.Context, userID int64, limit int) ([]UserHistory, error)
}

// bookmarkStore 是收藏夹与追更红点的持久化接口。
type bookmarkStore interface {
	Upsert(ctx context.Context, b UserBookmark) error
	MoveFolder(ctx context.Context, userID int64, targetType string, targetID int64, folder string) error
	Remove(ctx context.Context, userID int64, targetType string, targetID int64) error
	List(ctx context.Context, userID int64) ([]UserBookmark, error)
	Find(ctx context.Context, userID int64, targetType string, targetID int64) (*UserBookmark, error)
	// MarkUpdate 把某作品所有收藏者的红点点亮，返回受影响行数。
	MarkUpdate(ctx context.Context, targetType string, targetID int64) (int64, error)
	// ResetUpdate 在用户读到最新章时熄灭红点。
	ResetUpdate(ctx context.Context, userID int64, targetType string, targetID, lastReadSubID int64) error
}

// listStore 是公开书单的持久化接口。
type listStore interface {
	Create(ctx context.Context, l *UserCuratedList) error
	Update(ctx context.Context, l UserCuratedList) error
	Delete(ctx context.Context, id int64) error
	Get(ctx context.Context, id int64) (*UserCuratedList, error)
	// List 返回书单列表：creatorID>0 时只看该作者，否则只看公开书单。
	List(ctx context.Context, creatorID int64, contentType, sort string, page, size int) ([]UserCuratedList, int64, error)
	// ListPublicByCreator 只看某用户的公开书单（公开个人主页）。
	ListPublicByCreator(ctx context.Context, creatorID int64, page, size int) ([]UserCuratedList, int64, error)
	AddItem(ctx context.Context, it CuratedListItem) error
	RemoveItem(ctx context.Context, listID int64, targetType string, targetID int64) error
	Items(ctx context.Context, listID int64) ([]CuratedListItem, error)
	Like(ctx context.Context, listID, userID int64) (bool, error)
	Unlike(ctx context.Context, listID, userID int64) (bool, error)
}

// gormHistoryStore 是 historyStore 的 PostgreSQL 实现。
type gormHistoryStore struct{ db *gorm.DB }

// historyBatchSize 控制单条 INSERT 的行数：user_histories 有 8 列，
// 500 行 = 4000 个绑定参数，远低于 PostgreSQL 的 65535 上限。
const historyBatchSize = 500

func (s *gormHistoryStore) UpsertHistory(ctx context.Context, rows []UserHistory) error {
	if len(rows) == 0 {
		return nil
	}
	for start := 0; start < len(rows); start += historyBatchSize {
		end := start + historyBatchSize
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[start:end]
		placeholders := make([]string, 0, len(batch))
		args := make([]any, 0, len(batch)*8)
		for _, r := range batch {
			placeholders = append(placeholders, "(?, ?, ?, ?, ?, ?, ?, ?)")
			meta := r.Metadata
			if len(meta) == 0 {
				meta = []byte("{}")
			}
			args = append(args, r.UserID, r.TargetType, r.TargetID, r.SubTargetID,
				r.ProgressLabel, r.ProgressPercent, meta, r.LastViewedAt)
		}
		sql := `INSERT INTO user_histories
			(user_id, target_type, target_id, sub_target_id, progress_label, progress_percent, metadata, last_viewed_at)
			VALUES ` + strings.Join(placeholders, ", ") + `
			ON CONFLICT (user_id, target_type, target_id) DO UPDATE
			SET sub_target_id = EXCLUDED.sub_target_id,
			    progress_label = EXCLUDED.progress_label,
			    progress_percent = EXCLUDED.progress_percent,
			    metadata = EXCLUDED.metadata,
			    last_viewed_at = EXCLUDED.last_viewed_at
			WHERE user_histories.last_viewed_at <= EXCLUDED.last_viewed_at`
		if err := s.db.WithContext(ctx).Exec(sql, args...).Error; err != nil {
			return err
		}
	}
	return nil
}

func (s *gormHistoryStore) ListHistory(ctx context.Context, userID int64, limit int) ([]UserHistory, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	var rows []UserHistory
	err := s.db.WithContext(ctx).Raw(`
		SELECT id, user_id, target_type, target_id, sub_target_id, progress_label,
		       progress_percent, metadata, last_viewed_at
		FROM user_histories WHERE user_id = ?
		ORDER BY last_viewed_at DESC LIMIT ?`, userID, limit).Scan(&rows).Error
	return rows, err
}

// gormBookmarkStore 是 bookmarkStore 的 PostgreSQL 实现。
type gormBookmarkStore struct{ db *gorm.DB }

func (s *gormBookmarkStore) Upsert(ctx context.Context, b UserBookmark) error {
	folder := strings.TrimSpace(b.FolderName)
	if folder == "" {
		folder = "default"
	}
	// 重复收藏不覆盖 folder（保留用户已有的分组），也不重置红点。
	return s.db.WithContext(ctx).Exec(`
		INSERT INTO user_bookmarks (user_id, target_type, target_id, folder_name)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (user_id, target_type, target_id) DO NOTHING`,
		b.UserID, b.TargetType, b.TargetID, folder).Error
}

func (s *gormBookmarkStore) MoveFolder(ctx context.Context, userID int64, targetType string, targetID int64, folder string) error {
	if strings.TrimSpace(folder) == "" {
		folder = "default"
	}
	return s.db.WithContext(ctx).Exec(`
		UPDATE user_bookmarks SET folder_name = ?
		WHERE user_id = ? AND target_type = ? AND target_id = ?`,
		folder, userID, targetType, targetID).Error
}

func (s *gormBookmarkStore) Remove(ctx context.Context, userID int64, targetType string, targetID int64) error {
	return s.db.WithContext(ctx).Exec(`
		DELETE FROM user_bookmarks WHERE user_id = ? AND target_type = ? AND target_id = ?`,
		userID, targetType, targetID).Error
}

func (s *gormBookmarkStore) List(ctx context.Context, userID int64) ([]UserBookmark, error) {
	var rows []UserBookmark
	err := s.db.WithContext(ctx).Raw(`
		SELECT id, user_id, target_type, target_id, folder_name, has_update, last_read_sub_id, created_at
		FROM user_bookmarks WHERE user_id = ?
		ORDER BY has_update DESC, created_at DESC`, userID).Scan(&rows).Error
	return rows, err
}

func (s *gormBookmarkStore) Find(ctx context.Context, userID int64, targetType string, targetID int64) (*UserBookmark, error) {
	var b UserBookmark
	res := s.db.WithContext(ctx).Raw(`
		SELECT id, user_id, target_type, target_id, folder_name, has_update, last_read_sub_id, created_at
		FROM user_bookmarks WHERE user_id = ? AND target_type = ? AND target_id = ?`,
		userID, targetType, targetID).Scan(&b)
	if res.Error != nil {
		return nil, res.Error
	}
	if b.ID == 0 {
		return nil, nil
	}
	return &b, nil
}

func (s *gormBookmarkStore) MarkUpdate(ctx context.Context, targetType string, targetID int64) (int64, error) {
	// 一条集合式 UPDATE 点亮所有收藏者；配合 00202 的部分索引
	// (target_type, target_id) WHERE has_update = FALSE，命中范围最小。
	res := s.db.WithContext(ctx).Exec(`
		UPDATE user_bookmarks SET has_update = TRUE
		WHERE target_type = ? AND target_id = ? AND has_update = FALSE`,
		targetType, targetID)
	return res.RowsAffected, res.Error
}

func (s *gormBookmarkStore) ResetUpdate(ctx context.Context, userID int64, targetType string, targetID, lastReadSubID int64) error {
	return s.db.WithContext(ctx).Exec(`
		UPDATE user_bookmarks SET has_update = FALSE, last_read_sub_id = ?
		WHERE user_id = ? AND target_type = ? AND target_id = ? AND has_update = TRUE`,
		lastReadSubID, userID, targetType, targetID).Error
}

// gormListStore 是 listStore 的 PostgreSQL 实现。
type gormListStore struct{ db *gorm.DB }

func (s *gormListStore) Create(ctx context.Context, l *UserCuratedList) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO user_curated_lists (creator_id, content_type, title, description, cover_url, is_public)
			VALUES (?, ?, ?, ?, ?, ?)`,
			l.CreatorID, l.ContentType, l.Title, l.Description, l.CoverURL, l.IsPublic).Error; err != nil {
			return err
		}
		var id int64
		if err := tx.Raw(`
			SELECT id FROM user_curated_lists WHERE creator_id = ? ORDER BY id DESC LIMIT 1`,
			l.CreatorID).Scan(&id).Error; err != nil {
			return err
		}
		l.ID = id
		return nil
	})
}

func (s *gormListStore) Update(ctx context.Context, l UserCuratedList) error {
	u := newUpdate()
	if strings.TrimSpace(l.Title) != "" {
		u.set("title", strings.TrimSpace(l.Title))
	}
	if l.Description != "" {
		u.set("description", l.Description)
	}
	if l.CoverURL != "" {
		u.set("cover_url", l.CoverURL)
	}
	if l.ContentType != "" {
		u.set("content_type", l.ContentType)
	}
	u.set("is_public", l.IsPublic)
	sql, args := u.build()
	args = append(args, l.ID)
	res := s.db.WithContext(ctx).Exec(`UPDATE user_curated_lists SET `+sql+` WHERE id = ?`, args...)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return nil // 幂等：内容未变化时 RowsAffected 可能为 0
	}
	return nil
}

func (s *gormListStore) Delete(ctx context.Context, id int64) error {
	return s.db.WithContext(ctx).Exec(`DELETE FROM user_curated_lists WHERE id = ?`, id).Error
}

func (s *gormListStore) Get(ctx context.Context, id int64) (*UserCuratedList, error) {
	var l UserCuratedList
	res := s.db.WithContext(ctx).Raw(`
		SELECT id, creator_id, content_type, title, description, cover_url, is_public,
		       likes_count, items_count, created_at
		FROM user_curated_lists WHERE id = ?`, id).Scan(&l)
	if res.Error != nil {
		return nil, res.Error
	}
	if l.ID == 0 {
		return nil, nil
	}
	return &l, nil
}

func (s *gormListStore) List(ctx context.Context, creatorID int64, contentType, sort string, page, size int) ([]UserCuratedList, int64, error) {
	// 广场（creatorID==0）只看公开书单；个人视角（creatorID>0）允许带出私密。
	return s.list(ctx, creatorID, creatorID == 0, contentType, sort, page, size)
}

// ListPublicByCreator 返回某用户创建的公开书单（公开个人主页用）。
// 与 List 的唯一区别：即使 creatorID>0 也强制 is_public = TRUE。
func (s *gormListStore) ListPublicByCreator(ctx context.Context, creatorID int64, page, size int) ([]UserCuratedList, int64, error) {
	return s.list(ctx, creatorID, true, "", "latest", page, size)
}

// list 是书单查询的唯一实现，分页夹取与排序口径由 List / ListPublicByCreator 共用。
func (s *gormListStore) list(ctx context.Context, creatorID int64, publicOnly bool, contentType, sort string, page, size int) ([]UserCuratedList, int64, error) {
	if page < 1 {
		page = 1
	}
	if size <= 0 {
		size = 12
	}
	if size > 60 {
		size = 60
	}
	base := s.db.WithContext(ctx).Table("user_curated_lists")
	if creatorID > 0 {
		base = base.Where("creator_id = ?", creatorID)
	}
	if publicOnly {
		base = base.Where("is_public = TRUE")
	}
	if contentType != "" {
		base = base.Where("content_type = ?", contentType)
	}
	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	order := "likes_count DESC, id DESC"
	switch sort {
	case "latest", "new":
		order = "created_at DESC, id DESC"
	case "items":
		order = "items_count DESC, likes_count DESC, id DESC"
	}
	var rows []UserCuratedList
	err := base.Order(order).Offset((page - 1) * size).Limit(size).Scan(&rows).Error
	return rows, total, err
}

func (s *gormListStore) AddItem(ctx context.Context, it CuratedListItem) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`
			INSERT INTO curated_list_items (list_id, target_type, target_id, recommend_comment, sort_order)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (list_id, target_type, target_id) DO UPDATE
			SET recommend_comment = EXCLUDED.recommend_comment,
			    sort_order = EXCLUDED.sort_order`,
			it.ListID, it.TargetType, it.TargetID, it.RecommendComment, it.SortOrder)
		if res.Error != nil {
			return res.Error
		}
		return recountItems(tx, it.ListID)
	})
}

func (s *gormListStore) RemoveItem(ctx context.Context, listID int64, targetType string, targetID int64) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			DELETE FROM curated_list_items WHERE list_id = ? AND target_type = ? AND target_id = ?`,
			listID, targetType, targetID).Error; err != nil {
			return err
		}
		return recountItems(tx, listID)
	})
}

func (s *gormListStore) Items(ctx context.Context, listID int64) ([]CuratedListItem, error) {
	var rows []CuratedListItem
	err := s.db.WithContext(ctx).Raw(`
		SELECT list_id, target_type, target_id, recommend_comment, sort_order
		FROM curated_list_items WHERE list_id = ?
		ORDER BY sort_order ASC, target_id ASC`, listID).Scan(&rows).Error
	return rows, err
}

func (s *gormListStore) Like(ctx context.Context, listID, userID int64) (bool, error) {
	var inserted bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`
			INSERT INTO curated_list_likes (list_id, user_id) VALUES (?, ?)
			ON CONFLICT (list_id, user_id) DO NOTHING`, listID, userID)
		if res.Error != nil {
			return res.Error
		}
		// 只有真正插入新行时才增加计数，重复点赞幂等。
		if res.RowsAffected == 0 {
			return nil
		}
		inserted = true
		return tx.Exec(`
			UPDATE user_curated_lists SET likes_count = likes_count + 1 WHERE id = ?`, listID).Error
	})
	return inserted, err
}

func (s *gormListStore) Unlike(ctx context.Context, listID, userID int64) (bool, error) {
	var deleted bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`DELETE FROM curated_list_likes WHERE list_id = ? AND user_id = ?`, listID, userID)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		deleted = true
		return tx.Exec(`
			UPDATE user_curated_lists SET likes_count = GREATEST(likes_count - 1, 0) WHERE id = ?`,
			listID).Error
	})
	return deleted, err
}

// recountItems 重算 items_count（书单条目增删后调用，避免计数漂移）。
func recountItems(tx *gorm.DB, listID int64) error {
	return tx.Exec(`
		UPDATE user_curated_lists
		SET items_count = (SELECT COUNT(*) FROM curated_list_items WHERE list_id = ?)
		WHERE id = ?`, listID, listID).Error
}

// update 是列名/值累积器。列名只来自代码字面量，不拼接用户输入。
type update struct {
	cols []string
	args []any
}

func newUpdate() *update { return &update{} }

func (u *update) set(col string, v any) {
	u.cols = append(u.cols, col)
	u.args = append(u.args, v)
}

func (u *update) build() (string, []any) {
	parts := make([]string, len(u.cols))
	for i, c := range u.cols {
		parts[i] = c + " = ?"
	}
	return strings.Join(parts, ", "), u.args
}
