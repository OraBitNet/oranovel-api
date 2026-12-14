package engagement

import (
	"context"
	"strings"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// AddBookmark 收藏一个作品。重复收藏幂等，保留原分组与红点状态。
func (s *Service) AddBookmark(ctx context.Context, userID int64, targetType string, targetID int64, folder string) error {
	if userID <= 0 {
		return httpx.Unauthorized("请先登录")
	}
	if err := validateTarget(targetType, targetID); err != nil {
		return err
	}
	err := s.bookmarks.Upsert(ctx, UserBookmark{
		UserID:     userID,
		TargetType: targetType,
		TargetID:   targetID,
		FolderName: normalizeFolder(folder),
	})
	if err == nil && s.actions != nil {
		_ = s.actions.PublishAction(ctx, "engagement.bookmark", map[string]any{
			"user_id": userID, "target_type": targetType, "target_id": targetID,
		})
	}
	return err
}

// RemoveBookmark 取消收藏。不存在的收藏视为成功（幂等）。
func (s *Service) RemoveBookmark(ctx context.Context, userID int64, targetType string, targetID int64) error {
	if userID <= 0 {
		return httpx.Unauthorized("请先登录")
	}
	if err := validateTarget(targetType, targetID); err != nil {
		return err
	}
	return s.bookmarks.Remove(ctx, userID, targetType, targetID)
}

// MoveBookmarkFolder 把收藏移动到指定分组。
func (s *Service) MoveBookmarkFolder(ctx context.Context, userID int64, targetType string, targetID int64, folder string) error {
	if userID <= 0 {
		return httpx.Unauthorized("请先登录")
	}
	if err := validateTarget(targetType, targetID); err != nil {
		return err
	}
	return s.bookmarks.MoveFolder(ctx, userID, targetType, targetID, normalizeFolder(folder))
}

// ListBookmarks 返回用户的全部收藏（有更新的排在前面）。
func (s *Service) ListBookmarks(ctx context.Context, userID int64) ([]UserBookmark, error) {
	if userID <= 0 {
		return nil, httpx.Unauthorized("请先登录")
	}
	return s.bookmarks.List(ctx, userID)
}

// IsBookmarked 判断是否已收藏（详情页按钮初始状态用）。
func (s *Service) IsBookmarked(ctx context.Context, userID int64, targetType string, targetID int64) (bool, error) {
	if userID <= 0 {
		return false, nil
	}
	b, err := s.bookmarks.Find(ctx, userID, targetType, targetID)
	if err != nil {
		return false, err
	}
	return b != nil, nil
}

// MarkRead 用户读到最新章时熄灭红点。
func (s *Service) MarkRead(ctx context.Context, userID int64, targetType string, targetID, lastReadSubID int64) error {
	if userID <= 0 {
		return httpx.Unauthorized("请先登录")
	}
	if err := validateTarget(targetType, targetID); err != nil {
		return err
	}
	return s.bookmarks.ResetUpdate(ctx, userID, targetType, targetID, lastReadSubID)
}

// NotifyEpisodePublished lights the update marker for every bookmark of a work.
func (s *Service) NotifyEpisodePublished(ctx context.Context, targetType string, targetID, _ int64) error {
	if s == nil || s.bookmarks == nil {
		return nil
	}
	if !ValidTargetType(targetType) || targetID <= 0 {
		return nil
	}
	_, err := s.bookmarks.MarkUpdate(ctx, targetType, targetID)
	return err
}

// onEpisodePublished 处理 content.episode_published：把该作品所有收藏者的红点点亮。
//
// 这是集合式单条 UPDATE（配合 00202 的部分索引），且章节发布是低频管理操作，
// 同步执行不违反「高频写必须走 Redis 缓冲」铁律——阅读心跳才走缓冲。
func (s *Service) onEpisodePublished(ctx context.Context, payload any) {
	if s.bookmarks == nil {
		return
	}
	ev, ok := payload.(contract.EpisodePublished)
	if !ok {
		// 兼容以 *contract.EpisodePublished 发布的调用方。
		if ptr, ok2 := payload.(*contract.EpisodePublished); ok2 && ptr != nil {
			ev = *ptr
		} else {
			return
		}
	}
	if ev.ContentType == "" || ev.SeriesID <= 0 {
		return
	}
	n, err := s.bookmarks.MarkUpdate(ctx, ev.ContentType, ev.SeriesID)
	if err != nil {
		s.log.Warn("点亮追更红点失败",
			"content_type", ev.ContentType, "series_id", ev.SeriesID, "err", err)
		return
	}
	if n > 0 {
		s.log.Info("追更红点已点亮",
			"content_type", ev.ContentType, "series_id", ev.SeriesID, "bookmarks", n)
	}
}

// validateTarget 校验目标类型与 id。
func validateTarget(targetType string, targetID int64) error {
	if !ValidTargetType(targetType) {
		return httpx.BadRequest("invalid_target_type", "不支持的收藏类型")
	}
	if targetID <= 0 {
		return httpx.BadRequest("invalid_target_id", "目标 id 无效")
	}
	return nil
}

// normalizeFolder 规范化收藏分组名：空值回落 default，长度截断到列宽 32。
func normalizeFolder(folder string) string {
	f := strings.TrimSpace(folder)
	if f == "" {
		return "default"
	}
	if len([]rune(f)) > 32 {
		return string([]rune(f)[:32])
	}
	return f
}
