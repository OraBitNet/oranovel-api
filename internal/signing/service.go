package signing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// identityVerified 是 identity_applications.status 里「实名已通过」的取值。
// internal/identity 审核通过置 verified（不是 approved），此处必须与其一致。
const identityVerified = "verified"

// blockingContractStatuses 与部分唯一索引 uq_author_contracts_blocking 的
// WHERE 条件逐项一致：这些状态视为「在途或生效」，一个作者同时只能有一份。
var blockingContractStatuses = []string{
	ContractPendingReview, ContractPendingSign, ContractPendingPlatformSign,
	ContractActive, ContractTerminating,
}

const (
	// defaultTermMonths 是 terms_json 未约定期限时的默认合同期（3 年）。
	defaultTermMonths = 36
	// signWindow 是审核通过后作者完成签署的时限。
	signWindow = 7 * 24 * time.Hour
	// sha256Schema 是 contract_template_revisions.hash_schema 的固定取值。
	sha256Schema = "sha256"
	// maxNoteRunes 是审计事件备注的截断长度。
	maxNoteRunes = 500
)

// 审计事件名，写入 contract_events.event。只追加，不覆盖。
const (
	EventSubmitted = "submitted"
	EventWithdrawn = "withdrawn"
	EventApproved  = "approved"
	EventRejected  = "rejected"
	EventSigned    = "signed"
	EventActivated = "activated"
)

// Service 提供签约与授权领域的读写。
type Service struct {
	db     *gorm.DB
	notify Notifier
}

// NewService 构造服务。
func NewService(db *gorm.DB) *Service { return &Service{db: db} }

// WithNotifier 注入站内信能力；返回自身便于链式构造。
func (s *Service) WithNotifier(n Notifier) *Service {
	s.notify = n
	return s
}

// ------------------------------------------------------------------ template

// hashBody 返回模板正文的 SHA-256（小写十六进制）。
//
// 只对正文本身算哈希：合同固化的是「这一版条款」，不是展示字段。
func hashBody(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// PublishTemplate 以模板当前编辑态生成发布快照并切换线上指针。
//
// 同一模板重复发布相同正文（哈希一致）时直接返回已有快照，不堆版本号。
func (s *Service) PublishTemplate(ctx context.Context, templateID, actorID int64) (*ContractTemplateRevision, error) {
	if templateID <= 0 {
		return nil, httpx.BadRequest("invalid_id", "模板编号无效")
	}
	var out ContractTemplateRevision
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var tpl ContractTemplate
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", templateID).Take(&tpl).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return httpx.NotFound("合同模板不存在")
			}
			return err
		}
		// 归档的模板不再发布：归档意味着「这份条款停用」，重新启用应先置回草稿。
		if tpl.Status != TemplateStatusDraft && tpl.Status != TemplateStatusPublished {
			return httpx.Conflict("template_archived", "已归档的模板不能发布")
		}
		h := hashBody(tpl.BodyMD)
		if tpl.PublishedRevisionID != nil {
			var cur ContractTemplateRevision
			if err := tx.Where("id = ?", *tpl.PublishedRevisionID).Take(&cur).Error; err == nil && cur.ContentHash == h {
				out = cur
				return nil
			}
		}
		var maxNo int
		if err := tx.Raw(`SELECT COALESCE(MAX(revision_no), 0) FROM contract_template_revisions WHERE template_id = ?`,
			templateID).Scan(&maxNo).Error; err != nil {
			return err
		}
		now := time.Now().UTC()
		rev := &ContractTemplateRevision{
			TemplateID: templateID, RevisionNo: maxNo + 1, BodyMD: tpl.BodyMD,
			ContentHash: h, HashSchema: sha256Schema, PublishedAt: now, PublishedBy: actorID,
		}
		if err := tx.Create(rev).Error; err != nil {
			return err
		}
		updates := map[string]any{
			"published_revision_id": rev.ID,
			"status":                TemplateStatusPublished,
		}
		// effective_at 一旦定下就不覆盖：它决定「哪一版条款从哪天起可被引用」。
		if tpl.EffectiveAt == nil {
			updates["effective_at"] = now
		}
		if err := tx.Model(&ContractTemplate{}).Where("id = ?", templateID).
			Updates(updates).Error; err != nil {
			return err
		}
		out = *rev
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// freezeTemplate 读取模板的当前发布快照，供合同实例冻结条款。
func freezeTemplate(tx *gorm.DB, templateID int64) (*ContractTemplateRevision, error) {
	if templateID <= 0 {
		return nil, httpx.BadRequest("invalid_template", "合同模板编号无效")
	}
	var tpl ContractTemplate
	if err := tx.Where("id = ?", templateID).Take(&tpl).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("合同模板不存在")
		}
		return nil, err
	}
	if tpl.Status != TemplateStatusPublished || tpl.PublishedRevisionID == nil {
		return nil, httpx.Conflict("template_not_published", "合同模板尚未发布，不能用于签约")
	}
	if tpl.EffectiveAt != nil && tpl.EffectiveAt.After(time.Now().UTC()) {
		return nil, httpx.Conflict("template_not_effective", "合同模板尚未生效")
	}
	var rev ContractTemplateRevision
	if err := tx.Where("id = ?", *tpl.PublishedRevisionID).Take(&rev).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.Conflict("template_not_published", "合同模板尚未发布，不能用于签约")
		}
		return nil, err
	}
	return &rev, nil
}

// ------------------------------------------------------------------ contract

// ApplyInput 是作者提交/重新提交签约申请的入参。
type ApplyInput struct {
	TemplateID        int64
	Exclusive         bool
	RevenueShareBP    int
	SettlementCycle   string
	MinGuaranteeMinor int64
	TermsJSON         []byte
	// BookIDs 只记入事件载荷：主合同是账号级的，作品授权走 ApplyGrant。
	BookIDs []int64
}

// applyTerms 是合同实例要冻结的条款集合。
type applyTerms struct {
	RevisionID        int64
	Version           int
	BodyHash          string
	Exclusive         bool
	RevenueShareBP    int
	SettlementCycle   string
	MinGuaranteeMinor int64
	Terms             json.RawMessage
}

// resolveTerms 校验模板并算出一份合同要固化的条款。
func resolveTerms(tx *gorm.DB, in ApplyInput) (*applyTerms, error) {
	rev, err := freezeTemplate(tx, in.TemplateID)
	if err != nil {
		return nil, err
	}
	cycle := strings.TrimSpace(in.SettlementCycle)
	if cycle == "" {
		cycle = "monthly"
	}
	return &applyTerms{
		RevisionID: rev.ID, Version: rev.RevisionNo, BodyHash: rev.ContentHash,
		Exclusive: in.Exclusive, RevenueShareBP: in.RevenueShareBP,
		SettlementCycle: cycle, MinGuaranteeMinor: in.MinGuaranteeMinor,
		Terms: rawJSON(in.TermsJSON),
	}, nil
}

// validateApply 校验签约申请的结构化字段。
func validateApply(in ApplyInput) error {
	details := map[string]any{}
	if in.TemplateID <= 0 {
		details["template_id"] = "合同模板必填"
	}
	if in.RevenueShareBP < 0 || in.RevenueShareBP > 10000 {
		details["revenue_share_bp"] = "分成基点取值 0-10000"
	}
	if in.MinGuaranteeMinor < 0 {
		details["min_guarantee_minor"] = "不能为负"
	}
	if len(in.SettlementCycle) > 16 {
		details["settlement_cycle"] = "不超过 16 个字符"
	}
	if len(in.TermsJSON) > 0 && !json.Valid(in.TermsJSON) {
		details["terms_json"] = "必须是合法 JSON"
	}
	if len(details) > 0 {
		return httpx.Unprocessable("签约申请校验未通过", details)
	}
	return nil
}

// CreateApplication 提交签约申请：校验签约资格 → 冻结条款 → 落待审核。
func (s *Service) CreateApplication(ctx context.Context, authorID int64, in ApplyInput) (*AuthorContract, error) {
	if authorID <= 0 {
		return nil, httpx.BadRequest("invalid_id", "作者编号无效")
	}
	if err := validateApply(in); err != nil {
		return nil, err
	}
	var out AuthorContract
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := requireSignableAuthor(tx, authorID); err != nil {
			return err
		}
		terms, err := resolveTerms(tx, in)
		if err != nil {
			return err
		}
		var blocking int64
		if err := tx.Raw(`SELECT COUNT(*) FROM author_contracts WHERE author_id = ? AND status IN ?`,
			authorID, blockingContractStatuses).Scan(&blocking).Error; err != nil {
			return err
		}
		if blocking > 0 {
			return httpx.Conflict("contract_exists", "你已有在途或生效的签约合同，无需重复申请")
		}
		now := time.Now().UTC()
		c := &AuthorContract{
			AuthorID: authorID, TemplateRevisionID: terms.RevisionID,
			TemplateVersion: terms.Version, BodyHash: terms.BodyHash,
			Status: ContractPendingReview, Exclusive: terms.Exclusive,
			RevenueShareBP: terms.RevenueShareBP, SettlementCycle: terms.SettlementCycle,
			MinGuaranteeMinor: terms.MinGuaranteeMinor, TermsJSON: terms.Terms,
			AppliedAt: &now,
		}
		// contract_uuid 由 gen_random_uuid() 生成。
		if err := tx.Omit("contract_uuid").Create(c).Error; err != nil {
			if isUniqueViolation(err) {
				return httpx.Conflict("contract_exists", "你已有在途或生效的签约合同，无需重复申请")
			}
			return err
		}
		if err := recordEvent(tx, c.ID, authorID, SignerRoleAuthor, EventSubmitted,
			"提交签约申请", bookIDsPayload(in.BookIDs)); err != nil {
			return err
		}
		return tx.Where("id = ?", c.ID).Take(&out).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Resubmit 重新提交被驳回的申请：复用原记录，条款按最新模板快照重算。
func (s *Service) Resubmit(ctx context.Context, contractID, authorID int64, in ApplyInput) (*AuthorContract, error) {
	if err := validateApply(in); err != nil {
		return nil, err
	}
	var out AuthorContract
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		c, err := lockContract(tx, contractID, authorID)
		if err != nil {
			return err
		}
		if c.Status != ContractRejected {
			return httpx.Conflict("contract_invalid_transition", "只有被驳回的签约申请可以重新提交")
		}
		terms, err := resolveTerms(tx, in)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		// 上一轮的审核结论必须清空：重新提交后合同回到「无人处理过」的状态，
		// 历史结论仍在 contract_events 里。
		if err := tx.Model(&AuthorContract{}).Where("id = ?", contractID).Updates(map[string]any{
			"template_revision_id": terms.RevisionID,
			"template_version":     terms.Version,
			"body_hash":            terms.BodyHash,
			"exclusive":            terms.Exclusive,
			"revenue_share_bp":     terms.RevenueShareBP,
			"settlement_cycle":     terms.SettlementCycle,
			"min_guarantee_minor":  terms.MinGuaranteeMinor,
			"terms_json":           terms.Terms,
			"status":               ContractPendingReview,
			"applied_at":           now,
			"sign_deadline":        nil,
			"reviewed_by":          nil,
			"reviewed_at":          nil,
			"review_note":          "",
		}).Error; err != nil {
			if isUniqueViolation(err) {
				return httpx.Conflict("contract_exists", "你已有在途或生效的签约合同，无需重复申请")
			}
			return err
		}
		if err := recordEvent(tx, contractID, authorID, SignerRoleAuthor, EventSubmitted,
			"重新提交签约申请", bookIDsPayload(in.BookIDs)); err != nil {
			return err
		}
		return tx.Where("id = ?", contractID).Take(&out).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Withdraw 撤回待审核的申请，合同回到草稿。
func (s *Service) Withdraw(ctx context.Context, contractID, authorID int64) (*AuthorContract, error) {
	var out AuthorContract
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		c, err := lockContract(tx, contractID, authorID)
		if err != nil {
			return err
		}
		// 撤回不落状态表：待审核 → 草稿是作者单方面的收回，不属于合同流转。
		if c.Status != ContractPendingReview {
			return httpx.Conflict("contract_invalid_transition", "只有待审核的签约申请可以撤回")
		}
		if err := tx.Model(&AuthorContract{}).Where("id = ?", contractID).
			Update("status", ContractDraft).Error; err != nil {
			return err
		}
		if err := recordEvent(tx, contractID, authorID, SignerRoleAuthor, EventWithdrawn,
			"撤回签约申请", nil); err != nil {
			return err
		}
		return tx.Where("id = ?", contractID).Take(&out).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Review 审核签约申请。通过进入待作者签署，驳回必须给出理由。
func (s *Service) Review(ctx context.Context, contractID, reviewerID int64, approve bool, note string) (*AuthorContract, error) {
	note = strings.TrimSpace(note)
	if !approve && note == "" {
		return nil, httpx.BadRequest("review_note_required", "驳回需要填写审核说明")
	}
	var out AuthorContract
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		c, err := lockContract(tx, contractID, 0)
		if err != nil {
			return err
		}
		next := ContractRejected
		if approve {
			next = ContractPendingSign
		}
		if err := TransitionContract(c.Status, next); err != nil {
			return err
		}
		now := time.Now().UTC()
		updates := map[string]any{
			"status":      next,
			"reviewed_by": reviewerID,
			"reviewed_at": now,
			"review_note": note,
		}
		event := EventRejected
		if approve {
			// 签署时限从审核通过起算，与模板生效无关。
			updates["sign_deadline"] = now.Add(signWindow)
			event = EventApproved
		}
		if err := tx.Model(&AuthorContract{}).Where("id = ?", contractID).
			Updates(updates).Error; err != nil {
			return err
		}
		if err := recordEvent(tx, contractID, reviewerID, SignerRolePlatform, event,
			reviewNoteLabel(approve, note), nil); err != nil {
			return err
		}
		return tx.Where("id = ?", contractID).Take(&out).Error
	})
	if err != nil {
		return nil, err
	}
	if approve {
		s.push(ctx, out.AuthorID, "签约申请已通过审核",
			"请在签署时限内进入作者中心完成电子签署，逾期需要重新申请。")
	} else {
		s.push(ctx, out.AuthorID, "签约申请未通过审核", "审核说明："+note)
	}
	return &out, nil
}

// SignAsAuthor 作者签署：签署记录的正文哈希一律取合同行上的值。
func (s *Service) SignAsAuthor(ctx context.Context, contractID, authorID int64, method string, evidence []byte, ip, ua string) (*AuthorContract, error) {
	method = strings.TrimSpace(method)
	if !ValidSignMethod(method) {
		return nil, httpx.BadRequest("invalid_sign_method", "签署方式无效")
	}
	var out AuthorContract
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		c, err := lockContract(tx, contractID, authorID)
		if err != nil {
			return err
		}
		if err := TransitionContract(c.Status, ContractPendingPlatformSign); err != nil {
			return err
		}
		sig := &ContractSignature{
			ContractID: contractID, SignerID: authorID, SignerRole: SignerRoleAuthor,
			Method: method, BodyHash: c.BodyHash, IP: ipPtr(ip),
			UA: truncateRunes(ua, 512), Evidence: rawJSON(evidence),
			SignedAt: time.Now().UTC(),
		}
		if err := tx.Create(sig).Error; err != nil {
			if isUniqueViolation(err) {
				return httpx.Conflict("already_signed", "你已经签署过该合同")
			}
			return err
		}
		if err := tx.Model(&AuthorContract{}).Where("id = ?", contractID).
			Update("status", ContractPendingPlatformSign).Error; err != nil {
			return err
		}
		if err := recordEvent(tx, contractID, authorID, SignerRoleAuthor, EventSigned,
			"作者完成签署（"+method+"）", nil); err != nil {
			return err
		}
		return tx.Where("id = ?", contractID).Take(&out).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// SignAsPlatform 平台侧签署：必须与作者签署的那版正文完全一致，否则拒签。
//
// note 是平台侧的签署备注（可选），只写入事件备注，不进签署留痕的 evidence：
// 留痕记录的是「谁在什么时间对哪版正文签了字」，备注属于流程说明。
func (s *Service) SignAsPlatform(ctx context.Context, contractID, signerID int64, method, note, ip, ua string) (*AuthorContract, error) {
	method = strings.TrimSpace(method)
	if !ValidSignMethod(method) {
		return nil, httpx.BadRequest("invalid_sign_method", "签署方式无效")
	}
	var out AuthorContract
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		c, err := lockContract(tx, contractID, 0)
		if err != nil {
			return err
		}
		if err := TransitionContract(c.Status, ContractActive); err != nil {
			return err
		}
		var authorSig struct {
			BodyHash string `gorm:"column:body_hash"`
		}
		if err := tx.Raw(`SELECT body_hash FROM contract_signatures WHERE contract_id = ? AND signer_role = ?`,
			contractID, SignerRoleAuthor).Scan(&authorSig).Error; err != nil {
			return err
		}
		if authorSig.BodyHash == "" {
			return httpx.Conflict("author_signature_missing", "作者尚未签署，无法核对正文哈希")
		}
		// 哈希对不上说明合同在双方签署之间被改过，此时绝不能激活。
		if authorSig.BodyHash != c.BodyHash {
			return httpx.Conflict("hash_mismatch", "正文哈希与作者签署时不一致，请重新发起签署")
		}
		now := time.Now().UTC()
		sig := &ContractSignature{
			ContractID: contractID, SignerID: signerID, SignerRole: SignerRolePlatform,
			Method: method, BodyHash: c.BodyHash, IP: ipPtr(ip),
			UA: truncateRunes(ua, 512), SignedAt: now,
		}
		if err := tx.Create(sig).Error; err != nil {
			if isUniqueViolation(err) {
				return httpx.Conflict("already_signed", "平台侧已经签署过该合同")
			}
			return err
		}
		if err := tx.Model(&AuthorContract{}).Where("id = ?", contractID).Updates(map[string]any{
			"status":       ContractActive,
			"effective_at": now,
			"expires_at":   now.AddDate(0, termMonths(c.TermsJSON), 0),
		}).Error; err != nil {
			return err
		}
		noteText := "平台完成签署，合同生效"
		if n := strings.TrimSpace(note); n != "" {
			noteText += "：" + n
		}
		if err := recordEvent(tx, contractID, signerID, SignerRolePlatform, EventActivated,
			noteText, nil); err != nil {
			return err
		}
		return tx.Where("id = ?", contractID).Take(&out).Error
	})
	if err != nil {
		return nil, err
	}
	s.push(ctx, out.AuthorID, "签约合同已生效",
		"双方已完成签署，合同正式生效；你可以为已发表作品申请作品授权。")
	return &out, nil
}

// ------------------------------------------------------------------ grants

// GrantInput 是作者为单本作品申请授权的入参。
type GrantInput struct {
	ContractID     int64
	BookID         int64
	Scope          string
	Channels       []byte
	RevenueShareBP *int
	BuyoutMinor    int64
}

// ApplyGrant 为单本作品申请授权单（需主合同已生效）。
func (s *Service) ApplyGrant(ctx context.Context, authorID int64, in GrantInput) (*BookGrant, error) {
	if authorID <= 0 || in.BookID <= 0 || in.ContractID <= 0 {
		return nil, httpx.BadRequest("invalid_id", "编号无效")
	}
	scope := strings.TrimSpace(in.Scope)
	if !ValidGrantScope(scope) {
		return nil, httpx.BadRequest("invalid_scope", "授权范围只能是 exclusive 或 non_exclusive")
	}
	if in.RevenueShareBP != nil && (*in.RevenueShareBP < 0 || *in.RevenueShareBP > 10000) {
		return nil, httpx.BadRequest("invalid_share", "分成基点取值 0-10000")
	}
	var out BookGrant
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		contract, err := lockContract(tx, in.ContractID, authorID)
		if err != nil {
			return err
		}
		if contract.Status != ContractActive {
			return httpx.Conflict("contract_not_active", "主合同未生效，不能新增作品授权")
		}
		var bookID int64
		if err := tx.Raw(`SELECT id FROM novel_books WHERE id = ? AND author_id = ? AND deleted_at IS NULL`,
			in.BookID, authorID).Scan(&bookID).Error; err != nil {
			return err
		}
		if bookID == 0 {
			return httpx.NotFound("作品不存在")
		}
		var existing []BookGrant
		if err := tx.Where("book_id = ? AND status IN ?", in.BookID,
			[]string{GrantPending, GrantActive}).Order("id DESC").Find(&existing).Error; err != nil {
			return err
		}
		// 非独家换独家等于加码独家性，必须先撤销原授权：直接覆盖会让原授权失去举证。
		for _, g := range existing {
			if g.Status == GrantActive && scope == GrantScopeExclusive &&
				g.Scope != nil && *g.Scope == GrantScopeNonExclusive {
				return httpx.Conflict("exclusive_conflict", "该书已有非独家授权，换签独家需先撤销原授权")
			}
		}
		if len(existing) > 0 {
			return httpx.Conflict("grant_exists", "该书已有在途或生效的授权单")
		}
		g := &BookGrant{
			ContractID: &in.ContractID, BookID: in.BookID, Origin: GrantOriginContract,
			Scope: &scope, Channels: rawJSON(in.Channels), RevenueShareBP: in.RevenueShareBP,
			BuyoutMinor: in.BuyoutMinor, Status: GrantPending,
			// 授权随主合同到期：到期扫描只扫授权单即可，不必回看合同。
			ExpiresAt: contract.ExpiresAt,
		}
		if err := tx.Create(g).Error; err != nil {
			if isUniqueViolation(err) {
				return httpx.Conflict("grant_exists", "该书已有生效授权")
			}
			return err
		}
		return tx.Where("id = ?", g.ID).Take(&out).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ReviewGrant 审核授权单：通过即生效并同步作品的签约标记。
func (s *Service) ReviewGrant(ctx context.Context, grantID, reviewerID int64, approve bool, note string) (*BookGrant, error) {
	var out BookGrant
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		g, err := lockGrant(tx, grantID)
		if err != nil {
			return err
		}
		next := GrantRevoked
		if approve {
			next = GrantActive
		}
		if err := TransitionGrant(g.Status, next); err != nil {
			return err
		}
		now := time.Now().UTC()
		updates := map[string]any{
			"status": next, "reviewed_by": reviewerID, "reviewed_at": now,
			"review_note": strings.TrimSpace(note),
		}
		if approve {
			updates["effective_at"] = now
		} else {
			updates["revoked_at"] = now
		}
		if err := tx.Model(&BookGrant{}).Where("id = ?", grantID).Updates(updates).Error; err != nil {
			if isUniqueViolation(err) {
				return httpx.Conflict("grant_exists", "该书已有生效授权，请先撤销原授权")
			}
			return err
		}
		if approve {
			if err := s.syncBookFlag(ctx, tx, g.BookID); err != nil {
				return err
			}
		}
		return tx.Where("id = ?", grantID).Take(&out).Error
	})
	if err != nil {
		return nil, err
	}
	authorID, bookTitle := s.bookAuthor(ctx, out.BookID)
	if approve {
		s.push(ctx, authorID, "作品授权已生效",
			"《"+bookTitle+"》的签约授权已生效，作品将展示签约角标。")
	} else {
		s.push(ctx, authorID, "作品授权未通过审核",
			"《"+bookTitle+"》的授权申请未通过："+strings.TrimSpace(note))
	}
	return &out, nil
}

// RevokeGrant 撤销授权单（待审核或生效均可），并同步作品的签约标记。
//
// actorID 只用于调用方的权限审计：授权单没有独立事件表，撤销记录落在 review_note 上。
func (s *Service) RevokeGrant(ctx context.Context, grantID, actorID int64, note string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		g, err := lockGrant(tx, grantID)
		if err != nil {
			return err
		}
		if err := TransitionGrant(g.Status, GrantRevoked); err != nil {
			return err
		}
		if err := tx.Model(&BookGrant{}).Where("id = ?", grantID).Updates(map[string]any{
			"status":      GrantRevoked,
			"revoked_at":  time.Now().UTC(),
			"review_note": strings.TrimSpace(note),
		}).Error; err != nil {
			return err
		}
		if err := s.syncBookFlag(ctx, tx, g.BookID); err != nil {
			return err
		}
		return nil
	})
}

// WithdrawGrant 由作者（而非平台）撤回尚未审核的授权单。
//
// 已生效的授权单不能在作者侧撤回：撤销生效授权会改变作品的分成与角标，
// 必须走后台的 RevokeGrant 并留下操作人。这里只允许 pending。
func (s *Service) WithdrawGrant(ctx context.Context, contractID, grantID, authorID int64, note string) (*BookGrant, error) {
	var out BookGrant
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		contract, err := lockContract(tx, contractID, authorID)
		if err != nil {
			return err
		}
		g, err := lockGrant(tx, grantID)
		if err != nil {
			return err
		}
		if g.ContractID == nil || *g.ContractID != contract.ID {
			return httpx.NotFound("授权单不存在")
		}
		if g.Status != GrantPending {
			return httpx.Conflict("grant_not_pending", "只能撤回待审核的授权单")
		}
		if err := TransitionGrant(g.Status, GrantRevoked); err != nil {
			return err
		}
		reason := "作者撤回"
		if extra := strings.TrimSpace(note); extra != "" {
			reason += "：" + extra
		}
		if err := tx.Model(&BookGrant{}).Where("id = ?", grantID).Updates(map[string]any{
			"status": GrantRevoked, "revoked_at": time.Now().UTC(), "review_note": reason,
		}).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", grantID).Take(&out).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// IsVIPContract 判断作品当前是否有生效授权。
func (s *Service) IsVIPContract(ctx context.Context, bookID int64) (bool, error) {
	return activeGrant(s.db.WithContext(ctx), bookID)
}

// ActiveGrant 是导出给其它领域包的派生判定入口。
//
// 只持有 db / tx 的调用方（例如作品删除校验）应当用它在事务内直查授权表，
// 而不是读 novel_books.is_vip_contract 缓存列——缓存列可能落后于授权变更。
func ActiveGrant(db *gorm.DB, bookID int64) (bool, error) {
	return activeGrant(db, bookID)
}

// 作品级签约事件，写进 novel_book_events；命名与 novel 包的生命周期动作一致。
const (
	BookEventGrantActivated = "contract.granted"
	BookEventGrantRevoked   = "contract.revoked"
)

// syncBookFlag 把派生值写回 novel_books.is_vip_contract。
//
// 授权体系的写入点只有这一处：授权单的生效、驳回、撤销后统一调用，读取侧不必自己拼 SQL。
// 标记真正变化时补一条 novel_book_events，作者的作品日志里能看到签约角标的来去。
// 作者与后台的收费设置都不能再写这一列（Task 11 已收口），因此缓存不会被人为覆盖。
func (s *Service) syncBookFlag(ctx context.Context, tx *gorm.DB, bookID int64) error {
	vip, err := activeGrant(tx.WithContext(ctx), bookID)
	if err != nil {
		return err
	}
	var current bool
	if err := tx.WithContext(ctx).Raw(
		`SELECT is_vip_contract FROM novel_books WHERE id = ?`, bookID).Scan(&current).Error; err != nil {
		return err
	}
	if current == vip {
		return nil
	}
	if err := tx.WithContext(ctx).Exec(
		`UPDATE novel_books SET is_vip_contract = ? WHERE id = ?`, vip, bookID).Error; err != nil {
		return err
	}
	action, note := BookEventGrantRevoked, "作品授权已撤销，签约角标移除"
	if vip {
		action, note = BookEventGrantActivated, "作品授权已生效，获得签约角标"
	}
	return tx.WithContext(ctx).Exec(
		`INSERT INTO novel_book_events (book_id, actor_id, action, note) VALUES (?, 0, ?, ?)`,
		bookID, action, note).Error
}

// activeGrant 是「是否有生效授权」的唯一判定：status=active 且未过期。
func activeGrant(db *gorm.DB, bookID int64) (bool, error) {
	var ok bool
	err := db.Raw(`
		SELECT EXISTS(
			SELECT 1 FROM book_grants
			WHERE book_id = ? AND status = ?
			  AND (expires_at IS NULL OR expires_at > now())
		)`, bookID, GrantActive).Scan(&ok).Error
	return ok, err
}

// ------------------------------------------------------------------ query

// GetByID 读取主合同。
func (s *Service) GetByID(ctx context.Context, contractID int64) (*AuthorContract, error) {
	if contractID <= 0 {
		return nil, httpx.BadRequest("invalid_id", "合同编号无效")
	}
	var c AuthorContract
	if err := s.db.WithContext(ctx).Where("id = ?", contractID).Take(&c).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("合同不存在")
		}
		return nil, err
	}
	return &c, nil
}

// ListByAuthor 返回某作者的全部合同（最新在前）。
func (s *Service) ListByAuthor(ctx context.Context, authorID int64) ([]AuthorContract, error) {
	items := make([]AuthorContract, 0, 8)
	err := s.db.WithContext(ctx).Where("author_id = ?", authorID).
		Order("id DESC").Find(&items).Error
	return items, err
}

// ListGrantsByContract 返回某主合同下的授权单。
func (s *Service) ListGrantsByContract(ctx context.Context, contractID int64) ([]BookGrant, error) {
	items := make([]BookGrant, 0, 8)
	err := s.db.WithContext(ctx).Where("contract_id = ?", contractID).
		Order("id DESC").Find(&items).Error
	return items, err
}

// GetGrant 读取单张授权单。
func (s *Service) GetGrant(ctx context.Context, grantID int64) (*BookGrant, error) {
	if grantID <= 0 {
		return nil, httpx.BadRequest("invalid_id", "授权单编号无效")
	}
	var g BookGrant
	if err := s.db.WithContext(ctx).Where("id = ?", grantID).Take(&g).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("授权单不存在")
		}
		return nil, err
	}
	return &g, nil
}

// ReviewFilter 是后台审核列表的筛选条件。
//
// Cursor > 0 时按主键倒序取「id 小于游标」的一页（翻页更稳，不受并发插入影响）；
// 否则用 Page / PageSize 偏移分页。
type ReviewFilter struct {
	Status   string
	Cursor   int64
	Page     int
	PageSize int
}

// ReviewRow 是后台审核列表的一行。
type ReviewRow struct {
	ID                int64      `gorm:"column:id" json:"id"`
	ContractUUID      string     `gorm:"column:contract_uuid" json:"contract_uuid"`
	AuthorID          int64      `gorm:"column:author_id" json:"author_id"`
	AuthorName        string     `gorm:"column:author_name" json:"author_name"`
	TemplateTitle     string     `gorm:"column:template_title" json:"template_title"`
	TemplateVersion   int        `gorm:"column:template_version" json:"template_version"`
	Status            string     `gorm:"column:status" json:"status"`
	Exclusive         bool       `gorm:"column:exclusive" json:"exclusive"`
	RevenueShareBP    int        `gorm:"column:revenue_share_bp" json:"revenue_share_bp"`
	SettlementCycle   string     `gorm:"column:settlement_cycle" json:"settlement_cycle"`
	MinGuaranteeMinor int64      `gorm:"column:min_guarantee_minor" json:"min_guarantee_minor"`
	AppliedAt         *time.Time `gorm:"column:applied_at" json:"applied_at"`
	ReviewedAt        *time.Time `gorm:"column:reviewed_at" json:"reviewed_at"`
	ReviewNote        string     `gorm:"column:review_note" json:"review_note"`
	EffectiveAt       *time.Time `gorm:"column:effective_at" json:"effective_at"`
	ExpiresAt         *time.Time `gorm:"column:expires_at" json:"expires_at"`
	TerminatedAt      *time.Time `gorm:"column:terminated_at" json:"terminated_at"`
	TerminateReason   string     `gorm:"column:terminate_reason" json:"terminate_reason"`
	CreatedAt         time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt         time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

// reviewRowSelect 是审核列表与单行读取共用的投影：模板标题与作者名都在这里拼好。
const reviewRowSelect = `
	SELECT c.id, c.contract_uuid, c.author_id,
	       COALESCE(u.display_name, u.username, '') AS author_name,
	       COALESCE(t.title, '') AS template_title,
	       c.template_version, c.status, c.exclusive, c.revenue_share_bp,
	       c.settlement_cycle, c.min_guarantee_minor,
	       COALESCE(c.review_note, '') AS review_note,
	       COALESCE(c.terminate_reason, '') AS terminate_reason,
	       c.applied_at, c.reviewed_at, c.effective_at, c.expires_at, c.terminated_at,
	       c.created_at, c.updated_at
	FROM author_contracts c
	LEFT JOIN users u ON u.id = c.author_id
	LEFT JOIN contract_template_revisions r ON r.id = c.template_revision_id
	LEFT JOIN contract_templates t ON t.id = r.template_id`

// ListForReview 返回后台审核列表与总数。
func (s *Service) ListForReview(ctx context.Context, f ReviewFilter) ([]ReviewRow, int64, error) {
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
	if status := strings.TrimSpace(f.Status); status != "" {
		if !ValidContractStatus(status) {
			return nil, 0, httpx.BadRequest("invalid_status", "合同状态取值无效")
		}
		conds = append(conds, "c.status = ?")
		args = append(args, status)
	}
	if f.Cursor > 0 {
		conds = append(conds, "c.id < ?")
		args = append(args, f.Cursor)
	}
	where := " WHERE " + strings.Join(conds, " AND ")

	var total int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT COUNT(*) FROM author_contracts c`+where, args...).Scan(&total).Error; err != nil {
		return nil, 0, err
	}

	orderBy := " ORDER BY c.updated_at DESC, c.id DESC"
	listArgs := append(append([]any{}, args...), f.PageSize)
	tail := ""
	if f.Cursor > 0 {
		// 游标分页必须按主键排序，否则「updated_at 相同」会让游标漏行。
		orderBy = " ORDER BY c.id DESC"
	} else {
		tail = " OFFSET ?"
		listArgs = append(listArgs, (f.Page-1)*f.PageSize)
	}

	rows := make([]ReviewRow, 0, f.PageSize)
	err := s.db.WithContext(ctx).Raw(reviewRowSelect+where+orderBy+`
		LIMIT ?`+tail, listArgs...).Scan(&rows).Error
	if err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// GetReviewRow 读取后台审核列表里的一行（作者名、模板标题已拼好）。
func (s *Service) GetReviewRow(ctx context.Context, contractID int64) (*ReviewRow, error) {
	if contractID <= 0 {
		return nil, httpx.BadRequest("invalid_id", "合同编号无效")
	}
	var row ReviewRow
	if err := s.db.WithContext(ctx).Raw(reviewRowSelect+` WHERE c.id = ?`, contractID).
		Scan(&row).Error; err != nil {
		return nil, err
	}
	if row.ID == 0 {
		return nil, httpx.NotFound("合同不存在")
	}
	return &row, nil
}

// ---------------------------------------------------------------- helpers

// lockContract 读取并锁定合同行；authorID > 0 时校验归属。
func lockContract(tx *gorm.DB, contractID, authorID int64) (*AuthorContract, error) {
	if contractID <= 0 {
		return nil, httpx.BadRequest("invalid_id", "合同编号无效")
	}
	var c AuthorContract
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", contractID).Take(&c).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("合同不存在")
		}
		return nil, err
	}
	// 别人的合同一律当不存在：不暴露「该编号存在但不属于你」。
	if authorID > 0 && c.AuthorID != authorID {
		return nil, httpx.NotFound("合同不存在")
	}
	return &c, nil
}

// lockGrant 读取并锁定授权单行。
func lockGrant(tx *gorm.DB, grantID int64) (*BookGrant, error) {
	if grantID <= 0 {
		return nil, httpx.BadRequest("invalid_id", "授权单编号无效")
	}
	var g BookGrant
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", grantID).Take(&g).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("授权单不存在")
		}
		return nil, err
	}
	return &g, nil
}

// requireSignableAuthor 校验签约资格：实名已通过 + 已满 18 周岁。
func requireSignableAuthor(tx *gorm.DB, authorID int64) error {
	var verified bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM identity_applications WHERE user_id = ? AND status = ?)`,
		authorID, identityVerified).Scan(&verified).Error; err != nil {
		return err
	}
	if !verified {
		return httpx.Forbidden("realname_required", "请先完成实名认证再申请签约")
	}
	// birthday 是 date 列，未填写时无法证明成年，与未成年同样处理。
	var profile struct {
		Birthday *time.Time `gorm:"column:birthday"`
	}
	if err := tx.Raw(`SELECT birthday FROM user_profiles WHERE user_id = ?`, authorID).
		Scan(&profile).Error; err != nil {
		return err
	}
	if profile.Birthday == nil {
		return httpx.Forbidden("underage", "请先在个人资料填写出生日期后再申请签约")
	}
	if profile.Birthday.UTC().AddDate(18, 0, 0).After(time.Now().UTC()) {
		return httpx.Forbidden("underage", "签约需年满 18 周岁")
	}
	return nil
}

// recordEvent 追加一条审计事件（作者与后台共用一条时间线）。
func recordEvent(tx *gorm.DB, contractID, actorID int64, actorRole, event, note string, payload []byte) error {
	var pl any
	if len(payload) > 0 {
		pl = string(payload)
	}
	return tx.Exec(`
		INSERT INTO contract_events (contract_id, event, actor_id, actor_role, note, payload)
		VALUES (?, ?, ?, ?, ?, ?)`,
		contractID, event, actorID, actorRole, truncateRunes(note, maxNoteRunes), pl).Error
}

// bookIDsPayload 把作品列表写进事件载荷；没有作品时返回 nil。
func bookIDsPayload(bookIDs []int64) []byte {
	if len(bookIDs) == 0 {
		return nil
	}
	raw, err := json.Marshal(map[string]any{"book_ids": bookIDs})
	if err != nil {
		return nil
	}
	return raw
}

// reviewNoteLabel 把审核结论拼成一句事件备注。
func reviewNoteLabel(approve bool, note string) string {
	if approve {
		if note == "" {
			return "审核通过，等待作者签署"
		}
		return "审核通过，等待作者签署：" + note
	}
	return "审核驳回：" + note
}

// termMonths 从 terms_json 读 term_months；缺失或非法按 3 年。
func termMonths(terms []byte) int {
	if len(terms) == 0 {
		return defaultTermMonths
	}
	var probe struct {
		TermMonths int `json:"term_months"`
	}
	if err := json.Unmarshal(terms, &probe); err != nil || probe.TermMonths <= 0 {
		return defaultTermMonths
	}
	return probe.TermMonths
}

// rawJSON 把可能为空的 JSONB 入参收敛成「有值或 NULL」。
func rawJSON(v []byte) json.RawMessage {
	if len(v) == 0 {
		return nil
	}
	return json.RawMessage(v)
}

// ipPtr 把空串收敛成 NULL，避免 inet 列收到非法地址。
func ipPtr(ip string) *string {
	if v := strings.TrimSpace(ip); v != "" {
		return &v
	}
	return nil
}

// isUniqueViolation 判断是否为唯一约束冲突。
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}

// truncateRunes 按字符截断，避免多字节字符被切出非法 UTF-8。
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
