package forum

import (
	"context"
	"strconv"
	"strings"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/search"
)

// SetSearch 注入搜索索引器（装配阶段调用一次）。未配置 MeiliSearch 时安全降级。
func (s *Service) SetSearch(idx *search.Service) { s.search = idx }

// SearchAvailable 报告是否启用 MeiliSearch 搜索。
func (s *Service) SearchAvailable(ctx context.Context) bool {
	return s != nil && s.search != nil && s.search.Available(ctx)
}

// indexTopic 把主题写入搜索索引。失败只记日志（搜索是增强能力）。
func (s *Service) indexTopic(ctx context.Context, topicID int64) {
	if s == nil || s.search == nil || topicID <= 0 {
		return
	}
	if !s.search.Available(ctx) {
		return
	}
	t, err := s.topicByID(ctx, topicID)
	if err != nil {
		return
	}
	// 只索引已发布且未删除的主题；其它状态从索引移除。
	if t.Status != StatusPublished || t.DeletedAt != nil {
		s.unindexTopic(ctx, topicID)
		return
	}
	p, _ := s.PlateByID(ctx, t.PlateID)
	authorName := ""
	if names := lookupUserNames(ctx, s.db, map[int64]bool{t.UserID: true}); len(names) > 0 {
		authorName = names[t.UserID]
	}
	tags := s.topicTagNames(ctx, t.ID)
	doc := search.Document{
		"id":            strconv.FormatInt(t.ID, 10),
		"topic_id":      t.ID,
		"plate_id":      t.PlateID,
		"user_id":       t.UserID,
		"type":          t.Type,
		"status":        t.Status,
		"title":         t.Title,
		"excerpt":       t.Excerpt,
		"content":       search.PlainText(t.Content),
		"author_name":   authorName,
		"tags":          tags,
		"reply_count":   t.ReplyCount,
		"view_count":    t.ViewCount,
		"created_at_ts": t.CreatedAt.Unix(),
		"last_reply_ts": unixOrZero(t.LastReplyAt),
	}
	if p != nil {
		doc["plate_name"] = p.Name
	}
	if err := s.search.Upsert(ctx, search.IndexForumTopics, doc); err != nil {
		s.log.Warn("论坛主题索引失败", "topic", t.ID, "err", err)
	}
}

// unindexTopic 从搜索索引移除主题。
func (s *Service) unindexTopic(ctx context.Context, topicID int64) {
	if s == nil || s.search == nil || topicID <= 0 {
		return
	}
	if err := s.search.Delete(ctx, search.IndexForumTopics, strconv.FormatInt(topicID, 10)); err != nil {
		s.log.Warn("论坛主题索引删除失败", "topic", topicID, "err", err)
	}
}

// topicTagNames 返回主题的话题与标签。
func (s *Service) topicTagNames(ctx context.Context, topicID int64) []string {
	var names []string
	_ = s.db.WithContext(ctx).Raw(`
		SELECT t.name FROM forum_topic_tags tt JOIN forum_tags t ON t.id = tt.tag_id
		WHERE tt.topic_id = ?`, topicID).Scan(&names).Error
	return names
}

// SearchTopicsByIndex 通过 MeiliSearch 搜索主题，返回命中的 id 顺序。
//
// 未启用时返回 (nil, false, nil)，调用方回落 SQL 搜索。
func (s *Service) SearchTopicsByIndex(ctx context.Context, keyword string, page, size int) ([]int64, int64, bool, error) {
	if !s.SearchAvailable(ctx) {
		return nil, 0, false, nil
	}
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return nil, 0, false, nil
	}
	page, size = clampPage(page, size, 20)
	res, err := s.search.Query(ctx, search.IndexForumTopics, kw,
		"status = published", []string{"last_reply_ts:desc"}, (page-1)*size, size)
	if err != nil {
		s.log.Warn("MeiliSearch 查询失败，回落数据库", "err", err)
		return nil, 0, false, nil
	}
	return res.IDs, res.Total, true, nil
}

// RebuildIndex 全量重建论坛主题索引，返回写入条数。
func (s *Service) RebuildIndex(ctx context.Context) (int, error) {
	if s == nil || s.search == nil || !s.search.Available(ctx) {
		return 0, nil
	}
	if err := s.search.Clear(ctx, search.IndexForumTopics); err != nil {
		return 0, err
	}
	const batch = 200
	offset := 0
	total := 0
	for {
		var ids []int64
		if err := s.db.WithContext(ctx).Raw(`
			SELECT id FROM forum_topics WHERE status = 'published' AND deleted_at IS NULL
			ORDER BY id ASC LIMIT ? OFFSET ?`, batch, offset).Scan(&ids).Error; err != nil {
			return total, err
		}
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			s.indexTopic(ctx, id)
			total++
		}
		offset += len(ids)
	}
	return total, nil
}

func unixOrZero(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.Unix()
}
