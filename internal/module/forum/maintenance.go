package forum

import (
	"context"
	"time"

	"gorm.io/gorm"
)

// Cleanup 物理删除超过保留期的软删除主题与回复，返回删除行数。
//
// 主题删除时论坛楼层由外键级联删除；这里先删回复再删主题，
// 避免主题已被删除而回复残留。
func (s *Service) Cleanup(ctx context.Context, retain time.Duration) (int, error) {
	if s == nil || s.db == nil {
		return 0, errNilDB
	}
	if retain < time.Hour {
		retain = 30 * 24 * time.Hour
	}
	cutoff := time.Now().UTC().Add(-retain)
	deleted := 0
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 主题删除会级联论坛楼层与收藏/评分。
		res := tx.Exec("DELETE FROM forum_topics WHERE status = 'deleted' AND deleted_at IS NOT NULL AND deleted_at < ?", cutoff)
		if res.Error != nil {
			return res.Error
		}
		deleted += int(res.RowsAffected)

		// 独立回复（主题仍在）的清理。
		res2 := tx.Exec("DELETE FROM forum_replies WHERE status = 'deleted' AND deleted_at IS NOT NULL AND deleted_at < ?", cutoff)
		if res2.Error != nil {
			return res2.Error
		}
		deleted += int(res2.RowsAffected)
		return nil
	})
	return deleted, err
}

// ReconcileCounters 校正版块主题数与主题回复数，返回被修正的行数。
func (s *Service) ReconcileCounters(ctx context.Context) (int, error) {
	if s == nil || s.db == nil {
		return 0, errNilDB
	}
	fixed := 0
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`
			UPDATE forum_plates p
			SET topic_count = sub.n
			FROM (
				SELECT plate_id, COUNT(*) AS n FROM forum_topics
				WHERE status = 'published' AND deleted_at IS NULL GROUP BY plate_id
			) sub
			WHERE p.id = sub.plate_id AND p.topic_count <> sub.n`)
		if res.Error != nil {
			return res.Error
		}
		fixed += int(res.RowsAffected)

		// 没有主题的版块归零。
		res0 := tx.Exec(`
			UPDATE forum_plates p SET topic_count = 0
			WHERE p.topic_count <> 0
			  AND NOT EXISTS (SELECT 1 FROM forum_topics t WHERE t.plate_id = p.id AND t.status = 'published' AND t.deleted_at IS NULL)`)
		if res0.Error != nil {
			return res0.Error
		}
		fixed += int(res0.RowsAffected)

		res2 := tx.Exec(`
			UPDATE forum_topics t
			SET reply_count = sub.n
			FROM (
				SELECT topic_id, COUNT(*) AS n FROM forum_replies
				WHERE status = 'published' AND deleted_at IS NULL GROUP BY topic_id
			) sub
			WHERE t.id = sub.topic_id AND t.reply_count <> sub.n`)
		if res2.Error != nil {
			return res2.Error
		}
		fixed += int(res2.RowsAffected)

		res3 := tx.Exec(`
			UPDATE forum_topics t SET reply_count = 0
			WHERE t.reply_count <> 0
			  AND NOT EXISTS (SELECT 1 FROM forum_replies r WHERE r.topic_id = t.id AND r.status = 'published' AND r.deleted_at IS NULL)`)
		if res3.Error != nil {
			return res3.Error
		}
		fixed += int(res3.RowsAffected)
		return nil
	})
	return fixed, err
}
