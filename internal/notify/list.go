package notify

import (
	"context"
	"time"
)

// Notice 是通知列表里的一行。
type Notice struct {
	ID        int64
	Type      string
	Title     string
	Body      string
	TargetURL string
	IsRead    bool
	CreatedAt time.Time
}

// List 返回某用户的通知，按时间倒序分页。
//
// page 从 1 开始；size 夹在 1..50。总数用于分页控件。
func (s *Service) List(ctx context.Context, userID int64, page, size int) ([]Notice, int64, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return nil, 0, nil
	}
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 50 {
		size = 20
	}
	var total int64
	if err := s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM notifications WHERE user_id = ?", userID).Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	rows, err := s.db.WithContext(ctx).Raw(`
		SELECT id, type, title, body, target_url, is_read, created_at
		FROM notifications WHERE user_id = ?
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?`, userID, size, (page-1)*size).Rows()
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]Notice, 0, size)
	for rows.Next() {
		var n Notice
		if err := rows.Scan(&n.ID, &n.Type, &n.Title, &n.Body, &n.TargetURL, &n.IsRead, &n.CreatedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, n)
	}
	return out, total, rows.Err()
}

// MarkAllRead 把某用户的全部未读通知标为已读，返回受影响行数。
func (s *Service) MarkAllRead(ctx context.Context, userID int64) (int64, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return 0, nil
	}
	res := s.db.WithContext(ctx).Exec(`
		UPDATE notifications SET is_read = true, read_at = now()
		WHERE user_id = ? AND is_read = false`, userID)
	return res.RowsAffected, res.Error
}

// MarkRead 把一条通知标为已读。
func (s *Service) MarkRead(ctx context.Context, userID, noticeID int64) error {
	if s == nil || s.db == nil || userID <= 0 || noticeID <= 0 {
		return nil
	}
	return s.db.WithContext(ctx).Exec(`
		UPDATE notifications SET is_read = true, read_at = now()
		WHERE id = ? AND user_id = ? AND is_read = false`, noticeID, userID).Error
}
