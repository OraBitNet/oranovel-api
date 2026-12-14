package seed

import (
	"context"
	"fmt"

	"gorm.io/gorm"
)

// forumSummary 是论坛演示数据写入结果。
type forumSummary struct {
	Categories int
	Plates     int
	Topics     int
	Replies    int
}

// seedForum 写入 V3 演示数据：分区、版块、主题与回复。
//
// 幂等：分区按 slug、版块按 slug、主题按固定标题判重，已存在则跳过。
func seedForum(ctx context.Context, db *gorm.DB) (forumSummary, error) {
	sum := forumSummary{}
	authorID := firstAdminID(ctx, db)

	categories := []struct{ Slug, Name, Desc string }{
		{"general", "综合讨论", "聊聊产品、运营与技术。"},
		{"resource-share", "资源互助", "分享与求资源。"},
	}
	catIDs := map[string]int64{}
	for i, c := range categories {
		var id int64
		err := db.WithContext(ctx).Raw(
			"SELECT id FROM forum_categories WHERE slug = ?", c.Slug).Scan(&id).Error
		if err != nil {
			return sum, err
		}
		if id == 0 {
			if err := db.WithContext(ctx).Exec(`
				INSERT INTO forum_categories (name, slug, description, sort, status)
				VALUES (?, ?, ?, ?, 'published')`, c.Name, c.Slug, c.Desc, i*10).Error; err != nil {
				return sum, fmt.Errorf("创建演示分区 %s 失败: %w", c.Slug, err)
			}
			sum.Categories++
			_ = db.WithContext(ctx).Raw("SELECT id FROM forum_categories WHERE slug = ?", c.Slug).Scan(&id).Error
		}
		catIDs[c.Slug] = id
	}

	plates := []struct {
		Slug, Name, Desc, Category string
		Featured                   bool
	}{
		{"announcements", "站点公告", "产品更新与重要通知。", "general", true},
		{"feedback", "意见反馈", "功能建议与问题反馈。", "general", false},
		{"resource-requests", "资源求购", "求资源、求教程。", "resource-share", false},
	}
	plateIDs := map[string]int64{}
	for i, p := range plates {
		var id int64
		_ = db.WithContext(ctx).Raw("SELECT id FROM forum_plates WHERE slug = ?", p.Slug).Scan(&id).Error
		if id == 0 {
			err := db.WithContext(ctx).Exec(`
				INSERT INTO forum_plates
					(category_id, owner_id, name, slug, description, sort, status,
					 view_policy, post_policy, follow_mode, allow_guest_read, is_featured)
				VALUES (?, ?, ?, ?, ?, ?, 'published', 'all', 'login', 'free', true, ?)`,
				catIDs[p.Category], authorID, p.Name, p.Slug, p.Desc, i*10, p.Featured).Error
			if err != nil {
				return sum, fmt.Errorf("创建演示版块 %s 失败: %w", p.Slug, err)
			}
			sum.Plates++
			_ = db.WithContext(ctx).Raw("SELECT id FROM forum_plates WHERE slug = ?", p.Slug).Scan(&id).Error
			if authorID > 0 {
				_ = db.WithContext(ctx).Exec(
					"INSERT INTO forum_plate_moderators (plate_id, user_id, granted_by) VALUES (?, ?, ?) ON CONFLICT DO NOTHING",
					id, authorID, authorID).Error
			}
		}
		plateIDs[p.Slug] = id
	}

	topics := []struct {
		Plate, Title, Content string
		Pinned, Essence       bool
	}{
		{"announcements", "欢迎来到社区", "<p>这里是演示数据：发帖、回复、评分、收藏、投票与付费可见都可以体验。</p>", true, true},
		{"announcements", "V3 论坛上线说明", "<p>本次更新包含版块、楼层回复、版主体系、积分等级与勋章。</p>", false, false},
		{"feedback", "你希望增加什么功能？", "<p>欢迎在下方回复，我们会定期整理。</p>", false, false},
		{"resource-requests", "求一套 UI 设计资源", "<p>想找一套后台管理系统的 UI 组件，谢谢！</p>", false, false},
	}
	topicIDs := map[string]int64{}
	for _, t := range topics {
		var id int64
		_ = db.WithContext(ctx).Raw(
			"SELECT id FROM forum_topics WHERE title = ? AND deleted_at IS NULL", t.Title).Scan(&id).Error
		if id != 0 {
			topicIDs[t.Title] = id
			continue
		}
		plateID := plateIDs[t.Plate]
		err := db.WithContext(ctx).Exec(`
			INSERT INTO forum_topics
				(plate_id, user_id, type, title, excerpt, content, status,
				 is_pinned, is_essence, view_policy, created_at, updated_at)
			VALUES (?, ?, 'normal', ?, ?, ?, 'published', ?, ?, 'inherit', now(), now())`,
			plateID, authorID, t.Title, t.Title, t.Content, t.Pinned, t.Essence).Error
		if err != nil {
			return sum, fmt.Errorf("创建演示主题 %s 失败: %w", t.Title, err)
		}
		sum.Topics++
		_ = db.WithContext(ctx).Raw(
			"SELECT id FROM forum_topics WHERE title = ? AND deleted_at IS NULL", t.Title).Scan(&id).Error
		topicIDs[t.Title] = id
		_ = db.WithContext(ctx).Exec(
			"UPDATE forum_plates SET topic_count = topic_count + 1, last_topic_id = ?, last_topic_at = now() WHERE id = ?",
			id, plateID).Error
	}

	// 给「欢迎来到社区」补两条回复。
	welcomeID := topicIDs["欢迎来到社区"]
	if welcomeID > 0 {
		for i, body := range []string{"<p>支持一下！</p>", "<p>界面很清爽。</p>"} {
			var n int64
			_ = db.WithContext(ctx).Raw(
				"SELECT COUNT(*) FROM forum_replies WHERE topic_id = ?", welcomeID).Scan(&n).Error
			if int(n) > i {
				continue
			}
			var maxFloor int
			_ = db.WithContext(ctx).Raw(
				"SELECT COALESCE(MAX(floor_no),0) FROM forum_replies WHERE topic_id = ?", welcomeID).Scan(&maxFloor).Error
			if err := db.WithContext(ctx).Exec(`
				INSERT INTO forum_replies (topic_id, user_id, floor_no, content, status)
				VALUES (?, ?, ?, ?, 'published')`, welcomeID, authorID, maxFloor+1, body).Error; err != nil {
				return sum, fmt.Errorf("创建演示回复失败: %w", err)
			}
			sum.Replies++
		}
		if sum.Replies > 0 {
			_ = db.WithContext(ctx).Exec(
				"UPDATE forum_topics SET reply_count = reply_count + ?, last_reply_at = now(), last_reply_user_id = ? WHERE id = ?",
				sum.Replies, authorID, welcomeID).Error
		}
	}
	return sum, nil
}
