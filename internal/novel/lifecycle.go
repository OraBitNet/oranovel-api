package novel

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/signing"
)

// 作品生命周期：隐藏（私密）/ 下架（停更）/ 申请删除（冷却冻结）。
//
// 状态由两个列派生，而不是三个布尔：
//   - delete_requested_at IS NOT NULL  -> 待删除（优先级最高）
//   - 否则 visibility = public | hidden | off_shelf
//
// 这样不可能出现「既隐藏又删除中」这类脏状态，后台与前台只需要问
// BookState 一次。

const (
	VisibilityPublic   = "public"
	VisibilityHidden   = "hidden"
	VisibilityOffShelf = "off_shelf"

	// DeleteReviewPending 表示冷却已到期、等待人工审核。
	DeleteReviewPending = "pending_review"

	// 生命周期动作。写进 novel_book_events.action，作者日志与审计共用。
	EventVisibilityChanged = "visibility.changed"
	EventDeleteRequested   = "delete.requested"
	EventDeleteCancelled   = "delete.cancelled"
	EventDeleteApproved    = "delete.approved"
	EventDeleteRejected    = "delete.rejected"
	EventDeletePurged      = "delete.purged"
	EventDeleteQueued      = "delete.queued"
)

// BookState 是作品当前的可对外状态。
type BookState struct {
	Visibility        string     `json:"visibility"`
	DeleteRequestedAt *time.Time `json:"delete_requested_at"`
	DeleteLockedAt    *time.Time `json:"delete_locked_at"`
	DeleteReason      string     `json:"delete_reason"`
	DeleteReviewState string     `json:"delete_review_state"`
}

// State 从作品行派生生命周期状态。
func (b *NovelBook) State() BookState {
	return BookState{
		Visibility:        b.Visibility,
		DeleteRequestedAt: b.DeleteRequestedAt,
		DeleteLockedAt:    b.DeleteLockedAt,
		DeleteReason:      b.DeleteReason,
		DeleteReviewState: b.DeleteReviewState,
	}
}

// Frozen 表示作品正在删除冷却中（或等待人工审核）：一切写作与互动冻结。
func (s BookState) Frozen() bool { return s.DeleteRequestedAt != nil }

// ReaderVisible 表示读者可以看见并阅读：
// 公开、未申请删除、且没有在等人工审核。
func (s BookState) ReaderVisible() bool {
	return !s.Frozen() && s.Visibility == VisibilityPublic
}

// CanAuthor 表示作者可以新建/编辑章节。隐藏仍可继续写（私密存稿），
// 下架与删除冷却都不行。
func (s BookState) CanAuthor() bool {
	return !s.Frozen() && s.Visibility != VisibilityOffShelf
}

// CanParticipate 表示读者可以在本书下互动（评论、书评、打赏、催更、书友圈）。
// 隐藏与下架都关闭互动，冷却期同样关闭。
func (s BookState) CanParticipate() bool { return s.ReaderVisible() }

// Label 是给界面看的一句话状态。
func (s BookState) Label() string {
	switch {
	case s.DeleteReviewState == DeleteReviewPending:
		return "待审核删除"
	case s.Frozen():
		return "待删除（冷却中）"
	case s.Visibility == VisibilityHidden:
		return "已隐藏"
	case s.Visibility == VisibilityOffShelf:
		return "已下架"
	}
	return "公开"
}

// DeleteCountdown 返回距离到期还有多久；已到期返回 0。
func (s BookState) DeleteCountdown(now time.Time) time.Duration {
	if s.DeleteLockedAt == nil {
		return 0
	}
	d := s.DeleteLockedAt.Sub(now)
	if d < 0 {
		return 0
	}
	return d
}

// ------------------------------------------------------------------ state

// VisibilityInput 是 SetVisibility 的入参。
type VisibilityInput struct {
	Visibility string
	Note       string
}

// ValidVisibility 判断取值是否合法。
func ValidVisibility(v string) bool {
	switch v {
	case VisibilityPublic, VisibilityHidden, VisibilityOffShelf:
		return true
	}
	return false
}

// SetVisibility 切换隐藏 / 下架 / 公开。
//
// 待删除的作品不接受状态切换（必须先撤销删除申请），避免「删除中又被改回公开」。
func (s *Service) SetVisibility(ctx context.Context, bookID, actorID int64, in VisibilityInput) error {
	v := strings.TrimSpace(in.Visibility)
	if !ValidVisibility(v) {
		return httpx.BadRequest("invalid_visibility", "作品状态取值无效")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		book, err := lockOwnedBook(tx, bookID, actorID)
		if err != nil {
			return err
		}
		if book.DeleteRequestedAt != nil {
			return httpx.Conflict("delete_pending", "作品正在删除冷却中，请先撤销删除申请")
		}
		if book.Visibility == v {
			return nil
		}
		if err := tx.Exec(`UPDATE novel_books SET visibility = ? WHERE id = ?`, v, bookID).Error; err != nil {
			return err
		}
		return recordBookEvent(tx, bookID, actorID, EventVisibilityChanged,
			visibilityTransitionNote(book.Visibility, v, in.Note))
	})
}

func visibilityTransitionNote(from, to, note string) string {
	msg := "状态从「" + visibilityLabel(from) + "」改为「" + visibilityLabel(to) + "」"
	if n := strings.TrimSpace(note); n != "" {
		msg += "：" + n
	}
	return msg
}

func visibilityLabel(v string) string {
	switch v {
	case VisibilityHidden:
		return "隐藏"
	case VisibilityOffShelf:
		return "下架"
	}
	return "公开"
}

// RequestDeletionInput 是申请删除的入参。
type RequestDeletionInput struct {
	Reason string
	// Cooldown 是冷却时长，由调用方按后台设置传入；到期时刻在这里固化。
	Cooldown time.Duration
}

// RequestDeletion 申请删除：进入冷却冻结。
//
// 同时把 visibility 置为 off_shelf：撤销删除后作品回到「下架」，
// 而不是毫无征兆地重新公开。
func (s *Service) RequestDeletion(ctx context.Context, bookID, actorID int64, in RequestDeletionInput) (*NovelBook, error) {
	if in.Cooldown < 0 {
		in.Cooldown = 0
	}
	var out NovelBook
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		book, err := lockOwnedBook(tx, bookID, actorID)
		if err != nil {
			return err
		}
		if book.DeleteRequestedAt != nil {
			return httpx.Conflict("delete_pending", "作品已经提交过删除申请")
		}
		// 签约状态以授权单为准（is_vip_contract 只是派生缓存），
		// 这里在事务内直查授权表，避免缓存列未及时同步时放行自助删除。
		signed, err := signing.ActiveGrant(tx, bookID)
		if err != nil {
			return err
		}
		if signed {
			return httpx.Conflict("vip_contract", "签约作品不能自助申请删除，请联系平台走解约流程")
		}
		now := time.Now().UTC()
		lockedAt := now.Add(in.Cooldown)
		if err := tx.Exec(`
			UPDATE novel_books
			SET delete_requested_at = ?, delete_locked_at = ?, delete_reason = ?,
			    delete_review_state = '', visibility = ?
			WHERE id = ?`,
			now, lockedAt, strings.TrimSpace(in.Reason), VisibilityOffShelf, bookID).Error; err != nil {
			return err
		}
		if err := recordBookEvent(tx, bookID, actorID, EventDeleteRequested,
			"申请删除，冷却 "+formatCooldown(in.Cooldown)+"；到期后按平台设置自动清理或人工审核"); err != nil {
			return err
		}
		return tx.Raw(`SELECT * FROM novel_books WHERE id = ?`, bookID).Scan(&out).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// CancelDeletion 撤销删除申请；作品回到「下架」。
func (s *Service) CancelDeletion(ctx context.Context, bookID, actorID int64) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		book, err := lockOwnedBook(tx, bookID, actorID)
		if err != nil {
			return err
		}
		if book.DeleteRequestedAt == nil {
			return httpx.Conflict("not_pending", "作品没有待处理的删除申请")
		}
		if err := tx.Exec(`
			UPDATE novel_books
			SET delete_requested_at = NULL, delete_locked_at = NULL, delete_reason = '',
			    delete_review_state = '', visibility = ?
			WHERE id = ?`, VisibilityOffShelf, bookID).Error; err != nil {
			return err
		}
		return recordBookEvent(tx, bookID, actorID, EventDeleteCancelled, "撤销删除申请，作品回到下架状态")
	})
}

// markDeleteReviewPending 把到期的申请标记为待人工审核（幂等）。
func (s *Service) markDeleteReviewPending(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Exec(`
		UPDATE novel_books
		SET delete_review_state = ?
		WHERE id IN ? AND delete_requested_at IS NOT NULL AND delete_review_state = ''`,
		DeleteReviewPending, ids).Error
}

// ------------------------------------------------------------------ purge

// PurgeOptions 决定永久删除时清理哪些内容。
//
// 财务数据（购买凭证、账本分录、书架）永远不清理：对账与退款必须可追溯。
type PurgeOptions struct {
	Chapters bool
	Comments bool
	Reads    bool
}

// DeleteQueueOptions 是一次冷却扫描的配置。
type DeleteQueueOptions struct {
	// ManualReview 为真时，到期只标记待审核，不清理。
	ManualReview bool
	Purge        PurgeOptions
	Limit        int
}

// SweepDueDeletions 处理已到冷却期的删除申请，返回处理数量。
//
// auto 模式：清理并按 PurgeOptions 执行，最后置 deleted_at；
// manual 模式：只标记 delete_review_state = pending_review，等后台审核。
func (s *Service) SweepDueDeletions(ctx context.Context, opts DeleteQueueOptions) (int, error) {
	limit := opts.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var due []int64
	if err := s.db.WithContext(ctx).Raw(`
		SELECT id FROM novel_books
		WHERE deleted_at IS NULL AND delete_requested_at IS NOT NULL
		  AND delete_locked_at IS NOT NULL AND delete_locked_at <= now()
		  AND delete_review_state = ''
		ORDER BY delete_locked_at ASC
		LIMIT ?`, limit).Scan(&due).Error; err != nil {
		return 0, err
	}
	if len(due) == 0 {
		return 0, nil
	}
	if opts.ManualReview {
		if err := s.markDeleteReviewPending(ctx, due); err != nil {
			return 0, err
		}
		return len(due), nil
	}
	n := 0
	for _, id := range due {
		if err := s.adminPurge(ctx, id, 0, opts.Purge, "冷却到期自动删除"); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// DeletePolicy 是从后台设置读出的删除策略。
type DeletePolicy struct {
	// ManualReview 为真时，冷却到期进入人工审核而不是自动删除。
	ManualReview bool
	Cooldown     time.Duration
	Purge        PurgeOptions
}

// fluent 的取值包装：设置项存的是字符串/整数，这里统一收敛一次。
func settingBool(v any, fallback bool) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true" || t == "1" || t == "on"
	case float64:
		return t != 0
	case int64:
		return t != 0
	case int:
		return t != 0
	}
	return fallback
}

func settingInt(v any, fallback int) int {
	switch t := v.(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	case string:
		n := 0
		ok := true
		for _, r := range t {
			if r < '0' || r > '9' {
				ok = false
				break
			}
			n = n*10 + int(r-'0')
		}
		if ok {
			return n
		}
	}
	return fallback
}

// AdminApproveDeletion 审核通过：立即清理并删除。
func (s *Service) AdminApproveDeletion(ctx context.Context, bookID, reviewerID int64, opts PurgeOptions) error {
	return s.adminPurge(ctx, bookID, reviewerID, opts, "管理员审核通过删除")
}

func (s *Service) adminPurge(ctx context.Context, bookID, reviewerID int64, opts PurgeOptions, note string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var book struct {
			ID                int64      `gorm:"column:id"`
			CategoryID        int64      `gorm:"column:category_id"`
			DeleteRequestedAt *time.Time `gorm:"column:delete_requested_at"`
		}
		if err := tx.Raw(`
			SELECT id, category_id, delete_requested_at FROM novel_books
			WHERE id = ? AND deleted_at IS NULL FOR UPDATE`, bookID).Scan(&book).Error; err != nil {
			return err
		}
		if book.ID == 0 {
			return httpx.NotFound("作品不存在")
		}
		if book.DeleteRequestedAt == nil {
			return httpx.Conflict("not_pending", "作品没有待处理的删除申请")
		}
		if opts.Chapters {
			if err := tx.Exec(`UPDATE novel_chapters SET content_text = '', pending_content_text = '' WHERE book_id = ?`,
				bookID).Error; err != nil {
				return err
			}
		}
		if opts.Comments {
			for _, stmt := range []string{
				`DELETE FROM novel_paragraph_comments WHERE chapter_id IN (SELECT id FROM novel_chapters WHERE book_id = ?)`,
				`DELETE FROM novel_reviews WHERE book_id = ?`,
			} {
				if err := tx.Exec(stmt, bookID).Error; err != nil {
					return err
				}
			}
		}
		if opts.Reads {
			if err := tx.Exec(`DELETE FROM novel_chapter_reads WHERE book_id = ?`, bookID).Error; err != nil {
				return err
			}
		}
		if err := softDeleteTx(tx, book.ID, book.CategoryID); err != nil {
			return err
		}
		if err := recordBookEvent(tx, bookID, reviewerID, EventDeleteApproved, note); err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE novel_books SET deleted_by = ?, delete_review_state = '' WHERE id = ?`,
			reviewerID, bookID).Error
	})
}

// AdminRejectDeletion 驳回删除申请：回到下架，不清理任何内容。
func (s *Service) AdminRejectDeletion(ctx context.Context, bookID, reviewerID int64, reason string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var id int64
		if err := tx.Raw(`
			SELECT id FROM novel_books
			WHERE id = ? AND deleted_at IS NULL AND delete_requested_at IS NOT NULL FOR UPDATE`,
			bookID).Scan(&id).Error; err != nil {
			return err
		}
		if id == 0 {
			return httpx.NotFound("没有待处理的删除申请")
		}
		if err := tx.Exec(`
			UPDATE novel_books
			SET delete_requested_at = NULL, delete_locked_at = NULL, delete_reason = '',
			    delete_review_state = '', visibility = ?
			WHERE id = ?`, VisibilityOffShelf, bookID).Error; err != nil {
			return err
		}
		note := "管理员驳回删除申请，作品回到下架状态"
		if r := strings.TrimSpace(reason); r != "" {
			note += "：" + r
		}
		return recordBookEvent(tx, bookID, reviewerID, EventDeleteRejected, note)
	})
}

// DeleteRequestRow 是后台审核列表的一行。
type DeleteRequestRow struct {
	BookID            int64      `json:"book_id"`
	Title             string     `json:"title"`
	CoverURL          string     `json:"cover_url"`
	AuthorID          int64      `json:"author_id"`
	AuthorName        string     `json:"author_name"`
	Reason            string     `json:"reason"`
	RequestedAt       time.Time  `json:"requested_at"`
	LockedAt          *time.Time `json:"locked_at"`
	DeleteReviewState string     `json:"delete_review_state"`
	TotalChapters     int        `json:"total_chapters"`
}

// ListDeleteRequests 返回删除申请列表（含冷却中与待审核）。
//
// state 传 "" 返回全部；"pending_review" 只看等待人工审核的。
func (s *Service) ListDeleteRequests(ctx context.Context, state string, page, pageSize int) ([]DeleteRequestRow, int64, error) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 20
	}
	where := `b.deleted_at IS NULL AND b.delete_requested_at IS NOT NULL`
	args := []any{}
	if state == DeleteReviewPending {
		where += ` AND b.delete_review_state = ?`
		args = append(args, DeleteReviewPending)
	}
	var total int64
	if err := s.db.WithContext(ctx).Raw(`SELECT COUNT(*) FROM novel_books b WHERE `+where, args...).
		Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	q := `
		SELECT b.id AS book_id, b.title, b.cover_url, b.author_id,
		       COALESCE(u.display_name, u.username, '') AS author_name,
		       b.delete_reason AS reason, b.delete_requested_at AS requested_at,
		       b.delete_locked_at AS locked_at, b.delete_review_state,
		       b.total_chapters
		FROM novel_books b
		LEFT JOIN users u ON u.id = b.author_id
		WHERE ` + where + `
		ORDER BY b.delete_locked_at ASC NULLS LAST, b.delete_requested_at ASC
		LIMIT ? OFFSET ?`
	args = append(args, pageSize, (page-1)*pageSize)
	var rows []DeleteRequestRow
	if err := s.db.WithContext(ctx).Raw(q, args...).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// ------------------------------------------------------------------ events

// BookEvent 是作者可见的操作日志一行。
type BookEvent struct {
	ID        int64     `json:"id"`
	ActorID   int64     `json:"actor_id"`
	ActorName string    `json:"actor_name"`
	Action    string    `json:"action"`
	Note      string    `json:"note"`
	CreatedAt time.Time `json:"created_at"`
}

// BookEvents 返回作品生命周期日志（最新在前）。
func (s *Service) BookEvents(ctx context.Context, bookID int64, limit int) ([]BookEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows []BookEvent
	err := s.db.WithContext(ctx).Raw(`
		SELECT e.id, e.actor_id, COALESCE(u.display_name, u.username, '') AS actor_name,
		       e.action, e.note, e.created_at
		FROM novel_book_events e
		LEFT JOIN users u ON u.id = e.actor_id
		WHERE e.book_id = ?
		ORDER BY e.created_at DESC, e.id DESC
		LIMIT ?`, bookID, limit).Scan(&rows).Error
	return rows, err
}

// ---------------------------------------------------------------- helpers

// lockOwnedBook 读取并锁定作品，校验归属。
func lockOwnedBook(tx *gorm.DB, bookID, actorID int64) (*NovelBook, error) {
	var b NovelBook
	if err := tx.Raw(`
		SELECT * FROM novel_books WHERE id = ? AND deleted_at IS NULL FOR UPDATE`, bookID).
		Scan(&b).Error; err != nil {
		return nil, err
	}
	if b.ID == 0 || (actorID > 0 && b.AuthorID != actorID) {
		return nil, httpx.NotFound("作品不存在")
	}
	return &b, nil
}

// recordBookEvent 写一条作者可见的生命周期日志。
func recordBookEvent(tx *gorm.DB, bookID, actorID int64, action, note string) error {
	if len(note) > 500 {
		note = note[:500]
	}
	return tx.Exec(`
		INSERT INTO novel_book_events (book_id, actor_id, action, note) VALUES (?, ?, ?, ?)`,
		bookID, actorID, action, note).Error
}

// softDeleteTx 是对外软删除的事务内核，供后台删除与冷却清理共用。
func softDeleteTx(tx *gorm.DB, bookID, categoryID int64) error {
	if err := decrementBookTagUsage(tx, bookID); err != nil {
		return err
	}
	if err := tx.Exec(`
		UPDATE content_categories SET item_count = GREATEST(item_count - 1, 0) WHERE id = ?`,
		categoryID).Error; err != nil {
		return err
	}
	return tx.Exec(`UPDATE novel_books SET deleted_at = NOW() WHERE id = ?`, bookID).Error
}

// formatCooldown 把时长写成「14 天 / 6 小时」这类人话。
func formatCooldown(d time.Duration) string {
	days := int(d.Hours() / 24)
	switch {
	case days >= 1:
		return itoaSimple(days) + " 天"
	case d >= time.Hour:
		return itoaSimple(int(d.Hours())) + " 小时"
	}
	return "0 天"
}

func itoaSimple(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
