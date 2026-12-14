package signing

import (
	"context"
	"fmt"
	"math"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 到期巡检相关的审计事件与节点常量。
const (
	// EventExpired 记录「到期后自动置为已到期」。
	EventExpired = "expired"
	// EventExpiryReminder 记录提醒已发送，note 里放节点键用于幂等。
	EventExpiryReminder = "expiry_reminder"

	// ActorRoleSystem 是系统自动流转的事件角色（区别于 author / platform）。
	ActorRoleSystem = "system"

	// reminderWindow 是提醒窗口上限：进入 30 天内才开始提醒。
	reminderWindow = 30
)

// reminderBuckets 是提醒节点（天），由远及近。
var reminderBuckets = []int{30, 7, 1}

// ExpiryResult 是一次到期巡检的统计，写进任务日志便于排查。
type ExpiryResult struct {
	Contracts int
	Grants    int
	Reminders int
}

// notice 是事务提交后才发送的站内信，避免通知失败污染事务。
type notice struct {
	userID int64
	title  string
	body   string
}

// ExpireDue 把已到期的主合同与授权单置为 expired，并同步作品的签约角标。
//
// 合同到期时，其名下仍生效的授权单随主合同一起到期：授权单的 expires_at 本应
// 与合同一致，但运营手工改过合同期限时以合同为准。
func (s *Service) ExpireDue(ctx context.Context) (ExpiryResult, error) {
	var res ExpiryResult
	var notices []notice
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()

		var contracts []AuthorContract
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("status = ? AND expires_at IS NOT NULL AND expires_at <= ?", ContractActive, now).
			Find(&contracts).Error; err != nil {
			return err
		}
		for _, c := range contracts {
			if err := TransitionContract(c.Status, ContractExpired); err != nil {
				return err
			}
			if err := tx.Model(&AuthorContract{}).Where("id = ?", c.ID).
				Update("status", ContractExpired).Error; err != nil {
				return err
			}
			if err := recordEvent(tx, c.ID, 0, ActorRoleSystem, EventExpired,
				"合同到期，系统自动置为已到期", nil); err != nil {
				return err
			}
			res.Contracts++
			notices = append(notices, notice{
				userID: c.AuthorID,
				title:  "签约合同已到期",
				body:   "你的签约合同已到期，作品授权随之失效。如需续约请联系编辑。",
			})

			// 级联到期该合同下仍生效的授权单。
			var grants []BookGrant
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("contract_id = ? AND status = ?", c.ID, GrantActive).
				Find(&grants).Error; err != nil {
				return err
			}
			for _, g := range grants {
				if err := s.expireGrant(ctx, tx, g); err != nil {
					return err
				}
				res.Grants++
			}
		}

		// 独立到期的授权单：legacy 回填没有主合同，只按自身 expires_at 判定。
		var due []BookGrant
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("status = ? AND expires_at IS NOT NULL AND expires_at <= ?", GrantActive, now).
			Find(&due).Error; err != nil {
			return err
		}
		for _, g := range due {
			if err := s.expireGrant(ctx, tx, g); err != nil {
				return err
			}
			res.Grants++
		}
		return nil
	})
	if err != nil {
		return ExpiryResult{}, err
	}
	for _, n := range notices {
		s.push(ctx, n.userID, n.title, n.body)
	}
	return res, nil
}

// expireGrant 在事务内把单条授权单置为 expired 并刷新作品角标。
func (s *Service) expireGrant(ctx context.Context, tx *gorm.DB, g BookGrant) error {
	if err := TransitionGrant(g.Status, GrantExpired); err != nil {
		return err
	}
	if err := tx.Model(&BookGrant{}).Where("id = ?", g.ID).
		Update("status", GrantExpired).Error; err != nil {
		return err
	}
	return s.syncBookFlag(ctx, tx, g.BookID)
}

// SendExpiryReminders 发送到期前 30 / 7 / 1 天提醒，返回本次实际发出的条数。
//
// 幂等：每个节点在 contract_events 里落一条 expiry_reminder，note 是节点键
// （合同 "30d"，授权单 "grant:12:30d"），同一合同同一节点只发一次。
// 同一轮里已进入更近节点的合同只发最近那一条，不会一次补发三条。
func (s *Service) SendExpiryReminders(ctx context.Context) (int, error) {
	now := time.Now().UTC()
	horizon := now.AddDate(0, 0, reminderWindow)
	sent := 0

	var contracts []AuthorContract
	if err := s.db.WithContext(ctx).
		Where("status = ? AND expires_at IS NOT NULL AND expires_at > ? AND expires_at <= ?",
			ContractActive, now, horizon).
		Find(&contracts).Error; err != nil {
		return 0, err
	}
	for _, c := range contracts {
		bucket := bucketOf(*c.ExpiresAt, now)
		if bucket == 0 {
			continue
		}
		ok, err := s.remind(ctx, c.ID, fmt.Sprintf("%dd", bucket), c.AuthorID,
			"签约合同即将到期",
			fmt.Sprintf("你的签约合同将于 %s 到期（约 %d 天后），如需续约请尽早联系编辑。",
				c.ExpiresAt.Format("2006-01-02"), bucket))
		if err != nil {
			return sent, err
		}
		if ok {
			sent++
		}
	}

	type grantReminder struct {
		ID         int64
		ContractID int64
		AuthorID   int64
		BookTitle  string
		ExpiresAt  time.Time
	}
	var grants []grantReminder
	if err := s.db.WithContext(ctx).Raw(`
		SELECT g.id, g.contract_id, b.author_id, b.title AS book_title, g.expires_at
		FROM book_grants g
		JOIN novel_books b ON b.id = g.book_id
		WHERE g.status = ? AND g.contract_id IS NOT NULL
		  AND g.expires_at IS NOT NULL AND g.expires_at > ? AND g.expires_at <= ?`,
		GrantActive, now, horizon).Scan(&grants).Error; err != nil {
		return sent, err
	}
	for _, g := range grants {
		bucket := bucketOf(g.ExpiresAt, now)
		if bucket == 0 {
			continue
		}
		ok, err := s.remind(ctx, g.ContractID, fmt.Sprintf("grant:%d:%dd", g.ID, bucket), g.AuthorID,
			"作品授权即将到期",
			fmt.Sprintf("《%s》的签约授权将于 %s 到期（约 %d 天后），到期后作品将失去签约角标。",
				g.BookTitle, g.ExpiresAt.Format("2006-01-02"), bucket))
		if err != nil {
			return sent, err
		}
		if ok {
			sent++
		}
	}
	return sent, nil
}

// remind 在合同事件流里落一条已提醒记录；已提醒过则直接跳过。
func (s *Service) remind(ctx context.Context, contractID int64, key string, userID int64, title, body string) (bool, error) {
	db := s.db.WithContext(ctx)
	var exists bool
	if err := db.Raw(`
		SELECT EXISTS(
			SELECT 1 FROM contract_events WHERE contract_id = ? AND event = ? AND note = ?
		)`, contractID, EventExpiryReminder, key).Scan(&exists).Error; err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	if err := recordEvent(db, contractID, 0, ActorRoleSystem, EventExpiryReminder, key, nil); err != nil {
		return false, err
	}
	s.push(ctx, userID, title, body)
	return true, nil
}

// bucketOf 返回该到期日对应的提醒节点；超过 30 天返回 0（本轮不提醒）。
//
// 取最接近的节点而不是全部满足的节点：日报只跑一次时，5 天后到期的合同
// 只发「7 天」这一条，不会被 30 天节点重复轰炸。
func bucketOf(expiresAt, now time.Time) int {
	days := int(math.Ceil(expiresAt.Sub(now).Hours() / 24))
	for _, b := range reminderBuckets {
		if days <= b {
			return b
		}
	}
	return 0
}
