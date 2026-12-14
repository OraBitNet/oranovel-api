package novel

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 阅读凭证硬绑定的加权书评。
//
// 门槛（满 10 章或累计 1800 秒）读 novel_chapter_reads，而不是「有没有加书架」：
// 后者只需点一下按钮就能伪造，而打星直接影响全站排序，必须绑定真实阅读行为。
//
// 评分写入 novel_books.bayesian_rating（NUMERIC(4,2)）：
//   - 计算全程整数（见 rating.go）；
//   - SQL 参数必须显式 ?::numeric，PostgreSQL 不会把 text 隐式转 numeric；
//   - 读回时仍用 ::text，避免 float 精度损失。

// ReviewInput 是发表书评的入参。
type ReviewInput struct {
	BookID   int64
	UserID   int64
	Rating   int
	Attitude string
	Tags     []string
	Title    string
	Content  string
	// Status 由三级审核漏斗决定：空值视为 approved（未装配审核服务时的
	// 降级行为，与段评的「审核缺失即放行」保持一致）。
	Status string
}

// ReviewSnapshot 是评价时的阅读快照。
type ReviewSnapshot struct {
	ReadChapters     int
	ReadSeconds      int
	IsFullSubscriber bool
}

// ReviewView 是书评列表的一行。
type ReviewView struct {
	ID               int64     `json:"id"`
	UserID           int64     `json:"user_id"`
	AuthorName       string    `json:"author_name"`
	Rating           int       `json:"rating"`
	Attitude         string    `json:"attitude"`
	Title            string    `json:"title"`
	Content          string    `json:"content"`
	Tags             []string  `json:"tags"`
	IsFullSubscriber bool      `json:"is_full_subscriber"`
	ReadChapters     int       `json:"read_chapters_snap"`
	ReadSeconds      int       `json:"read_seconds_snap"`
	LikeCount        int       `json:"like_count"`
	CreatedAt        time.Time `json:"created_at"`
}

// 书评列表分页边界。
const (
	reviewDefaultLimit = 20
	reviewMaxLimit     = 50
)

// ReviewEligibility 判定读者能否给某书打分，并返回阅读快照。
//
// 返回的 reason 用于给前端展示「还差多少」的文案。
func (s *Service) ReviewEligibility(ctx context.Context, userID, bookID int64) (bool, ReviewSnapshot, string, error) {
	var snap ReviewSnapshot
	if userID <= 0 {
		return false, snap, "请先登录", nil
	}
	chapters, seconds, err := s.ReadStats(ctx, userID, bookID)
	if err != nil {
		return false, snap, "", err
	}
	snap.ReadChapters = chapters
	snap.ReadSeconds = seconds

	full, err := s.isFullSubscriber(ctx, userID, bookID)
	if err != nil {
		return false, snap, "", err
	}
	snap.IsFullSubscriber = full

	if !ReviewEligible(chapters, seconds) {
		return false, snap, "阅读满 10 章或累计 30 分钟后才能评价", nil
	}
	return true, snap, "", nil
}

// isFullSubscriber 判断读者是否「全订」：整本买断，或已购全部付费章节。
func (s *Service) isFullSubscriber(ctx context.Context, userID, bookID int64) (bool, error) {
	var buyout int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT COUNT(*) FROM media_full_buyouts WHERE user_id = ? AND media_type = ? AND series_id = ?`,
		userID, MediaType, bookID).Scan(&buyout).Error; err != nil {
		return false, err
	}
	if buyout > 0 {
		return true, nil
	}

	var row struct {
		PaidChapters   int `gorm:"column:paid_chapters"`
		PurchasedChaps int `gorm:"column:purchased_chapters"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT
			(SELECT COUNT(*) FROM novel_chapters
			  WHERE book_id = ? AND status = 'published'
			    AND (access_type <> 'free' OR is_access_override = TRUE AND price_coins > 0)
			    AND price_coins > 0) AS paid_chapters,
			(SELECT COUNT(*) FROM media_episode_purchases
			  WHERE user_id = ? AND media_type = 'novel' AND series_id = ?) AS purchased_chapters`,
		bookID, userID, bookID).Scan(&row).Error; err != nil {
		return false, err
	}
	// 没有付费章节的书不该把每个读者都算成全订。
	if row.PaidChapters == 0 {
		return false, nil
	}
	return row.PurchasedChaps >= row.PaidChapters, nil
}

// UpsertReview 新增或更新书评，并在同一事务内重算全书评分。
//
// 「一人一书一条」由 UNIQUE(book_id, user_id) 保证：再次提交视为改评，
// 快照与权重按本次阅读状态刷新。
func (s *Service) UpsertReview(ctx context.Context, in ReviewInput) (*NovelReview, error) {
	if in.UserID <= 0 {
		return nil, httpx.Unauthorized("请先登录后再评价")
	}
	if in.Rating < 1 || in.Rating > 5 {
		return nil, httpx.BadRequest("invalid_rating", "评分必须是 1-5 星")
	}
	content := strings.TrimSpace(in.Content)
	if content == "" {
		return nil, httpx.BadRequest("empty_review", "书评内容不能为空")
	}
	content = truncateRunes(content, 5000)
	title := truncateRunes(strings.TrimSpace(in.Title), 128)
	attitude := strings.TrimSpace(in.Attitude)
	switch attitude {
	case "":
		attitude = "recommend"
	case "recommend", "neutral", "avoid":
	default:
		return nil, httpx.BadRequest("invalid_attitude", "评价态度无效")
	}

	var book struct {
		ID       int64 `gorm:"column:id"`
		AuthorID int64 `gorm:"column:author_id"`
	}
	if err := s.db.WithContext(ctx).Raw(
		`SELECT id, author_id FROM novel_books WHERE id = ? AND deleted_at IS NULL`,
		in.BookID).Scan(&book).Error; err != nil {
		return nil, err
	}
	if book.ID == 0 {
		return nil, httpx.NotFound("作品不存在")
	}
	if book.AuthorID == in.UserID {
		return nil, httpx.Forbidden("self_review_forbidden", "不能给自己的作品写书评")
	}

	ok, snap, reason, err := s.ReviewEligibility(ctx, in.UserID, in.BookID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, httpx.New(422, "review_not_eligible", reason, nil)
	}

	// 状态由审核漏斗决定；非法值一律退回 approved（不让调用方的笔误
	// 把书评永久卡在 pending）。
	status := strings.TrimSpace(in.Status)
	switch status {
	case ReviewPending, ReviewRejected:
	case ReviewApproved, "":
		status = ReviewApproved
	default:
		status = ReviewApproved
	}

	weight := ReviewWeight(snap.IsFullSubscriber)
	tagsJSON, err := json.Marshal(normalizeTags(in.Tags))
	if err != nil {
		return nil, err
	}

	var out NovelReview
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(`
			INSERT INTO novel_reviews
				(book_id, user_id, rating, attitude, tags, title, content,
				 read_chapters_snap, read_seconds_snap, is_full_subscriber, weight_score,
				 status, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?::jsonb, ?, ?, ?, ?, ?, ?::numeric, ?, now(), now())
			ON CONFLICT (book_id, user_id) DO UPDATE SET
				rating = EXCLUDED.rating,
				attitude = EXCLUDED.attitude,
				tags = EXCLUDED.tags,
				title = EXCLUDED.title,
				content = EXCLUDED.content,
				read_chapters_snap = EXCLUDED.read_chapters_snap,
				read_seconds_snap = EXCLUDED.read_seconds_snap,
				is_full_subscriber = EXCLUDED.is_full_subscriber,
				weight_score = EXCLUDED.weight_score,
				status = EXCLUDED.status,
				updated_at = now()
			RETURNING id`,
			in.BookID, in.UserID, in.Rating, attitude, string(tagsJSON), title, content,
			snap.ReadChapters, snap.ReadSeconds, snap.IsFullSubscriber,
			weightDecimal(weight), status).Scan(&out.ID).Error; err != nil {
			return err
		}
		// 只有 approved 才进评分；pending / rejected 不能影响全书贝叶斯分。
		return recalculateBookRatingTx(tx, in.BookID)
	})
	if err != nil {
		return nil, err
	}
	review, err := s.GetReview(ctx, in.BookID, in.UserID)
	if err == nil && review != nil && s.actions != nil {
		_ = s.actions.PublishAction(ctx, contract.EventEngagementReview, map[string]any{
			"media_type": "novel", "series_id": review.BookID, "user_id": review.UserID,
			"rating": review.Rating, "status": review.Status,
		})
	}
	return review, err
}

// GetReview 读取某读者对某书的书评；不存在返回 (nil, nil)。
func (s *Service) GetReview(ctx context.Context, bookID, userID int64) (*NovelReview, error) {
	var r NovelReview
	if err := s.db.WithContext(ctx).Raw(
		`SELECT id, book_id, user_id, rating, attitude, tags, title, content,
		        read_chapters_snap, read_seconds_snap, is_full_subscriber,
		        weight_score::text AS weight_score, like_count, reply_count,
		        synced_topic_id, status, created_at, updated_at
		 FROM novel_reviews WHERE book_id = ? AND user_id = ?`,
		bookID, userID).Scan(&r).Error; err != nil {
		return nil, err
	}
	if r.ID == 0 {
		return nil, nil
	}
	return &r, nil
}

// ListReviews 返回书评列表（按点赞数与时间排序）。
func (s *Service) ListReviews(ctx context.Context, bookID int64, limit int) ([]ReviewView, error) {
	if limit <= 0 {
		limit = reviewDefaultLimit
	}
	if limit > reviewMaxLimit {
		limit = reviewMaxLimit
	}
	var rows []NovelReview
	if err := s.db.WithContext(ctx).Raw(`
		SELECT id, book_id, user_id, rating, attitude, tags, title, content,
		       read_chapters_snap, read_seconds_snap, is_full_subscriber,
		       weight_score::text AS weight_score, like_count, reply_count,
		       synced_topic_id, status, created_at, updated_at
		FROM novel_reviews WHERE book_id = ? AND status = ?
		ORDER BY like_count DESC, created_at DESC LIMIT ?`,
		bookID, ReviewApproved, limit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return []ReviewView{}, nil
	}

	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.UserID)
	}
	names := s.lookupNamesByIDs(ctx, ids)

	out := make([]ReviewView, 0, len(rows))
	for _, r := range rows {
		var tags []string
		if len(r.Tags) > 0 {
			_ = json.Unmarshal(r.Tags, &tags)
		}
		out = append(out, ReviewView{
			ID: r.ID, UserID: r.UserID, AuthorName: names[r.UserID],
			Rating: r.Rating, Attitude: r.Attitude, Title: r.Title, Content: r.Content,
			Tags: tags, IsFullSubscriber: r.IsFullSubscriber,
			ReadChapters: r.ReadChaptersSnap, ReadSeconds: r.ReadSecondsSnap,
			LikeCount: r.LikeCount, CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

// UserReview 是「某用户写的一条公开书评」及其所在作品，供公开个人主页使用。
type UserReview struct {
	ReviewView
	BookID    int64
	BookTitle string
}

// approvedReviewsByUserSQL 是「按用户查公开书评」的唯一查询口径。
//
// 两重过滤缺一不可：
//   - r.status = approved：待审/驳回的书评不能出现在公开页；
//   - 作品当前仍公开可见：否则书评标题会泄漏已隐藏/下架/在审的作品。
const approvedReviewsByUserSQL = `
	SELECT r.id, r.book_id, r.user_id, r.rating, r.attitude, r.tags, r.title, r.content,
	       r.read_chapters_snap, r.read_seconds_snap, r.is_full_subscriber,
	       r.weight_score::text AS weight_score, r.like_count, r.reply_count,
	       r.synced_topic_id, r.status, r.created_at, r.updated_at,
	       b.title AS book_title
	FROM novel_reviews r
	JOIN novel_books b ON b.id = r.book_id
	WHERE r.user_id = ? AND r.status = ?
	  AND b.deleted_at IS NULL AND b.audit_status = ? AND b.visibility = ?
	  AND b.delete_requested_at IS NULL`

// ListApprovedReviewsByUser 返回用户已过审的书评（公开个人主页用）。
//
// 注意：novel_reviews 目前只有 (book_id, …) 开头的索引，按 user_id 查询是全表扫。
// 个人主页属于低频长尾，暂不为此加迁移；若将来变热，补 (user_id, created_at DESC)
// 条件索引是独立的一次迁移决策。
func (s *Service) ListApprovedReviewsByUser(ctx context.Context, userID int64, page, size int) ([]UserReview, int64, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return nil, 0, nil
	}
	if page < 1 {
		page = 1
	}
	if size <= 0 {
		size = reviewDefaultLimit
	}
	if size > reviewMaxLimit {
		size = reviewMaxLimit
	}

	var total int64
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*)
		FROM novel_reviews r
		JOIN novel_books b ON b.id = r.book_id
		WHERE r.user_id = ? AND r.status = ?
		  AND b.deleted_at IS NULL AND b.audit_status = ? AND b.visibility = ?
		  AND b.delete_requested_at IS NULL`,
		userID, ReviewApproved, AuditApproved, VisibilityPublic).Scan(&total).Error; err != nil {
		return nil, 0, err
	}

	var rows []struct {
		NovelReview
		BookTitle string `gorm:"column:book_title"`
	}
	if err := s.db.WithContext(ctx).Raw(
		approvedReviewsByUserSQL+`
		ORDER BY r.created_at DESC, r.id DESC
		LIMIT ? OFFSET ?`,
		userID, ReviewApproved, AuditApproved, VisibilityPublic, size, (page-1)*size,
	).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	if len(rows) == 0 {
		return []UserReview{}, total, nil
	}

	out := make([]UserReview, 0, len(rows))
	for _, r := range rows {
		var tags []string
		if len(r.Tags) > 0 {
			_ = json.Unmarshal(r.Tags, &tags)
		}
		out = append(out, UserReview{
			ReviewView: ReviewView{
				ID: r.ID, UserID: r.UserID, Rating: r.Rating, Attitude: r.Attitude,
				Title: r.Title, Content: r.Content, Tags: tags,
				IsFullSubscriber: r.IsFullSubscriber,
				ReadChapters:     r.ReadChaptersSnap, ReadSeconds: r.ReadSecondsSnap,
				LikeCount: r.LikeCount, CreatedAt: r.CreatedAt,
			},
			BookID:    r.BookID,
			BookTitle: r.BookTitle,
		})
	}
	return out, total, nil
}

// SetReviewSyncedTopic 记录书评同步到书友圈后的主题 id。
func (s *Service) SetReviewSyncedTopic(ctx context.Context, reviewID, topicID int64) error {
	if reviewID <= 0 {
		return nil
	}
	return s.db.WithContext(ctx).Exec(
		`UPDATE novel_reviews SET synced_topic_id = ? WHERE id = ?`, topicID, reviewID).Error
}

// recalculateBookRatingTx 用加权贝叶斯公式重算全书评分。
//
// SQL 侧把 NUMERIC 权重换算成整数后求和（ROUND(weight_score*100)::bigint），
// Go 侧只处理 int64，杜绝 float 进入评分链路。
//
// 只统计 status='approved'：待审与被驳回的书评不得影响全书分数与榜单。
func recalculateBookRatingTx(tx *gorm.DB, bookID int64) error {
	var agg struct {
		SumW  int64 `gorm:"column:sum_w"`
		SumWR int64 `gorm:"column:sum_wr"`
		Count int64 `gorm:"column:cnt"`
	}
	if err := tx.Raw(`
		SELECT COALESCE(SUM(ROUND(weight_score * 100)::bigint), 0) AS sum_w,
		       COALESCE(SUM(ROUND(weight_score * 100)::bigint * rating), 0) AS sum_wr,
		       COUNT(*) AS cnt
		FROM novel_reviews WHERE book_id = ? AND status = ?`, bookID, ReviewApproved).Scan(&agg).Error; err != nil {
		return err
	}
	rating := BayesianRating(agg.SumW, agg.SumWR)
	return tx.Exec(`
		UPDATE novel_books SET bayesian_rating = ?::numeric, rating_count = ? WHERE id = ?`,
		FormatRatingHundredths(rating), agg.Count, bookID).Error
}

// weightDecimal 把百分之一权重转成 NUMERIC(4,2) 的字符串（100 → "1.00"）。
func weightDecimal(hundredths int64) string {
	return FormatRatingHundredths(hundredths / 100 * 100)
}

// normalizeTags 去重、去空、限制条数。
func normalizeTags(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, t := range in {
		t = truncateRunes(strings.TrimSpace(t), 16)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
		if len(out) >= 8 {
			break
		}
	}
	return out
}

// lookupNamesByIDs 批量取昵称（不含 ParagraphComment 依赖，供书评复用）。
func (s *Service) lookupNamesByIDs(ctx context.Context, ids []int64) map[int64]string {
	out := map[int64]string{}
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
		s.log.Warn("读取书评作者昵称失败", "err", err)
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
