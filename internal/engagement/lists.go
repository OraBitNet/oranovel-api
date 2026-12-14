package engagement

import (
	"context"
	"strings"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// ListInput 是创建/更新公开书单的入参。
type ListInput struct {
	ContentType string `json:"content_type"`
	Title       string `json:"title"`
	Description string `json:"description"`
	CoverURL    string `json:"cover_url"`
	IsPublic    *bool  `json:"is_public"`
}

// CreateList 创建书单/片单。默认公开。
func (s *Service) CreateList(ctx context.Context, creatorID int64, in ListInput) (*UserCuratedList, error) {
	if creatorID <= 0 {
		return nil, httpx.Unauthorized("请先登录")
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, httpx.BadRequest("invalid_title", "书单标题不能为空")
	}
	if n := len([]rune(title)); n > 128 {
		title = string([]rune(title)[:128])
	}
	contentType := strings.TrimSpace(in.ContentType)
	if contentType == "" {
		contentType = "novel"
	}
	isPublic := true
	if in.IsPublic != nil {
		isPublic = *in.IsPublic
	}
	l := &UserCuratedList{
		CreatorID:   creatorID,
		ContentType: contentType,
		Title:       title,
		Description: in.Description,
		CoverURL:    in.CoverURL,
		IsPublic:    isPublic,
	}
	if err := s.lists.Create(ctx, l); err != nil {
		return nil, err
	}
	return l, nil
}

// UpdateList 更新书单。只有创建者本人可改。
func (s *Service) UpdateList(ctx context.Context, userID, listID int64, in ListInput) error {
	l, err := s.ownedList(ctx, userID, listID)
	if err != nil {
		return err
	}
	l.Title = in.Title
	l.Description = in.Description
	l.CoverURL = in.CoverURL
	if in.ContentType != "" {
		l.ContentType = in.ContentType
	}
	if in.IsPublic != nil {
		l.IsPublic = *in.IsPublic
	}
	return s.lists.Update(ctx, *l)
}

// DeleteList 删除书单（条目由 ON DELETE CASCADE 一并清理）。只有创建者本人可删。
func (s *Service) DeleteList(ctx context.Context, userID, listID int64) error {
	if _, err := s.ownedList(ctx, userID, listID); err != nil {
		return err
	}
	return s.lists.Delete(ctx, listID)
}

// MyLists 返回某用户创建的书单（含私密）。
func (s *Service) MyLists(ctx context.Context, creatorID int64, page, size int) ([]UserCuratedList, int64, error) {
	if creatorID <= 0 {
		return nil, 0, httpx.Unauthorized("请先登录")
	}
	return s.lists.List(ctx, creatorID, "", "latest", page, size)
}

// PublicLists 返回公开书单广场。
func (s *Service) PublicLists(ctx context.Context, contentType, sort string, page, size int) ([]UserCuratedList, int64, error) {
	return s.lists.List(ctx, 0, contentType, sort, page, size)
}

// PublicListsByCreator 返回某用户创建的公开书单（公开个人主页用）。
// 与 MyLists 的区别：强制 is_public = TRUE，私密书单不会泄漏。
func (s *Service) PublicListsByCreator(ctx context.Context, creatorID int64, page, size int) ([]UserCuratedList, int64, error) {
	if creatorID <= 0 {
		return nil, 0, httpx.BadRequest("invalid_creator", "用户无效")
	}
	return s.lists.ListPublicByCreator(ctx, creatorID, page, size)
}

// ListDetail 返回书单及其条目。私密书单只有创建者可见。
func (s *Service) ListDetail(ctx context.Context, viewerID, listID int64) (*UserCuratedList, []CuratedListItem, error) {
	l, err := s.lists.Get(ctx, listID)
	if err != nil {
		return nil, nil, err
	}
	if l == nil {
		return nil, nil, httpx.NotFound("书单不存在")
	}
	if !l.IsPublic && l.CreatorID != viewerID {
		return nil, nil, httpx.NotFound("书单不存在")
	}
	items, err := s.lists.Items(ctx, listID)
	if err != nil {
		return nil, nil, err
	}
	return l, items, nil
}

// AddListItem 向书单加入一本作品并写推荐语（重复添加则更新推荐语）。
func (s *Service) AddListItem(ctx context.Context, userID, listID int64, targetType string, targetID int64, comment string, sortOrder int) error {
	if _, err := s.ownedList(ctx, userID, listID); err != nil {
		return err
	}
	if err := validateTarget(targetType, targetID); err != nil {
		return err
	}
	if n := len([]rune(comment)); n > 256 {
		comment = string([]rune(comment)[:256])
	}
	return s.lists.AddItem(ctx, CuratedListItem{
		ListID:           listID,
		TargetType:       targetType,
		TargetID:         targetID,
		RecommendComment: strings.TrimSpace(comment),
		SortOrder:        sortOrder,
	})
}

// RemoveListItem 从书单移除一本作品。
func (s *Service) RemoveListItem(ctx context.Context, userID, listID int64, targetType string, targetID int64) error {
	if _, err := s.ownedList(ctx, userID, listID); err != nil {
		return err
	}
	return s.lists.RemoveItem(ctx, listID, targetType, targetID)
}

// LikeList 点赞书单。重复点赞幂等（返回 false 表示此前已点过）。
func (s *Service) LikeList(ctx context.Context, userID, listID int64) (bool, error) {
	if userID <= 0 {
		return false, httpx.Unauthorized("请先登录")
	}
	l, err := s.lists.Get(ctx, listID)
	if err != nil {
		return false, err
	}
	if l == nil {
		return false, httpx.NotFound("书单不存在")
	}
	return s.lists.Like(ctx, listID, userID)
}

// UnlikeList 取消点赞。未点过赞时幂等返回 false。
func (s *Service) UnlikeList(ctx context.Context, userID, listID int64) (bool, error) {
	if userID <= 0 {
		return false, httpx.Unauthorized("请先登录")
	}
	return s.lists.Unlike(ctx, listID, userID)
}

// ownedList 读取书单并校验归属。
func (s *Service) ownedList(ctx context.Context, userID, listID int64) (*UserCuratedList, error) {
	if userID <= 0 {
		return nil, httpx.Unauthorized("请先登录")
	}
	l, err := s.lists.Get(ctx, listID)
	if err != nil {
		return nil, err
	}
	if l == nil {
		return nil, httpx.NotFound("书单不存在")
	}
	if l.CreatorID != userID {
		return nil, httpx.Forbidden("permission_denied", "只能管理自己创建的书单")
	}
	return l, nil
}
