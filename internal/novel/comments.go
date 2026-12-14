package novel

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 行内段评：按 para_hash 锚定到具体段落。
//
// 读路径的两个关键约束：
//  1. 影子评论（shadow_hidden）只对发评人自己可见，且过滤必须在 SQL 里做，
//     不能查出来再在模板里隐藏——否则原始 JSON/HTML 里仍能看到别人看不到的内容；
//  2. 气泡计数读 novel_paragraph_stats 而不是每条评论 COUNT(*)：阅读器一次要渲染
//     上百段，逐段聚合会把一章变成上百次查询。

// 段评列表的默认与最大条数。
const (
	paraCommentDefaultLimit = 30
	paraCommentMaxLimit     = 100
)

// CommentView 是段评对外展示的投影（含作者赞过标记与点赞状态）。
type CommentView struct {
	ID int64 `json:"id"`
	// ParentID 非零时这条是对另一条段评的回复。
	ParentID      int64     `json:"parent_id"`
	ChapterID     int64     `json:"chapter_id"`
	ParaHash      string    `json:"para_hash"`
	ParaSnippet   string    `json:"para_snippet"`
	UserID        int64     `json:"user_id"`
	AuthorName    string    `json:"author_name"`
	Content       string    `json:"content"`
	ImageURL      string    `json:"image_url"`
	LikeCount     int       `json:"like_count"`
	ReplyCount    int       `json:"reply_count"`
	IsAuthorLiked bool      `json:"is_author_liked"`
	Liked         bool      `json:"liked"`
	Mine          bool      `json:"mine"`
	CreatedAt     time.Time `json:"created_at"`
}

// CommentQuery 是段评列表的查询条件。
type CommentQuery struct {
	ChapterID int64
	ParaHash  string
	ViewerID  int64
	Limit     int
}

// ChapterParaStats 返回章节内「有评论的段落」计数（para_hash -> count）。
//
// 空 para_hash（整章章评）不进入气泡：它不是锚定到某一段的评论。
func (s *Service) ChapterParaStats(ctx context.Context, chapterID int64) map[string]int {
	out := map[string]int{}
	if chapterID <= 0 {
		return out
	}
	var rows []ParagraphStat
	if err := s.db.WithContext(ctx).Raw(
		`SELECT chapter_id, para_hash, comment_count FROM novel_paragraph_stats
		 WHERE chapter_id = ? AND comment_count > 0 AND para_hash <> ''`,
		chapterID).Scan(&rows).Error; err != nil {
		// 气泡是增强信息：查询失败时退化为「没有气泡」，不影响阅读。
		s.log.Warn("读取段评统计失败", "chapter_id", chapterID, "err", err)
		return out
	}
	for _, r := range rows {
		out[r.ParaHash] = r.CommentCount
	}
	return out
}

// ListParagraphComments 返回某段（或整章）的段评列表。
//
// paraHash 为空表示整章章评；此时只返回 para_hash 为空的评论。
func (s *Service) ListParagraphComments(ctx context.Context, q CommentQuery) ([]CommentView, error) {
	if q.ChapterID <= 0 {
		return nil, httpx.BadRequest("invalid_chapter", "章节无效")
	}
	limit := q.Limit
	if limit <= 0 {
		limit = paraCommentDefaultLimit
	}
	if limit > paraCommentMaxLimit {
		limit = paraCommentMaxLimit
	}
	paraHash := strings.TrimSpace(q.ParaHash)

	// 可见性过滤在 SQL 层完成：public 对所有人可见，shadow_hidden 仅本人。
	var rows []ParagraphComment
	err := s.db.WithContext(ctx).Raw(`
		SELECT id, book_id, chapter_id, para_hash, para_snippet, user_id, parent_id,
		       content, image_url, visibility_mode, like_count, reply_count,
		       is_author_liked, is_pinned, created_at
		FROM novel_paragraph_comments
		WHERE chapter_id = ? AND para_hash = ?
		  AND (visibility_mode = ? OR (visibility_mode = ? AND user_id = ?))
		ORDER BY parent_id ASC, is_pinned DESC, id ASC
		LIMIT ?`,
		q.ChapterID, paraHash, CommentPublic, CommentShadowHidden, q.ViewerID, limit).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return []CommentView{}, nil
	}

	names := s.lookupUserNames(ctx, rows)
	liked := s.likedCommentIDs(ctx, q.ViewerID, rows)

	out := make([]CommentView, 0, len(rows))
	for _, r := range rows {
		out = append(out, CommentView{
			ID: r.ID, ParentID: r.ParentID,
			ChapterID: r.ChapterID, ParaHash: r.ParaHash, ParaSnippet: r.ParaSnippet,
			UserID: r.UserID, AuthorName: names[r.UserID], Content: r.Content, ImageURL: r.ImageURL,
			LikeCount: r.LikeCount, ReplyCount: r.ReplyCount, IsAuthorLiked: r.IsAuthorLiked,
			Liked: liked[r.ID], Mine: q.ViewerID > 0 && r.UserID == q.ViewerID,
			CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

// CommentInput 是发表段评的入参。
//
// ParaSnippet 刻意不存在：原句快照由服务端从 paragraphs_json 反查生成，
// 客户端传什么都不可信。
type CommentInput struct {
	BookID    int64
	ChapterID int64
	ParaHash  string
	UserID    int64
	// ParentID 指向被回复的段评；0 表示顶层评论。必须是同一章、同一段的评论。
	ParentID int64
	Content  string
	ImageURL string
	// Visibility 是审核漏斗给出的可见性（public / shadow_hidden）。
	// 空值等价于 public：阶段 6 之前的全部调用点与测试都走这条默认路径。
	Visibility string
}

// PostParagraphComment 发表一条段评。
//
// 流程：校验章节归属与发布状态 → 服务端反查原句 → 事务内插评论 + 重算段落计数。
// 计数重算而不是 +1：影子评论转公开、审核屏蔽等流转都不会让计数漂移。
func (s *Service) PostParagraphComment(ctx context.Context, in CommentInput) (*CommentView, error) {
	if in.UserID <= 0 {
		return nil, httpx.Unauthorized("请先登录后再发表评论")
	}
	content := normalizeCommentContent(in.Content)
	if content == "" && strings.TrimSpace(in.ImageURL) == "" {
		return nil, httpx.BadRequest("empty_comment", "评论内容不能为空")
	}
	if !ValidCommentImageURL(in.ImageURL) {
		return nil, httpx.BadRequest("invalid_image_url", "图片地址只支持 http/https")
	}
	paraHash, ok := NormalizeParaHash(in.ParaHash)
	if !ok {
		return nil, httpx.BadRequest("invalid_para_hash", "段落锚点无效")
	}

	var ch NovelChapter
	if err := s.db.WithContext(ctx).Raw(
		`SELECT id, book_id, status, paragraphs_json FROM novel_chapters WHERE id = ?`, in.ChapterID).
		Scan(&ch).Error; err != nil {
		return nil, err
	}
	if ch.ID == 0 || ch.Status != ChapterPublished {
		return nil, httpx.NotFound("章节不存在")
	}
	if in.BookID > 0 && ch.BookID != in.BookID {
		return nil, httpx.NotFound("章节不存在")
	}
	text, ok := ParagraphTextByHash(ch.Paragraphs(), paraHash)
	if !ok {
		return nil, httpx.BadRequest("unknown_paragraph", "该段落不存在或已被作者修改")
	}

	// 可见性由审核漏斗决定；只有 public / shadow_hidden 是合法入参。
	// 其它值（含 blocked）一律退回 public——blocked 是审核驳回后的状态，
	// 不能由发评路径直接写入。
	visibility := in.Visibility
	switch visibility {
	case CommentShadowHidden:
	case CommentPublic, "":
		visibility = CommentPublic
	default:
		visibility = CommentPublic
	}

	// 回复必须挂在同一章、同一段的父评论上：跨段挂载会让「某一段的讨论」
	// 出现在另一段的气泡里，读者点开看不到上下文。
	parentID := in.ParentID
	if parentID > 0 {
		var parent ParagraphComment
		if err := s.db.WithContext(ctx).Raw(
			`SELECT id, chapter_id, para_hash, visibility_mode FROM novel_paragraph_comments WHERE id = ?`,
			parentID).Scan(&parent).Error; err != nil {
			return nil, err
		}
		if parent.ID == 0 || parent.ChapterID != ch.ID || parent.ParaHash != paraHash ||
			parent.Visibility == CommentBlocked {
			return nil, httpx.BadRequest("invalid_parent", "回复的评论不存在")
		}
	}

	comment := ParagraphComment{
		BookID: ch.BookID, ChapterID: ch.ID, ParaHash: paraHash,
		ParentID:    parentID,
		ParaSnippet: TruncateParaSnippet(text), UserID: in.UserID,
		Content: content, ImageURL: strings.TrimSpace(in.ImageURL),
		Visibility: visibility, CreatedAt: time.Now().UTC(),
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// RETURNING id：不能用「按 created_at 回查最新一行」定位新评论——
		// 同一毫秒内的两条评论会互相覆盖，拿到的可能是别人的 id。
		if err := tx.Raw(`
			INSERT INTO novel_paragraph_comments
				(book_id, chapter_id, para_hash, para_snippet, user_id, parent_id,
				 content, image_url, visibility_mode, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			RETURNING id`,
			comment.BookID, comment.ChapterID, comment.ParaHash, comment.ParaSnippet,
			comment.UserID, comment.ParentID, comment.Content, comment.ImageURL, comment.Visibility,
			comment.CreatedAt).Scan(&comment.ID).Error; err != nil {
			return err
		}
		// 父评论的 reply_count 是列表折叠时的角标；只在回复落库后 +1。
		if comment.ParentID > 0 {
			if err := tx.Exec(`UPDATE novel_paragraph_comments
				SET reply_count = reply_count + 1 WHERE id = ?`, comment.ParentID).Error; err != nil {
				return err
			}
		}
		return recalcParaStatTx(tx, comment.ChapterID, comment.ParaHash)
	})
	if err != nil {
		return nil, err
	}

	names := s.lookupUserNames(ctx, []ParagraphComment{comment})
	return &CommentView{
		ID: comment.ID, ParentID: comment.ParentID, ChapterID: comment.ChapterID, ParaHash: comment.ParaHash,
		ParaSnippet: comment.ParaSnippet, UserID: comment.UserID, AuthorName: names[comment.UserID],
		Content: comment.Content, ImageURL: comment.ImageURL, Mine: true,
		CreatedAt: comment.CreatedAt,
	}, nil
}

// recalcParaStatTx 按 public 评论数重算某段的计数（含 0 时删除行）。
func recalcParaStatTx(tx *gorm.DB, chapterID int64, paraHash string) error {
	var n int
	if err := tx.Raw(`SELECT COUNT(*) FROM novel_paragraph_comments
		WHERE chapter_id = ? AND para_hash = ? AND visibility_mode = ?`,
		chapterID, paraHash, CommentPublic).Scan(&n).Error; err != nil {
		return err
	}
	if n == 0 {
		return tx.Exec(`DELETE FROM novel_paragraph_stats WHERE chapter_id = ? AND para_hash = ?`,
			chapterID, paraHash).Error
	}
	return tx.Exec(`
		INSERT INTO novel_paragraph_stats (chapter_id, para_hash, comment_count)
		VALUES (?, ?, ?)
		ON CONFLICT (chapter_id, para_hash) DO UPDATE SET comment_count = EXCLUDED.comment_count`,
		chapterID, paraHash, n).Error
}

// ToggleCommentLike 切换点赞状态并返回 (新的点赞数, 是否已赞)。
//
// 关系表是幂等的权威来源：只有真正插入了一行才加计数，重复点赞不会把数刷高。
func (s *Service) ToggleCommentLike(ctx context.Context, userID, commentID int64) (int, bool, error) {
	if userID <= 0 {
		return 0, false, httpx.Unauthorized("请先登录后再点赞")
	}
	if commentID <= 0 {
		return 0, false, httpx.BadRequest("invalid_comment", "评论无效")
	}
	var count int
	var liked bool
	var bookID int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(`SELECT book_id FROM novel_paragraph_comments WHERE id = ?`, commentID).Scan(&bookID).Error; err != nil {
			return err
		}
		var exists int64
		if err := tx.Raw(`SELECT COUNT(*) FROM novel_paragraph_comment_likes
			WHERE comment_id = ? AND user_id = ?`, commentID, userID).Scan(&exists).Error; err != nil {
			return err
		}
		if exists > 0 {
			if err := tx.Exec(`DELETE FROM novel_paragraph_comment_likes
				WHERE comment_id = ? AND user_id = ?`, commentID, userID).Error; err != nil {
				return err
			}
			if err := tx.Exec(`UPDATE novel_paragraph_comments
				SET like_count = GREATEST(like_count - 1, 0) WHERE id = ?`, commentID).Error; err != nil {
				return err
			}
			liked = false
		} else {
			if err := tx.Exec(`INSERT INTO novel_paragraph_comment_likes (comment_id, user_id)
				VALUES (?, ?)`, commentID, userID).Error; err != nil {
				return err
			}
			if err := tx.Exec(`UPDATE novel_paragraph_comments
				SET like_count = like_count + 1 WHERE id = ?`, commentID).Error; err != nil {
				return err
			}
			liked = true
		}
		return tx.Raw(`SELECT like_count FROM novel_paragraph_comments WHERE id = ?`,
			commentID).Scan(&count).Error
	})
	if err != nil {
		return 0, false, err
	}
	if count == 0 {
		// UPDATE 命中 0 行意味着评论不存在（或刚被删除）。
		var n int64
		if err := s.db.WithContext(ctx).Raw(
			`SELECT COUNT(*) FROM novel_paragraph_comments WHERE id = ?`, commentID).Scan(&n).Error; err == nil && n == 0 {
			return 0, false, httpx.NotFound("评论不存在")
		}
	}
	if liked && bookID > 0 && s.actions != nil {
		_ = s.actions.PublishAction(ctx, contract.EventEngagementLike, map[string]any{
			"media_type": "novel", "series_id": bookID, "user_id": userID, "comment_id": commentID,
		})
	}
	return count, liked, nil
}

// SetAuthorLike 标记/取消「作者赞过」。仅本书作者可调用。
func (s *Service) SetAuthorLike(ctx context.Context, chapterID, commentID, authorID int64, liked bool) error {
	if authorID <= 0 {
		return httpx.Unauthorized("请先登录")
	}
	// 归属不符一律 404，避免泄漏「这条评论确实存在」。
	var n int64
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FROM novel_paragraph_comments c
		JOIN novel_books b ON b.id = c.book_id
		WHERE c.id = ? AND b.author_id = ? AND b.deleted_at IS NULL`,
		commentID, authorID).Scan(&n).Error; err != nil {
		return err
	}
	if n == 0 {
		return httpx.NotFound("评论不存在")
	}
	return s.db.WithContext(ctx).Exec(
		`UPDATE novel_paragraph_comments SET is_author_liked = ? WHERE id = ?`,
		liked, commentID).Error
}

// lookupUserNames 批量取昵称（display_name 优先，回落 username）。
//
// 直接读 users 表而不是 import user 模块：与 forum 的既有做法一致，
// 模块之间只共享存储，不共享代码。
func (s *Service) lookupUserNames(ctx context.Context, rows []ParagraphComment) map[int64]string {
	out := map[int64]string{}
	ids := make([]int64, 0, len(rows))
	seen := map[int64]bool{}
	for _, r := range rows {
		if r.UserID > 0 && !seen[r.UserID] {
			seen[r.UserID] = true
			ids = append(ids, r.UserID)
		}
	}
	if len(ids) == 0 {
		return out
	}
	var users []struct {
		ID          int64  `gorm:"column:id"`
		Username    string `gorm:"column:username"`
		DisplayName string `gorm:"column:display_name"`
	}
	if err := s.db.WithContext(ctx).Raw(
		`SELECT id, username, display_name FROM users WHERE id IN ? AND deleted_at IS NULL`,
		ids).Scan(&users).Error; err != nil {
		s.log.Warn("读取评论作者昵称失败", "err", err)
		return out
	}
	for _, u := range users {
		name := u.DisplayName
		if strings.TrimSpace(name) == "" {
			name = u.Username
		}
		out[u.ID] = name
	}
	return out
}

// likedCommentIDs 返回当前访客已点赞的评论集合。
func (s *Service) likedCommentIDs(ctx context.Context, viewerID int64, rows []ParagraphComment) map[int64]bool {
	out := map[int64]bool{}
	if viewerID <= 0 || len(rows) == 0 {
		return out
	}
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	var liked []int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT comment_id FROM novel_paragraph_comment_likes WHERE user_id = ? AND comment_id IN ?`,
		viewerID, ids).Scan(&liked).Error; err != nil {
		s.log.Warn("读取点赞状态失败", "err", err)
		return out
	}
	for _, id := range liked {
		out[id] = true
	}
	return out
}
