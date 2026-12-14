package signing

import (
	"context"

	"git.orabit.net/orabit/oranovel-api/internal/notify"
)

// Notifier 是签约流程需要的站内信能力（*notify.Service 满足该接口）。
//
// 用接口而不是直接依赖 *notify.Service：单测可以用空实现，领域层也不必关心
// 通知走站内信还是邮件。
type Notifier interface {
	Send(ctx context.Context, in notify.SendInput) error
}

// push 尽力把节点变更告诉作者。
//
// 通知失败不回滚已经完成的合同流转：合同效力优先，站内信只是提醒渠道。
func (s *Service) push(ctx context.Context, userID int64, title, body string) {
	if s == nil || s.notify == nil || userID <= 0 {
		return
	}
	_ = s.notify.Send(ctx, notify.SendInput{
		UserID:    userID,
		Type:      notify.TypeContract,
		Title:     title,
		Body:      body,
		TargetURL: "/studio/contracts",
	})
}

// bookAuthor 返回作品作者与标题，用于把授权结果通知到作者；查不到时返回零值。
func (s *Service) bookAuthor(ctx context.Context, bookID int64) (authorID int64, title string) {
	var row struct {
		AuthorID int64  `gorm:"column:author_id"`
		Title    string `gorm:"column:title"`
	}
	_ = s.db.WithContext(ctx).Raw(`SELECT author_id, title FROM novel_books WHERE id = ?`, bookID).
		Scan(&row).Error
	return row.AuthorID, row.Title
}
