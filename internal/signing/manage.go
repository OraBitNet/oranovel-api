// 后台合同管理：模板编辑态 CRUD、发布快照查询、合同审核详情。
//
// 与 PublishTemplate（service.go）配合：这里是草稿侧，发布之后的快照不可改。
package signing

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// TemplateInput 是创建/更新模板的入参。
//
// TemplateKey 与 Kind 只在创建时生效：模板键是对外引用（前端按 key 区分场景），
// 类型决定条款结构与合同流转，两者一旦落库都不再改。
type TemplateInput struct {
	TemplateKey string
	Kind        string
	Title       string
	BodyMD      string
	EffectiveAt *time.Time
}

// normalize 去掉首尾空白：模板键与标题的空白没有语义，留着只会出现「同名不同键」。
func (in *TemplateInput) normalize() {
	in.TemplateKey = strings.TrimSpace(in.TemplateKey)
	in.Kind = strings.TrimSpace(in.Kind)
	in.Title = strings.TrimSpace(in.Title)
}

// validateTemplate 校验模板字段，返回逐字段的 422。
func validateTemplate(in TemplateInput) error {
	details := map[string]any{}
	if in.TemplateKey == "" {
		details["template_key"] = "模板键必填"
	} else if len(in.TemplateKey) > 64 {
		details["template_key"] = "不超过 64 个字符"
	}
	if !ValidTemplateKind(in.Kind) {
		details["kind"] = "模板类型只能是 author_main 或 book_grant"
	}
	if in.Title == "" {
		details["title"] = "标题必填"
	} else if len([]rune(in.Title)) > 191 {
		details["title"] = "不超过 191 个字符"
	}
	if strings.TrimSpace(in.BodyMD) == "" {
		details["body_md"] = "条款正文必填"
	}
	if len(details) > 0 {
		return httpx.Unprocessable("合同模板校验未通过", details)
	}
	return nil
}

// TemplateFilter 是后台模板列表的筛选条件。
type TemplateFilter struct {
	Kind     string
	Status   string
	Keyword  string
	Page     int
	PageSize int
}

// TemplateRow 是后台模板列表的一行。
//
// current_revision_no 是「最新快照版本号」，与 published_revision_id 指向的
// 线上版本可能不同：后者才是合同实例真正引用的那一版。
type TemplateRow struct {
	ID                  int64      `gorm:"column:id" json:"id"`
	TemplateKey         string     `gorm:"column:template_key" json:"template_key"`
	Kind                string     `gorm:"column:kind" json:"kind"`
	Title               string     `gorm:"column:title" json:"title"`
	BodyMD              string     `gorm:"column:body_md" json:"body_md"`
	Status              string     `gorm:"column:status" json:"status"`
	PublishedRevisionID *int64     `gorm:"column:published_revision_id" json:"published_revision_id"`
	CurrentRevisionNo   *int       `gorm:"column:current_revision_no" json:"current_revision_no"`
	EffectiveAt         *time.Time `gorm:"column:effective_at" json:"effective_at"`
	CreatedBy           int64      `gorm:"column:created_by" json:"created_by"`
	CreatedAt           time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt           time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

const templateRowSelect = `
	SELECT t.id, t.template_key, t.kind, t.title, t.body_md, t.status,
	       t.published_revision_id,
	       (SELECT MAX(r.revision_no) FROM contract_template_revisions r
	         WHERE r.template_id = t.id) AS current_revision_no,
	       t.effective_at, COALESCE(t.created_by, 0) AS created_by,
	       t.created_at, t.updated_at
	FROM contract_templates t`

// ListTemplates 返回后台模板列表与总数。
func (s *Service) ListTemplates(ctx context.Context, f TemplateFilter) ([]TemplateRow, int64, error) {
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
		if !ValidTemplateKind(kind) {
			return nil, 0, httpx.BadRequest("invalid_kind", "模板类型取值无效")
		}
		conds = append(conds, "t.kind = ?")
		args = append(args, kind)
	}
	if status := strings.TrimSpace(f.Status); status != "" {
		if !ValidTemplateStatus(status) {
			return nil, 0, httpx.BadRequest("invalid_status", "模板状态取值无效")
		}
		conds = append(conds, "t.status = ?")
		args = append(args, status)
	}
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		conds = append(conds, "(t.title ILIKE ? OR t.template_key ILIKE ?)")
		like := "%" + kw + "%"
		args = append(args, like, like)
	}
	where := " WHERE " + strings.Join(conds, " AND ")

	var total int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT COUNT(*) FROM contract_templates t`+where, args...).Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	rows := make([]TemplateRow, 0, f.PageSize)
	listArgs := append(append([]any{}, args...), f.PageSize, (f.Page-1)*f.PageSize)
	if err := s.db.WithContext(ctx).Raw(templateRowSelect+where+
		` ORDER BY t.updated_at DESC, t.id DESC LIMIT ? OFFSET ?`, listArgs...).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// GetTemplate 返回模板编辑态与全部历史快照（最新在前）。
func (s *Service) GetTemplate(ctx context.Context, templateID int64) (*TemplateRow, []ContractTemplateRevision, error) {
	if templateID <= 0 {
		return nil, nil, httpx.BadRequest("invalid_id", "模板编号无效")
	}
	var row TemplateRow
	if err := s.db.WithContext(ctx).Raw(templateRowSelect+` WHERE t.id = ?`, templateID).
		Scan(&row).Error; err != nil {
		return nil, nil, err
	}
	if row.ID == 0 {
		return nil, nil, httpx.NotFound("合同模板不存在")
	}
	revs := make([]ContractTemplateRevision, 0, 4)
	if err := s.db.WithContext(ctx).Where("template_id = ?", templateID).
		Order("revision_no DESC").Find(&revs).Error; err != nil {
		return nil, nil, err
	}
	return &row, revs, nil
}

// CreateTemplate 新建一条草稿模板。
func (s *Service) CreateTemplate(ctx context.Context, in TemplateInput, actorID int64) (*TemplateRow, error) {
	in.normalize()
	if err := validateTemplate(in); err != nil {
		return nil, err
	}
	tpl := &ContractTemplate{
		TemplateKey: in.TemplateKey, Kind: in.Kind, Title: in.Title,
		BodyMD: in.BodyMD, Status: TemplateStatusDraft,
		EffectiveAt: in.EffectiveAt, CreatedBy: &actorID,
	}
	if err := s.db.WithContext(ctx).Create(tpl).Error; err != nil {
		if isUniqueViolation(err) {
			return nil, httpx.Conflict("template_key_exists", "同类型下该模板键已存在")
		}
		return nil, err
	}
	row, _, err := s.GetTemplate(ctx, tpl.ID)
	return row, err
}

// UpdateTemplate 只改编辑态：已发布的合同仍引用旧快照，改动要重新发布才生效。
func (s *Service) UpdateTemplate(ctx context.Context, templateID int64, in TemplateInput, actorID int64) (*TemplateRow, error) {
	if templateID <= 0 {
		return nil, httpx.BadRequest("invalid_id", "模板编号无效")
	}
	in.normalize()
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var tpl ContractTemplate
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", templateID).Take(&tpl).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return httpx.NotFound("合同模板不存在")
			}
			return err
		}
		// 归档意味着条款停用，重新启用应先新建一条模板，而不是复活旧条款。
		if tpl.Status == TemplateStatusArchived {
			return httpx.Conflict("template_archived", "已归档的模板不能编辑")
		}
		in.TemplateKey, in.Kind = tpl.TemplateKey, tpl.Kind
		if err := validateTemplate(in); err != nil {
			return err
		}
		if err := tx.Model(&ContractTemplate{}).Where("id = ?", templateID).Updates(map[string]any{
			"title":        in.Title,
			"body_md":      in.BodyMD,
			"effective_at": in.EffectiveAt,
		}).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	row, _, err := s.GetTemplate(ctx, templateID)
	return row, err
}

// ArchiveTemplate 归档模板：已发布的合同不受影响，但不能再用于新签约。
func (s *Service) ArchiveTemplate(ctx context.Context, templateID, actorID int64) (*TemplateRow, error) {
	if templateID <= 0 {
		return nil, httpx.BadRequest("invalid_id", "模板编号无效")
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var tpl ContractTemplate
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", templateID).Take(&tpl).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return httpx.NotFound("合同模板不存在")
			}
			return err
		}
		if tpl.Status == TemplateStatusArchived {
			return nil
		}
		return tx.Model(&ContractTemplate{}).Where("id = ?", templateID).
			Update("status", TemplateStatusArchived).Error
	})
	if err != nil {
		return nil, err
	}
	row, _, err := s.GetTemplate(ctx, templateID)
	return row, err
}

// ------------------------------------------------------------- review detail

// AdminDetail 是后台合同详情：合同行 + 冻结正文 + 授权单 + 双方签署 + 事件流。
type AdminDetail struct {
	Contract      AuthorContract
	AuthorName    string
	TemplateTitle string
	BodyMD        string
	Grants        []BookGrant
	Signatures    []ContractSignature
	Events        []ContractEvent
}

// GetAdminDetail 读取后台合同详情。
//
// 正文取合同引用的发布快照，不是模板编辑态：后台看到的就是作者签署时的条款。
func (s *Service) GetAdminDetail(ctx context.Context, contractID int64) (*AdminDetail, error) {
	if contractID <= 0 {
		return nil, httpx.BadRequest("invalid_id", "合同编号无效")
	}
	contract, err := s.GetByID(ctx, contractID)
	if err != nil {
		return nil, err
	}
	out := &AdminDetail{Contract: *contract}
	var meta struct {
		AuthorName    string `gorm:"column:author_name"`
		TemplateTitle string `gorm:"column:template_title"`
		BodyMD        string `gorm:"column:body_md"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(u.display_name, u.username, '') AS author_name,
		       COALESCE(t.title, '') AS template_title,
		       COALESCE(r.body_md, '') AS body_md
		FROM author_contracts c
		LEFT JOIN users u ON u.id = c.author_id
		LEFT JOIN contract_template_revisions r ON r.id = c.template_revision_id
		LEFT JOIN contract_templates t ON t.id = r.template_id
		WHERE c.id = ?`, contractID).Scan(&meta).Error; err != nil {
		return nil, err
	}
	out.AuthorName, out.TemplateTitle, out.BodyMD = meta.AuthorName, meta.TemplateTitle, meta.BodyMD
	if out.Grants, err = s.ListGrantsByContract(ctx, contractID); err != nil {
		return nil, err
	}
	sigs := make([]ContractSignature, 0, 2)
	if err := s.db.WithContext(ctx).Where("contract_id = ?", contractID).
		Order("signed_at ASC, id ASC").Find(&sigs).Error; err != nil {
		return nil, err
	}
	out.Signatures = sigs
	events := make([]ContractEvent, 0, 8)
	if err := s.db.WithContext(ctx).Where("contract_id = ?", contractID).
		Order("created_at ASC, id ASC").Find(&events).Error; err != nil {
		return nil, err
	}
	out.Events = events
	return out, nil
}

// GrantFilter 是后台授权单列表的筛选条件。
type GrantFilter struct {
	Status   string
	Keyword  string // 作品标题、作者名或合同编号
	Page     int
	PageSize int
}

// GrantRow 是后台授权单列表行：授权单 + 作品与作者信息。
type GrantRow struct {
	BookGrant
	BookTitle      string `json:"book_title"`
	BookAuthorID   int64  `json:"book_author_id"`
	BookAuthorName string `json:"book_author_name"`
	ContractUUID   string `json:"contract_uuid"`
}

const grantRowFrom = `
	FROM book_grants g
	LEFT JOIN novel_books b ON b.id = g.book_id
	LEFT JOIN users u ON u.id = b.author_id
	LEFT JOIN author_contracts c ON c.id = g.contract_id`

// ListGrants 分页查询授权单，供后台「作品授权」页审核与撤销。
func (s *Service) ListGrants(ctx context.Context, f GrantFilter) ([]GrantRow, int64, error) {
	if f.Page <= 0 {
		f.Page = 1
	}
	if f.PageSize <= 0 || f.PageSize > 100 {
		f.PageSize = 20
	}
	where := "1 = 1"
	args := make([]any, 0, 8)
	if status := strings.TrimSpace(f.Status); status != "" {
		where += " AND g.status = ?"
		args = append(args, status)
	}
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		like := "%" + kw + "%"
		where += " AND (b.title ILIKE ? OR u.username ILIKE ? OR u.display_name ILIKE ? OR c.contract_uuid::text ILIKE ?)"
		args = append(args, like, like, like, like)
	}

	var total int64
	if err := s.db.WithContext(ctx).Raw(`SELECT COUNT(*)`+grantRowFrom+` WHERE `+where, args...).
		Scan(&total).Error; err != nil {
		return nil, 0, err
	}

	items := make([]GrantRow, 0, f.PageSize)
	query := `SELECT g.*, COALESCE(b.title, '') AS book_title,
			COALESCE(b.author_id, 0) AS book_author_id,
			COALESCE(u.display_name, u.username, '') AS book_author_name,
			COALESCE(c.contract_uuid::text, '') AS contract_uuid` + grantRowFrom + `
		WHERE ` + where + `
		ORDER BY g.id DESC
		LIMIT ? OFFSET ?`
	args = append(args, f.PageSize, (f.Page-1)*f.PageSize)
	if err := s.db.WithContext(ctx).Raw(query, args...).Scan(&items).Error; err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// PublishedTemplate 是模板当前发布版本的快照投影，供前台公示页只读展示。
type PublishedTemplate struct {
	TemplateID  int64      `json:"template_id"`
	TemplateKey string     `json:"template_key"`
	Title       string     `json:"title"`
	RevisionNo  int        `json:"revision_no"`
	BodyMD      string     `json:"body_md"`
	ContentHash string     `json:"content_hash"`
	PublishedAt time.Time  `json:"published_at"`
	EffectiveAt *time.Time `json:"effective_at"`
}

// LatestPublishedTemplate 读取某一类型模板最近发布的快照。
//
// 只走 published_revision_id，草稿态正文永远不会被公示页读到。
func (s *Service) LatestPublishedTemplate(ctx context.Context, kind string) (*PublishedTemplate, error) {
	if !ValidTemplateKind(kind) {
		return nil, httpx.BadRequest("invalid_kind", "模板类型无效")
	}
	var out PublishedTemplate
	if err := s.db.WithContext(ctx).Raw(`
		SELECT t.id AS template_id, t.template_key, t.title, t.effective_at,
		       r.revision_no, r.body_md, r.content_hash, r.published_at
		FROM contract_templates t
		JOIN contract_template_revisions r ON r.id = t.published_revision_id
		WHERE t.kind = ? AND t.status = ?
		ORDER BY r.published_at DESC, r.id DESC
		LIMIT 1`, kind, TemplateStatusPublished).Scan(&out).Error; err != nil {
		return nil, err
	}
	if out.TemplateID == 0 {
		return nil, httpx.NotFound("暂未发布该类合同模板")
	}
	return &out, nil
}
