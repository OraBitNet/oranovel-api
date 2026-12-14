package forum

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/htmlx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// ReplyInput 回复参数。
type ReplyInput struct {
	Content      string `json:"content"`
	ParentID     int64  `json:"parent_id"`
	QuoteReplyID int64  `json:"quote_reply_id"`
}

// CreateReply 发布回复，楼层号由数据库在事务内分配。
func (s *Service) CreateReply(ctx context.Context, topicID, userID int64, in ReplyInput, v Viewer) (*Reply, error) {
	if s == nil || s.db == nil {
		return nil, errNilDB
	}
	st := s.Settings(ctx)
	if !st.Enabled {
		return nil, errNotEnabled()
	}
	t, err := s.topicByID(ctx, topicID)
	if err != nil {
		return nil, err
	}
	p, err := s.PlateByID(ctx, t.PlateID)
	if err != nil {
		return nil, err
	}
	if d := s.CanReply(ctx, t, p, v); !d.Allowed {
		return nil, decisionError(d)
	}
	body := strings.TrimSpace(in.Content)
	n := len([]rune(body))
	if n < st.ReplyMin || n > st.ReplyMax {
		return nil, httpx.BadRequest("invalid_reply", fmt.Sprintf("回复长度需在 %d-%d 字之间", st.ReplyMin, st.ReplyMax))
	}

	status := StatusPublished
	if st.ReplyReview && !v.IsAdmin && !v.IsModerator {
		status = StatusPending
	}
	now := time.Now().UTC()
	r := &Reply{
		TopicID: t.ID, UserID: userID, ParentID: in.ParentID,
		QuoteReplyID: in.QuoteReplyID, Content: htmlx.SanitizeHTML(body),
		Status: status, CreatedAt: now, UpdatedAt: now,
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 行锁主题：并发回复时楼层号串行分配，保证唯一且连续。
		if err := tx.Exec("SELECT id FROM forum_topics WHERE id = ? FOR UPDATE", t.ID).Error; err != nil {
			return err
		}
		var maxFloor int
		if err := tx.Raw("SELECT COALESCE(MAX(floor_no),0) FROM forum_replies WHERE topic_id = ?", t.ID).
			Scan(&maxFloor).Error; err != nil {
			return err
		}
		r.FloorNo = maxFloor + 1
		if err := tx.Create(r).Error; err != nil {
			return err
		}
		if status == StatusPublished {
			return tx.Exec(`UPDATE forum_topics SET reply_count = reply_count + 1,
				last_reply_at = ?, last_reply_user_id = ? WHERE id = ?`, now, userID, t.ID).Error
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.afterReplyCreated(ctx, t, r, st)
	return r, nil
}

// afterReplyCreated 执行回复后的副作用：奖励、订阅提醒、@提及、事件。
func (s *Service) afterReplyCreated(ctx context.Context, t *Topic, r *Reply, st Settings) {
	if s.events != nil {
		s.events.Publish(ctx, event.TopicForumReplyCreated, r)
	}
	// 回复计数与最后回复时间会影响搜索排序，重新索引。
	s.indexTopic(ctx, r.TopicID)
	if st.RewardEnabled && r.Status == StatusPublished && s.levels != nil {
		if _, err := s.levels.Award(ctx, levelAwardInput(r.UserID, "forum_reply", r.ID,
			"forum-reply:"+itoa64(r.ID), st.ReplyExp, st.ReplyPoints)); err != nil {
			s.log.Warn("回复奖励失败", "reply", r.ID, "err", err)
		}
		s.maybeCheckBadges(ctx, r.UserID)
	}
	if s.notify == nil || r.Status != StatusPublished {
		return
	}
	exclude := map[int64]bool{r.UserID: true}
	title := "主题有新回复"
	body := "「" + t.Title + "」有新的回复"
	url := topicURL(t) + "#floor-" + itoa64(int64(r.FloorNo))

	// 楼主。
	if t.UserID > 0 && !exclude[t.UserID] {
		exclude[t.UserID] = true
		_ = s.notify.Send(ctx, notifySendInput(t.UserID, "forum_reply", title, body, url))
	}
	// 被回复人。
	if r.ParentID > 0 {
		var parent Reply
		if err := s.db.WithContext(ctx).Select("user_id").Take(&parent, r.ParentID).Error; err == nil {
			if parent.UserID > 0 && !exclude[parent.UserID] {
				exclude[parent.UserID] = true
				_ = s.notify.Send(ctx, notifySendInput(parent.UserID, "forum_reply", "你的回复被回复了", body, url))
			}
		}
	}
	// 主题订阅者。
	var subs []int64
	_ = s.db.WithContext(ctx).Raw("SELECT user_id FROM forum_topic_subscriptions WHERE topic_id = ?", t.ID).
		Scan(&subs).Error
	for _, uid := range subs {
		if exclude[uid] {
			continue
		}
		exclude[uid] = true
		_ = s.notify.Send(ctx, notifySendInput(uid, "forum_reply", title, body, url))
	}
	// @提及。
	_ = s.notify.NotifyMentions(ctx, r.Content, exclude, notifySendInput(0, "", "有人提到了你", body, url))
}

// ListReplies 分页返回主题回复（置顶首楼、仅 published；本人与版主可见 pending）。
func (s *Service) ListReplies(ctx context.Context, t *Topic, page, size int, v Viewer) ([]Reply, int64, error) {
	q := s.db.WithContext(ctx).Model(&Reply{}).Where("topic_id = ? AND deleted_at IS NULL", t.ID)
	if v.IsAdmin || v.IsModerator {
		q = q.Where("status IN ('published','pending','hidden')")
	} else if v.UserID > 0 {
		q = q.Where("(status = 'published' OR user_id = ?)", v.UserID)
	} else {
		q = q.Where("status = 'published'")
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var items []Reply
	if err := q.Order("floor_no ASC").Offset((page - 1) * size).Limit(size).Find(&items).Error; err != nil {
		return nil, 0, err
	}
	if len(items) == 0 {
		return items, total, nil
	}
	// 批量补充作者名、引用与点赞状态。
	userIDs := map[int64]bool{}
	quoteIDs := make([]int64, 0, len(items))
	for _, r := range items {
		userIDs[r.UserID] = true
		if r.QuoteReplyID > 0 {
			quoteIDs = append(quoteIDs, r.QuoteReplyID)
		}
	}
	names := lookupUserNames(ctx, s.db, userIDs)
	quoteMap := map[int64]Reply{}
	if len(quoteIDs) > 0 {
		var quotes []Reply
		_ = s.db.WithContext(ctx).Where("id IN ?", quoteIDs).Find(&quotes).Error
		for _, qr := range quotes {
			quoteMap[qr.ID] = qr
			userIDs[qr.UserID] = true
		}
		// 引用作者名需要重新查一次。
		names = lookupUserNames(ctx, s.db, userIDs)
	}
	liked := map[int64]bool{}
	if v.UserID > 0 {
		ids := make([]int64, 0, len(items))
		for _, r := range items {
			ids = append(ids, r.ID)
		}
		var rows []struct{ ReplyID int64 }
		_ = s.db.WithContext(ctx).Raw("SELECT reply_id FROM forum_reply_likes WHERE user_id = ? AND reply_id IN ?",
			v.UserID, ids).Scan(&rows).Error
		for _, row := range rows {
			liked[row.ReplyID] = true
		}
	}
	for i := range items {
		items[i].AuthorName = names[items[i].UserID]
		items[i].IsLiked = liked[items[i].ID]
		items[i].IsAdopted = t.AdoptedReplyID == items[i].ID
		if qr, ok := quoteMap[items[i].QuoteReplyID]; ok && items[i].QuoteReplyID > 0 {
			items[i].QuoteAuthor = names[qr.UserID]
			items[i].QuoteBody = excerptOf(qr.Content)
		}
	}
	return items, total, nil
}

// SetReplyStatus 审核/隐藏/删除回复。
func (s *Service) SetReplyStatus(ctx context.Context, id int64, status string) error {
	switch status {
	case StatusPending, StatusPublished, StatusHidden, StatusDeleted:
	default:
		return httpx.BadRequest("invalid_status", "状态无效")
	}
	now := time.Now().UTC()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var r Reply
		if err := tx.Take(&r, id).Error; err != nil {
			return httpx.NotFound("回复不存在")
		}
		updates := map[string]any{"status": status, "updated_at": now}
		if status == StatusDeleted {
			updates["deleted_at"] = now
		} else if r.Status == StatusDeleted {
			updates["deleted_at"] = nil
		}
		if err := tx.Model(&Reply{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			return err
		}
		// 计数只在 published 与其它状态之间迁转时调整。
		wasPublished := r.Status == StatusPublished
		isPublished := status == StatusPublished
		switch {
		case !wasPublished && isPublished:
			return tx.Exec("UPDATE forum_topics SET reply_count = reply_count + 1 WHERE id = ?", r.TopicID).Error
		case wasPublished && !isPublished:
			return tx.Exec("UPDATE forum_topics SET reply_count = GREATEST(reply_count - 1, 0) WHERE id = ?", r.TopicID).Error
		}
		return nil
	})
}

// SetReplyHot 标记热门回复。
func (s *Service) SetReplyHot(ctx context.Context, id int64, hot bool) error {
	return s.db.WithContext(ctx).Model(&Reply{}).Where("id = ?", id).Update("is_hot", hot).Error
}

// DeleteReply 软删除回复（作者或版主）。
func (s *Service) DeleteReply(ctx context.Context, id int64) error {
	return s.SetReplyStatus(ctx, id, StatusDeleted)
}

// LikeReply 点赞/取消点赞（幂等切换）。
func (s *Service) LikeReply(ctx context.Context, replyID, userID int64) (liked bool, count int64, err error) {
	if userID <= 0 {
		return false, 0, httpx.Unauthorized("请先登录")
	}
	if !s.Settings(ctx).ReplyLikeEnabled {
		return false, 0, httpx.Forbidden("like_disabled", "回复点赞已关闭")
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var r Reply
		if err := tx.Take(&r, replyID).Error; err != nil {
			return httpx.NotFound("回复不存在")
		}
		var exists int64
		_ = tx.Raw("SELECT COUNT(*) FROM forum_reply_likes WHERE reply_id = ? AND user_id = ?",
			replyID, userID).Scan(&exists).Error
		if exists > 0 {
			if err := tx.Exec("DELETE FROM forum_reply_likes WHERE reply_id = ? AND user_id = ?",
				replyID, userID).Error; err != nil {
				return err
			}
			if err := tx.Exec("UPDATE forum_replies SET like_count = GREATEST(like_count - 1, 0) WHERE id = ?",
				replyID).Error; err != nil {
				return err
			}
			liked = false
		} else {
			if err := tx.Exec("INSERT INTO forum_reply_likes (reply_id, user_id) VALUES (?, ?) ON CONFLICT DO NOTHING",
				replyID, userID).Error; err != nil {
				return err
			}
			if err := tx.Exec("UPDATE forum_replies SET like_count = like_count + 1 WHERE id = ?",
				replyID).Error; err != nil {
				return err
			}
			liked = true
		}
		return tx.Raw("SELECT like_count FROM forum_replies WHERE id = ?", replyID).Scan(&count).Error
	})
	if err == nil && liked && s.events != nil {
		s.events.Publish(ctx, event.TopicForumReplyLiked, map[string]any{"reply_id": replyID, "user_id": userID})
	}
	return liked, count, err
}

// AdoptReply 采纳最佳答案（问答主题，楼主或版主）。
func (s *Service) AdoptReply(ctx context.Context, topicID, replyID, userID int64, v Viewer) error {
	t, err := s.topicByID(ctx, topicID)
	if err != nil {
		return err
	}
	if t.Type != TypeQuestion {
		return httpx.BadRequest("not_question", "只有问答主题可以采纳答案")
	}
	if !s.CanAdopt(t, v) {
		return httpx.Forbidden("forbidden", "只有楼主或版主可以采纳答案")
	}
	var r Reply
	if err := s.db.WithContext(ctx).Take(&r, replyID).Error; err != nil || r.TopicID != t.ID {
		return httpx.NotFound("回复不存在")
	}
	if r.Status != StatusPublished {
		return httpx.BadRequest("invalid_reply", "只能采纳已发布的回复")
	}
	if err := s.db.WithContext(ctx).Model(&Topic{}).Where("id = ?", t.ID).
		Update("adopted_reply_id", r.ID).Error; err != nil {
		return err
	}
	if s.events != nil {
		s.events.Publish(ctx, event.TopicForumReplyAdopted, map[string]any{"topic_id": t.ID, "reply_id": r.ID})
	}
	st := s.Settings(ctx)
	if st.RewardEnabled && st.AdoptBonus > 0 && s.levels != nil && r.UserID > 0 {
		if _, err := s.levels.Award(ctx, levelAwardInput(r.UserID, "forum_adopt", r.ID,
			"forum-adopt:"+itoa64(t.ID)+":"+itoa64(r.ID), 0, st.AdoptBonus)); err != nil {
			s.log.Warn("采纳奖励失败", "reply", r.ID, "err", err)
		}
	}
	if s.notify != nil && r.UserID != userID {
		_ = s.notify.Send(ctx, notifySendInput(r.UserID, "forum_moderation", "你的回答被采纳",
			"在「"+t.Title+"」中你的回答被采纳为最佳答案", topicURL(t)))
	}
	return nil
}

// SubscribeTopic 订阅/取消订阅主题（幂等切换）。
func (s *Service) SubscribeTopic(ctx context.Context, topicID, userID int64) (bool, error) {
	if userID <= 0 {
		return false, httpx.Unauthorized("请先登录")
	}
	var exists int64
	_ = s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM forum_topic_subscriptions WHERE topic_id = ? AND user_id = ?",
		topicID, userID).Scan(&exists).Error
	if exists > 0 {
		return false, s.db.WithContext(ctx).Exec(
			"DELETE FROM forum_topic_subscriptions WHERE topic_id = ? AND user_id = ?", topicID, userID).Error
	}
	return true, s.db.WithContext(ctx).Exec(
		"INSERT INTO forum_topic_subscriptions (topic_id, user_id) VALUES (?, ?) ON CONFLICT DO NOTHING",
		topicID, userID).Error
}

// decisionError 把拒绝原因转换为 HTTP 错误。
func decisionError(d Decision) error {
	switch {
	case d.NeedLogin:
		return httpx.Unauthorized(chooseReason(d.Reason, "请先登录"))
	case d.NeedVIP:
		return httpx.Forbidden("need_vip", chooseReason(d.Reason, "需要会员权限"))
	case d.NeedLevel:
		return httpx.Forbidden("need_level", chooseReason(d.Reason, "等级不足"))
	case d.NeedSubscription:
		return httpx.Forbidden("need_subscription", chooseReason(d.Reason, "需要订阅"))
	case d.NeedFollow:
		return httpx.Forbidden("need_follow", chooseReason(d.Reason, "需要关注版块"))
	case d.NeedPurchase:
		return httpx.Forbidden("need_purchase", chooseReason(d.Reason, "需要购买后查看"))
	}
	return httpx.Forbidden("forbidden", chooseReason(d.Reason, "无权访问"))
}

func chooseReason(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}
