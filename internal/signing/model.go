// Package signing 是作者签约与作品授权领域层：合同模板、账号级主合同、
// 作品级授权单、双方签署留痕与审计事件流。
//
// 结构与 page 包同构：编辑态（contract_templates）与不可变发布快照
// （contract_template_revisions）分离，合同实例只引用快照。合同一旦签署，
// 条款就以 template_revision_id + body_hash 固化，后台改模板正文不会篡改
// 已生效合同，新签的合同才用新快照。
package signing

import (
	"encoding/json"
	"time"
)

// 模板类型与状态，与 contract_templates 的 CHECK 约束一致。
const (
	TemplateKindAuthorMain = "author_main"
	TemplateKindBookGrant  = "book_grant"

	TemplateStatusDraft     = "draft"
	TemplateStatusPublished = "published"
	TemplateStatusArchived  = "archived"
)

// 账号级主合同状态，与 ck_author_contracts_status 一致。
const (
	ContractDraft               = "draft"
	ContractPendingReview       = "pending_review"
	ContractRejected            = "rejected"
	ContractPendingSign         = "pending_sign"
	ContractPendingPlatformSign = "pending_platform_sign"
	ContractActive              = "active"
	ContractTerminating         = "terminating"
	ContractTerminated          = "terminated"
	ContractExpired             = "expired"
)

// 作品级授权单的取值，与 book_grants 的 CHECK 约束一致。
const (
	GrantPending = "pending"
	GrantActive  = "active"
	GrantRevoked = "revoked"
	GrantExpired = "expired"

	GrantOriginContract = "contract"
	GrantOriginLegacy   = "legacy"

	GrantScopeExclusive    = "exclusive"
	GrantScopeNonExclusive = "non_exclusive"
)

// 签署方与签署方式，与 ck_contract_signatures_* 一致。
const (
	SignerRoleAuthor   = "author"
	SignerRolePlatform = "platform"

	SignMethodSmsOTP   = "sms_otp"
	SignMethodEmailOTP = "email_otp"
	SignMethodPassword = "password"
	SignMethodUpload   = "upload"
)

// ContractTemplate 对应 contract_templates 表（模板编辑态）。
type ContractTemplate struct {
	ID                  int64      `gorm:"column:id;primaryKey" json:"id"`
	TemplateKey         string     `gorm:"column:template_key" json:"template_key"`
	Kind                string     `gorm:"column:kind" json:"kind"`
	Title               string     `gorm:"column:title" json:"title"`
	BodyMD              string     `gorm:"column:body_md" json:"body_md"`
	Status              string     `gorm:"column:status" json:"status"`
	EffectiveAt         *time.Time `gorm:"column:effective_at" json:"effective_at"`
	PublishedRevisionID *int64     `gorm:"column:published_revision_id" json:"published_revision_id"`
	CreatedBy           *int64     `gorm:"column:created_by" json:"created_by"`
	CreatedAt           time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt           time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

func (ContractTemplate) TableName() string { return "contract_templates" }

// ContractTemplateRevision 是不可变的发布快照，对应 contract_template_revisions 表。
//
// hash_schema 是 varchar(32)（当前固定 sha256），与 content_page_revisions 的
// 小整数版本号不同，读取时按字符串承载。
type ContractTemplateRevision struct {
	ID          int64     `gorm:"column:id;primaryKey" json:"id"`
	TemplateID  int64     `gorm:"column:template_id" json:"template_id"`
	RevisionNo  int       `gorm:"column:revision_no" json:"revision_no"`
	BodyMD      string    `gorm:"column:body_md" json:"body_md"`
	ContentHash string    `gorm:"column:content_hash" json:"content_hash"`
	HashSchema  string    `gorm:"column:hash_schema" json:"hash_schema"`
	PublishedAt time.Time `gorm:"column:published_at" json:"published_at"`
	PublishedBy int64     `gorm:"column:published_by" json:"published_by"`
}

func (ContractTemplateRevision) TableName() string { return "contract_template_revisions" }

// AuthorContract 对应 author_contracts 表（账号级主合同实例）。
//
// ContractUUID 由数据库 gen_random_uuid() 生成，写入时必须 Omit，
// 否则会带上空串——那不是合法的 uuid。
type AuthorContract struct {
	ID                 int64           `gorm:"column:id;primaryKey" json:"id"`
	ContractUUID       string          `gorm:"column:contract_uuid" json:"contract_uuid"`
	AuthorID           int64           `gorm:"column:author_id" json:"author_id"`
	TemplateRevisionID int64           `gorm:"column:template_revision_id" json:"template_revision_id"`
	TemplateVersion    int             `gorm:"column:template_version" json:"template_version"`
	BodyHash           string          `gorm:"column:body_hash" json:"body_hash"`
	Status             string          `gorm:"column:status" json:"status"`
	Exclusive          bool            `gorm:"column:exclusive" json:"exclusive"`
	RevenueShareBP     int             `gorm:"column:revenue_share_bp" json:"revenue_share_bp"`
	SettlementCycle    string          `gorm:"column:settlement_cycle" json:"settlement_cycle"`
	MinGuaranteeMinor  int64           `gorm:"column:min_guarantee_minor" json:"min_guarantee_minor"`
	TermsJSON          json.RawMessage `gorm:"column:terms_json;type:jsonb" json:"terms_json"`
	AppliedAt          *time.Time      `gorm:"column:applied_at" json:"applied_at"`
	SignDeadline       *time.Time      `gorm:"column:sign_deadline" json:"sign_deadline"`
	ReviewedBy         *int64          `gorm:"column:reviewed_by" json:"reviewed_by"`
	ReviewedAt         *time.Time      `gorm:"column:reviewed_at" json:"reviewed_at"`
	ReviewNote         string          `gorm:"column:review_note" json:"review_note"`
	EffectiveAt        *time.Time      `gorm:"column:effective_at" json:"effective_at"`
	ExpiresAt          *time.Time      `gorm:"column:expires_at" json:"expires_at"`
	TerminatedAt       *time.Time      `gorm:"column:terminated_at" json:"terminated_at"`
	TerminateReason    string          `gorm:"column:terminate_reason" json:"terminate_reason"`
	CreatedAt          time.Time       `gorm:"column:created_at" json:"created_at"`
	UpdatedAt          time.Time       `gorm:"column:updated_at" json:"updated_at"`
}

func (AuthorContract) TableName() string { return "author_contracts" }

// BookGrant 对应 book_grants 表（作品级授权单）。
//
// ContractID / Scope / RevenueShareBP / ReviewNote 均可空：legacy 回填的存量签约
// 没有合同实例，也不知道独家与否、没有审核记录；分成比例为空表示继承上级主合同。
type BookGrant struct {
	ID             int64           `gorm:"column:id;primaryKey" json:"id"`
	ContractID     *int64          `gorm:"column:contract_id" json:"contract_id"`
	BookID         int64           `gorm:"column:book_id" json:"book_id"`
	Origin         string          `gorm:"column:origin" json:"origin"`
	Scope          *string         `gorm:"column:scope" json:"scope"`
	Channels       json.RawMessage `gorm:"column:channels;type:jsonb" json:"channels"`
	RevenueShareBP *int            `gorm:"column:revenue_share_bp" json:"revenue_share_bp"`
	BuyoutMinor    int64           `gorm:"column:buyout_minor" json:"buyout_minor"`
	Status         string          `gorm:"column:status" json:"status"`
	EffectiveAt    *time.Time      `gorm:"column:effective_at" json:"effective_at"`
	ExpiresAt      *time.Time      `gorm:"column:expires_at" json:"expires_at"`
	RevokedAt      *time.Time      `gorm:"column:revoked_at" json:"revoked_at"`
	ReviewedBy     *int64          `gorm:"column:reviewed_by" json:"reviewed_by"`
	ReviewedAt     *time.Time      `gorm:"column:reviewed_at" json:"reviewed_at"`
	ReviewNote     *string         `gorm:"column:review_note" json:"review_note"`
	CreatedAt      time.Time       `gorm:"column:created_at" json:"created_at"`
	UpdatedAt      time.Time       `gorm:"column:updated_at" json:"updated_at"`
}

func (BookGrant) TableName() string { return "book_grants" }

// ContractSignature 对应 contract_signatures 表（签署留痕，只增不改）。
//
// BodyHash 是签署当时看到的正文哈希：与 author_contracts.body_hash 对不上
// 就说明合同被篡改过，因此写入时一律取合同行上的值，不接受调用方传入。
type ContractSignature struct {
	ID         int64           `gorm:"column:id;primaryKey" json:"id"`
	ContractID int64           `gorm:"column:contract_id" json:"contract_id"`
	SignerID   int64           `gorm:"column:signer_id" json:"signer_id"`
	SignerRole string          `gorm:"column:signer_role" json:"signer_role"`
	Method     string          `gorm:"column:method" json:"method"`
	BodyHash   string          `gorm:"column:body_hash" json:"body_hash"`
	IP         *string         `gorm:"column:ip" json:"-"`
	UA         string          `gorm:"column:ua" json:"ua"`
	Evidence   json.RawMessage `gorm:"column:evidence;type:jsonb" json:"evidence"`
	SignedAt   time.Time       `gorm:"column:signed_at" json:"signed_at"`
}

func (ContractSignature) TableName() string { return "contract_signatures" }

// ContractEvent 对应 contract_events 表（审计事件流，只追加）。
type ContractEvent struct {
	ID         int64           `gorm:"column:id;primaryKey" json:"id"`
	ContractID int64           `gorm:"column:contract_id" json:"contract_id"`
	Event      string          `gorm:"column:event" json:"event"`
	ActorID    int64           `gorm:"column:actor_id" json:"actor_id"`
	ActorRole  string          `gorm:"column:actor_role" json:"actor_role"`
	Note       string          `gorm:"column:note" json:"note"`
	Payload    json.RawMessage `gorm:"column:payload;type:jsonb" json:"payload"`
	CreatedAt  time.Time       `gorm:"column:created_at" json:"created_at"`
}

func (ContractEvent) TableName() string { return "contract_events" }

// ValidTemplateKind 判断模板类型是否合法。
func ValidTemplateKind(v string) bool {
	switch v {
	case TemplateKindAuthorMain, TemplateKindBookGrant:
		return true
	}
	return false
}

// ValidTemplateStatus 判断模板状态是否合法（空串表示不限，供列表筛选）。
func ValidTemplateStatus(v string) bool {
	switch v {
	case "", TemplateStatusDraft, TemplateStatusPublished, TemplateStatusArchived:
		return true
	}
	return false
}

// ValidContractStatus 判断主合同状态是否合法（空串表示不限，供列表筛选）。
func ValidContractStatus(v string) bool {
	switch v {
	case "", ContractDraft, ContractPendingReview, ContractRejected, ContractPendingSign,
		ContractPendingPlatformSign, ContractActive, ContractTerminating,
		ContractTerminated, ContractExpired:
		return true
	}
	return false
}

// ValidGrantStatus 判断授权单状态是否合法（空串表示不限，供列表筛选）。
func ValidGrantStatus(v string) bool {
	switch v {
	case "", GrantPending, GrantActive, GrantRevoked, GrantExpired:
		return true
	}
	return false
}

// ValidGrantScope 判断授权范围是否合法。
//
// 空串不算合法：存量授权的 scope 为空是历史数据（NULL），新写入必须显式声明。
func ValidGrantScope(v string) bool {
	switch v {
	case GrantScopeExclusive, GrantScopeNonExclusive:
		return true
	}
	return false
}

// ValidSignMethod 判断签署方式是否合法。
func ValidSignMethod(v string) bool {
	switch v {
	case SignMethodSmsOTP, SignMethodEmailOTP, SignMethodPassword, SignMethodUpload:
		return true
	}
	return false
}
