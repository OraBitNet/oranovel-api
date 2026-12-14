package page

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// MaxBodyBytes 是单页 Markdown 的体积上限（§5.8）。超出直接拒绝保存：
// 超大文档会拖垮公开页的渲染，而这类内容不该出现在公告里。
const MaxBodyBytes = 200 * 1024

// slugPattern 限定小写字母、数字与连字符。slug 一旦发布就不可变，
// 所以格式必须在创建时就收紧——它会被外链、站内信长期引用。
var slugPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// Service 提供站点内容页的读写。
type Service struct {
	db *gorm.DB
}

// NewService 构造服务。
func NewService(db *gorm.DB) *Service { return &Service{db: db} }

// Summary 是公开列表项。字段全部取自发布快照，不读编辑态。
type Summary struct {
	Slug        string    `json:"slug"`
	Kind        string    `json:"kind"`
	Title       string    `json:"title"`
	Excerpt     string    `json:"excerpt"`
	Version     string    `json:"version"`
	IsPinned    bool      `json:"is_pinned"`
	PublishedAt time.Time `json:"published_at"`
}

// Published 是公开详情，即当前线上快照的全文。
type Published struct {
	Slug           string     `json:"slug"`
	Kind           string     `json:"kind"`
	Title          string     `json:"title"`
	Excerpt        string     `json:"excerpt"`
	Body           string     `json:"body"`
	Version        string     `json:"version"`
	RevisionNo     int        `json:"revision_no"`
	EffectiveAt    *time.Time `json:"effective_at"`
	PublishedAt    time.Time  `json:"published_at"`
	SeoTitle       string     `json:"seo_title"`
	SeoDescription string     `json:"seo_description"`
}

// ListPublished 返回已发布内容的列表。
//
// 排序与展示字段都取自快照 r，而不是编辑态 p：置顶与排序是用户可见属性，
// 必须与正文同源，否则会出现「后台改了置顶但没发布，前台顺序变了内容没变」。
func (s *Service) ListPublished(ctx context.Context, kind string, page, pageSize int) ([]Summary, int64, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	kind = strings.TrimSpace(kind)

	const where = `
		FROM content_pages p
		JOIN content_page_revisions r ON r.id = p.published_revision_id
		WHERE p.deleted_at IS NULL AND (? = '' OR p.kind = ?)`

	var total int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT count(*) `+where, kind, kind).Scan(&total).Error; err != nil {
		return nil, 0, err
	}

	rows := make([]Summary, 0, pageSize)
	err := s.db.WithContext(ctx).Raw(`
		SELECT r.slug, r.kind, r.title, r.excerpt, r.version, r.is_pinned, r.published_at `+where+`
		ORDER BY r.is_pinned DESC, r.sort_order ASC, r.published_at DESC
		LIMIT ? OFFSET ?`, kind, kind, pageSize, (page-1)*pageSize).Scan(&rows).Error
	if err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// GetPublished 按 slug 返回当前线上快照。
//
// 草稿、从未发布、已软删一律 404——判断依据是「有没有 published_revision_id」，
// 而不是 status：status 与指针由 CHECK 约束保证一致，但读路径以指针为准更直接。
func (s *Service) GetPublished(ctx context.Context, slug string) (*Published, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return nil, httpx.NotFound("内容不存在")
	}
	var out Published
	err := s.db.WithContext(ctx).Raw(`
		SELECT r.slug, r.kind, r.title, r.excerpt, r.body, r.version, r.revision_no,
		       r.effective_at, r.published_at, r.seo_title, r.seo_description
		FROM content_pages p
		JOIN content_page_revisions r ON r.id = p.published_revision_id
		WHERE p.deleted_at IS NULL AND p.slug = ?`, slug).Scan(&out).Error
	if err != nil {
		return nil, err
	}
	if out.Slug == "" {
		return nil, httpx.NotFound("内容不存在")
	}
	return &out, nil
}

// AdminFilter 是后台列表的筛选条件。
type AdminFilter struct {
	Kind           string
	Status         string
	Keyword        string
	IncludeDeleted bool
	Page           int
	PageSize       int
}

// AdminItem 是后台列表项：编辑态摘要 + 线上态摘要 + 是否有未发布改动。
type AdminItem struct {
	ID                    int64      `json:"id"`
	Slug                  string     `json:"slug"`
	Kind                  string     `json:"kind"`
	Title                 string     `json:"title"`
	Status                string     `json:"status"`
	Version               string     `json:"version"`
	IsPinned              bool       `json:"is_pinned"`
	SortOrder             int        `json:"sort_order"`
	PublishedRevisionID   *int64     `json:"published_revision_id"`
	PublishedAt           *time.Time `json:"published_at"`
	HasUnpublishedChanges bool       `json:"has_unpublished_changes"`
	DeletedAt             *time.Time `json:"deleted_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
	UpdatedBy             int64      `json:"updated_by"`
}

// hasUnpublishedChanges 是逐字段比较的 SQL 片段。
//
// 没有直接比 content_hash：编辑态没有存哈希（存了就会与正文脱节），
// 而在列表里为每行算一次 SHA-256 需要把 body 全读出来。
// IS NOT DISTINCT FROM 用于让 NULL 与 NULL 视为相等（effective_at 可空）。
const hasUnpublishedChanges = `
	CASE WHEN p.published_revision_id IS NULL THEN false ELSE NOT EXISTS (
		SELECT 1 FROM content_page_revisions r2
		WHERE r2.id = p.published_revision_id
		  AND r2.title = p.title
		  AND r2.excerpt = p.excerpt
		  AND r2.body = p.body
		  AND r2.version = p.version
		  AND r2.is_pinned = p.is_pinned
		  AND r2.sort_order = p.sort_order
		  AND r2.seo_title = p.seo_title
		  AND r2.seo_description = p.seo_description
		  AND r2.effective_at IS NOT DISTINCT FROM p.effective_at
	) END`

// AdminList 返回后台列表。默认不含软删项。
func (s *Service) AdminList(ctx context.Context, f AdminFilter) ([]AdminItem, int64, error) {
	if f.Page < 1 {
		f.Page = 1
	}
	if f.PageSize < 1 {
		f.PageSize = 20
	}
	if f.PageSize > 100 {
		f.PageSize = 100
	}
	conds := []string{"1=1"}
	args := []any{}
	if kind := strings.TrimSpace(f.Kind); kind != "" {
		conds = append(conds, "p.kind = ?")
		args = append(args, kind)
	}
	if status := strings.TrimSpace(f.Status); status != "" {
		conds = append(conds, "p.status = ?")
		args = append(args, status)
	}
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		conds = append(conds, "(p.title ILIKE ? OR p.slug ILIKE ?)")
		like := "%" + kw + "%"
		args = append(args, like, like)
	}
	if !f.IncludeDeleted {
		conds = append(conds, "p.deleted_at IS NULL")
	}
	where := " WHERE " + strings.Join(conds, " AND ")

	var total int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT count(*) FROM content_pages p`+where, args...).Scan(&total).Error; err != nil {
		return nil, 0, err
	}

	items := make([]AdminItem, 0, f.PageSize)
	listArgs := append(append([]any{}, args...), f.PageSize, (f.Page-1)*f.PageSize)
	err := s.db.WithContext(ctx).Raw(`
		SELECT p.id, p.slug, p.kind, p.title, p.status, p.version, p.is_pinned, p.sort_order,
		       p.published_revision_id, p.deleted_at, p.updated_at, p.updated_by,
		       r.published_at, `+hasUnpublishedChanges+` AS has_unpublished_changes
		FROM content_pages p
		LEFT JOIN content_page_revisions r ON r.id = p.published_revision_id`+where+`
		ORDER BY p.updated_at DESC, p.id DESC
		LIMIT ? OFFSET ?`, listArgs...).Scan(&items).Error
	if err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// RevisionSummary 是快照摘要，不含正文。
type RevisionSummary struct {
	RevisionNo  int       `json:"revision_no"`
	Version     string    `json:"version"`
	Title       string    `json:"title"`
	ContentHash string    `json:"content_hash"`
	PublishedAt time.Time `json:"published_at"`
	CreatedBy   int64     `json:"created_by"`
}

// AdminDetail 是后台详情：编辑态全文 + 线上态摘要。
type AdminDetail struct {
	Page                  ContentPage      `json:"page"`
	Published             *RevisionSummary `json:"published"`
	HasUnpublishedChanges bool             `json:"has_unpublished_changes"`
}

// AdminGet 返回后台详情。已软删的记录仍可读取（用于恢复前确认内容）。
func (s *Service) AdminGet(ctx context.Context, id int64) (*AdminDetail, error) {
	if id <= 0 {
		return nil, httpx.BadRequest("invalid_id", "内容编号无效")
	}
	var p ContentPage
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("内容不存在")
		}
		return nil, err
	}
	out := &AdminDetail{Page: p}
	if p.PublishedRevisionID != nil {
		var r ContentPageRevision
		if err := s.db.WithContext(ctx).Where("id = ?", *p.PublishedRevisionID).Take(&r).Error; err == nil {
			out.Published = &RevisionSummary{
				RevisionNo: r.RevisionNo, Version: r.Version, Title: r.Title,
				ContentHash: r.ContentHash, PublishedAt: r.PublishedAt, CreatedBy: r.CreatedBy,
			}
			out.HasUnpublishedChanges = !sameContent(&p, &r)
		}
	}
	return out, nil
}

// CreateInput 是创建入参。
type CreateInput struct {
	Slug           string
	Kind           string
	Title          string
	Excerpt        string
	Body           string
	Version        string
	IsPinned       bool
	SortOrder      int
	EffectiveAt    *time.Time
	SeoTitle       string
	SeoDescription string
}

// Create 创建一条草稿。
func (s *Service) Create(ctx context.Context, in CreateInput, actorID int64) (*ContentPage, error) {
	in.Slug = strings.TrimSpace(in.Slug)
	in.Title = strings.TrimSpace(in.Title)
	if err := validateContent(in.Slug, in.Kind, in.Title, in.Body); err != nil {
		return nil, err
	}
	if in.Version = strings.TrimSpace(in.Version); in.Version == "" {
		in.Version = "1.0"
	}
	p := &ContentPage{
		Slug: in.Slug, Kind: in.Kind, Title: in.Title, Excerpt: in.Excerpt, Body: in.Body,
		Status: StatusDraft, IsPinned: in.IsPinned, SortOrder: in.SortOrder,
		Version: in.Version, EffectiveAt: in.EffectiveAt,
		SeoTitle: in.SeoTitle, SeoDescription: in.SeoDescription,
		CreatedBy: actorID, UpdatedBy: actorID,
	}
	if err := s.db.WithContext(ctx).Create(p).Error; err != nil {
		if isUniqueViolation(err) {
			return nil, httpx.Conflict("slug_taken", "该地址已被占用（含已删除的内容，地址不释放）")
		}
		return nil, err
	}
	return p, nil
}

// UpdateInput 是编辑态更新入参。nil 表示不修改该字段。
//
// EffectiveAt 用 *string 表达三态：nil 不修改；空串清除；否则按 RFC3339 解析。
type UpdateInput struct {
	Title           *string
	Excerpt         *string
	Body            *string
	Kind            *string
	Version         *string
	IsPinned        *bool
	SortOrder       *int
	EffectiveAt     *string
	SeoTitle        *string
	SeoDescription  *string
	Slug            *string
	ExpectedUpdated *string
}

// Update 只改编辑态，绝不触碰任何快照。
func (s *Service) Update(ctx context.Context, id int64, in UpdateInput, actorID int64) (*ContentPage, error) {
	if id <= 0 {
		return nil, httpx.BadRequest("invalid_id", "内容编号无效")
	}
	var p ContentPage
	if err := s.db.WithContext(ctx).Where("id = ? AND deleted_at IS NULL", id).Take(&p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("内容不存在")
		}
		return nil, err
	}
	if in.Slug != nil && strings.TrimSpace(*in.Slug) != p.Slug {
		// 允许改 slug 等于允许制造外链死链：公告页会被站内信与公告条长期引用。
		return nil, httpx.Conflict("slug_immutable", "地址创建后不可修改，如需更换请新建内容")
	}
	if in.ExpectedUpdated != nil && strings.TrimSpace(*in.ExpectedUpdated) != "" {
		want, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*in.ExpectedUpdated))
		if err != nil {
			return nil, httpx.Unprocessable("expected_updated_at 格式应为 RFC3339", map[string]any{"expected_updated_at": "格式无效"})
		}
		if want.UTC().UnixMicro() != p.UpdatedAt.UTC().UnixMicro() {
			return nil, httpx.Conflict("stale_write", "内容已被其他人修改，请刷新后重试")
		}
	}

	updates := map[string]any{"updated_by": actorID}
	if in.Title != nil {
		updates["title"] = strings.TrimSpace(*in.Title)
	}
	if in.Excerpt != nil {
		updates["excerpt"] = *in.Excerpt
	}
	if in.Body != nil {
		updates["body"] = *in.Body
	}
	if in.Kind != nil {
		updates["kind"] = *in.Kind
	}
	if in.Version != nil {
		updates["version"] = strings.TrimSpace(*in.Version)
	}
	if in.IsPinned != nil {
		updates["is_pinned"] = *in.IsPinned
	}
	if in.SortOrder != nil {
		updates["sort_order"] = *in.SortOrder
	}
	if in.SeoTitle != nil {
		updates["seo_title"] = *in.SeoTitle
	}
	if in.SeoDescription != nil {
		updates["seo_description"] = *in.SeoDescription
	}
	if in.EffectiveAt != nil {
		if strings.TrimSpace(*in.EffectiveAt) == "" {
			updates["effective_at"] = nil
		} else {
			t, err := time.Parse(time.RFC3339, strings.TrimSpace(*in.EffectiveAt))
			if err != nil {
				return nil, httpx.Unprocessable("effective_at 格式应为 RFC3339", map[string]any{"effective_at": "格式无效"})
			}
			updates["effective_at"] = t
		}
	}

	// 用更新后的完整视图校验，避免「只改 kind 但不合法」这类漏网。
	nextKind := p.Kind
	if v, ok := updates["kind"].(string); ok {
		nextKind = v
	}
	nextTitle := p.Title
	if v, ok := updates["title"].(string); ok {
		nextTitle = v
	}
	nextBody := p.Body
	if v, ok := updates["body"].(string); ok {
		nextBody = v
	}
	if err := validateContent(p.Slug, nextKind, nextTitle, nextBody); err != nil {
		return nil, err
	}

	if err := s.db.WithContext(ctx).Model(&ContentPage{}).
		Where("id = ? AND deleted_at IS NULL", id).Updates(updates).Error; err != nil {
		return nil, err
	}
	var fresh ContentPage
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&fresh).Error; err != nil {
		return nil, err
	}
	return &fresh, nil
}

// SetStatus 执行 unpublish / archive。
//
// publish 不在这里：发布必须生成快照，走 Publish 或 PublishRevision。
// 把「发布」也做成状态位是最容易犯的错——那样线上内容就没有不可变副本。
func (s *Service) SetStatus(ctx context.Context, id int64, action string, actorID int64) (*ContentPage, error) {
	if id <= 0 {
		return nil, httpx.BadRequest("invalid_id", "内容编号无效")
	}
	var next string
	switch action {
	case "unpublish", "archive":
		next = map[string]string{"unpublish": StatusDraft, "archive": StatusArchived}[action]
	default:
		return nil, httpx.Unprocessable("不支持的状态动作，发布请使用发布接口",
			map[string]any{"action": "仅支持 unpublish / archive"})
	}
	var p ContentPage
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(`SELECT * FROM content_pages WHERE id = ? AND deleted_at IS NULL FOR UPDATE`, id).
			Scan(&p).Error; err != nil {
			return err
		}
		if p.ID == 0 {
			return httpx.NotFound("内容不存在")
		}
		if p.Status != StatusPublished {
			return httpx.Conflict("invalid_transition", "只有已发布的内容可以下线或归档")
		}
		// status 与 published_revision_id 必须同时改：CHECK 约束要求二者一致。
		return tx.Model(&ContentPage{}).Where("id = ?", id).Updates(map[string]any{
			"status": next, "published_revision_id": nil, "updated_by": actorID,
		}).Error
	})
	if err != nil {
		return nil, err
	}
	var fresh ContentPage
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&fresh).Error; err != nil {
		return nil, err
	}
	return &fresh, nil
}

// Delete 软删。已发布内容必须先下线，避免线上页面在无人察觉时消失。
func (s *Service) Delete(ctx context.Context, id int64, actorID int64) error {
	if id <= 0 {
		return httpx.BadRequest("invalid_id", "内容编号无效")
	}
	var p ContentPage
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return httpx.NotFound("内容不存在")
		}
		return err
	}
	if p.DeletedAt != nil {
		return httpx.NotFound("内容不存在")
	}
	if p.Status == StatusPublished {
		return httpx.Conflict("must_unpublish_first", "请先下线再删除")
	}
	return s.db.WithContext(ctx).Model(&ContentPage{}).Where("id = ?", id).
		Updates(map[string]any{"deleted_at": time.Now().UTC(), "updated_by": actorID}).Error
}

// Restore 从软删恢复。status 与 published_revision_id 保持删除时的样子。
func (s *Service) Restore(ctx context.Context, id int64, actorID int64) (*ContentPage, error) {
	if id <= 0 {
		return nil, httpx.BadRequest("invalid_id", "内容编号无效")
	}
	res := s.db.WithContext(ctx).Model(&ContentPage{}).
		Where("id = ? AND deleted_at IS NOT NULL", id).
		Updates(map[string]any{"deleted_at": nil, "updated_by": actorID})
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, httpx.NotFound("内容不存在或未被删除")
	}
	var fresh ContentPage
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&fresh).Error; err != nil {
		return nil, err
	}
	return &fresh, nil
}

// Revisions 返回快照列表（不含正文）。
func (s *Service) Revisions(ctx context.Context, id int64) ([]RevisionSummary, error) {
	if id <= 0 {
		return nil, httpx.BadRequest("invalid_id", "内容编号无效")
	}
	items := make([]RevisionSummary, 0, 8)
	err := s.db.WithContext(ctx).Raw(`
		SELECT revision_no, version, title, content_hash, published_at, created_by
		FROM content_page_revisions WHERE page_id = ? ORDER BY revision_no DESC`, id).
		Scan(&items).Error
	if err != nil {
		return nil, err
	}
	return items, nil
}

// Revision 返回单条快照全文，用于回滚前预览。
func (s *Service) Revision(ctx context.Context, id int64, rev int) (*ContentPageRevision, error) {
	if id <= 0 || rev <= 0 {
		return nil, httpx.BadRequest("invalid_id", "编号无效")
	}
	var r ContentPageRevision
	err := s.db.WithContext(ctx).
		Where("page_id = ? AND revision_no = ?", id, rev).Take(&r).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.New(404, "revision_not_found", "该版本不存在", nil)
		}
		return nil, err
	}
	return &r, nil
}

// validateContent 校验创建与编辑共用的字段约束。
func validateContent(slug, kind, title, body string) error {
	details := map[string]any{}
	if !slugPattern.MatchString(slug) || len(slug) > 120 {
		details["slug"] = "只能使用小写字母、数字与连字符，长度不超过 120"
	}
	if kind != KindPage && kind != KindAnnouncement {
		details["kind"] = "只能是 page 或 announcement"
	}
	if title == "" || len([]rune(title)) > 200 {
		details["title"] = "标题必填，且不超过 200 字"
	}
	if len(body) > MaxBodyBytes {
		details["body"] = fmt.Sprintf("正文不能超过 %d KB", MaxBodyBytes/1024)
	}
	if len(details) > 0 {
		return httpx.Unprocessable("内容校验未通过", details)
	}
	return nil
}

// sameContent 判断编辑态是否与快照一致。与 SQL 侧的 hasUnpublishedChanges
// 保持同一字段集，两处不一致会让后台显示「无改动」但发布仍生成新快照。
func sameContent(p *ContentPage, r *ContentPageRevision) bool {
	if p.Title != r.Title || p.Excerpt != r.Excerpt || p.Body != r.Body ||
		p.Version != r.Version || p.IsPinned != r.IsPinned || p.SortOrder != r.SortOrder ||
		p.SeoTitle != r.SeoTitle || p.SeoDescription != r.SeoDescription {
		return false
	}
	switch {
	case p.EffectiveAt == nil && r.EffectiveAt == nil:
		return true
	case p.EffectiveAt == nil || r.EffectiveAt == nil:
		return false
	default:
		return p.EffectiveAt.UTC().Equal(r.EffectiveAt.UTC())
	}
}

// isUniqueViolation 判断是否为唯一约束冲突。
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}
