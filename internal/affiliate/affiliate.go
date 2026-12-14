// Package affiliate 实现推广归因与佣金。
//
// 模型：
//   - 推广码归属某个推广人；访客通过 ?ref= 带来点击，注册时绑定成永久关系；
//   - 现金订单支付后给推广人记佣金（积分订单不计）；
//   - 佣金即时入账到账本 commission 资产；
//   - 退款时冲正佣金：先从佣金池扣，不足部分记欠款，后续佣金优先抵扣。
package affiliate

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ident"
)

// Relation 对应 affiliate_relations 表。
type Relation struct {
	ID             int64      `gorm:"column:id;primaryKey" json:"id"`
	ReferralCode   string     `gorm:"column:referral_code" json:"referral_code"`
	PromoterID     int64      `gorm:"column:promoter_id" json:"promoter_id"`
	InviteeID      *int64     `gorm:"column:invitee_id" json:"invitee_id,omitempty"`
	FirstTouchAt   time.Time  `gorm:"column:first_touch_at" json:"first_touch_at"`
	BoundAt        *time.Time `gorm:"column:bound_at" json:"bound_at,omitempty"`
	Status         string     `gorm:"column:status" json:"status"`
	RewardStatus   string     `gorm:"column:reward_status" json:"reward_status"`
	RewardedAt     *time.Time `gorm:"column:rewarded_at" json:"rewarded_at,omitempty"`
	RegistrationIP string     `gorm:"column:registration_ip" json:"registration_ip,omitempty"`
	CreatedAt      time.Time  `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Relation) TableName() string { return "affiliate_relations" }

// Commission 对应 commissions 表。
type Commission struct {
	ID                   int64     `gorm:"column:id;primaryKey" json:"id"`
	PromoterID           int64     `gorm:"column:promoter_id" json:"promoter_id"`
	SourceUserID         int64     `gorm:"column:source_user_id" json:"source_user_id"`
	OrderNumber          string    `gorm:"column:order_number" json:"order_number"`
	OrderType            string    `gorm:"column:order_type" json:"order_type"`
	EligibleBaseMinor    int64     `gorm:"column:eligible_base_minor" json:"eligible_base_minor"`
	RatioBp              int       `gorm:"column:ratio_bp" json:"ratio_bp"`
	OriginalAmountMinor  int64     `gorm:"column:original_amount_minor" json:"original_amount_minor"`
	AdjustmentTotalMinor int64     `gorm:"column:adjustment_total_minor" json:"adjustment_total_minor"`
	Status               string    `gorm:"column:status" json:"status"`
	IdempotencyKey       string    `gorm:"column:idempotency_key" json:"idempotency_key"`
	CancelOperationKey   *string   `gorm:"column:cancel_operation_key" json:"-"`
	CancelPayloadHash    *string   `gorm:"column:cancel_payload_hash" json:"-"`
	Note                 string    `gorm:"column:note" json:"note"`
	CreatedAt            time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Commission) TableName() string { return "commissions" }

// Adjustment 对应 commission_adjustments 表。
type Adjustment struct {
	ID          int64     `gorm:"column:id;primaryKey" json:"id"`
	LedgerID    int64     `gorm:"column:ledger_id" json:"ledger_id"`
	PromoterID  int64     `gorm:"column:promoter_id" json:"promoter_id"`
	AmountMinor int64     `gorm:"column:amount_minor" json:"amount_minor"`
	Reason      string    `gorm:"column:reason" json:"reason"`
	SourceKey   string    `gorm:"column:source_key" json:"source_key"`
	OperatorID  int64     `gorm:"column:operator_id" json:"operator_id"`
	Note        string    `gorm:"column:note" json:"note"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Adjustment) TableName() string { return "commission_adjustments" }

// ReferralCode 对应 referral_codes 表。
type ReferralCode struct {
	UserID    int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	Code      string    `gorm:"column:code" json:"code"`
	Status    string    `gorm:"column:status" json:"status"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (ReferralCode) TableName() string { return "referral_codes" }

// 推广码字母表：去掉易混淆的 0/o/1/l/i。
const codeAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"
const codeLength = 8

// ErrInvalidCode 表示推广码无效或已停用。
var ErrInvalidCode = errors.New("invalid_referral_code")

// Service 推广佣金服务。
type Service struct {
	db  *gorm.DB
	log *slog.Logger
}

// NewService 构造推广服务。
func NewService(db *gorm.DB, log *slog.Logger) *Service { return &Service{db: db, log: log} }

// CodeFor 返回用户的推广码，不存在则生成。
func (s *Service) CodeFor(ctx context.Context, userID int64) (string, error) {
	var rc ReferralCode
	err := s.db.WithContext(ctx).Where("user_id = ?", userID).Take(&rc).Error
	if err == nil {
		return rc.Code, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	for i := 0; i < 5; i++ {
		code := randomCode()
		rc = ReferralCode{UserID: userID, Code: code, Status: "active", CreatedAt: time.Now().UTC()}
		if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&rc).Error; err != nil {
			return "", err
		}
		var existing ReferralCode
		if err := s.db.WithContext(ctx).Where("user_id = ?", userID).Take(&existing).Error; err == nil {
			return existing.Code, nil
		}
	}
	return "", httpx.Internal("生成推广码失败")
}

// ResolvePromoter 由推广码反查推广人；无效码返回 ErrInvalidCode。
func (s *Service) ResolvePromoter(ctx context.Context, code string) (int64, error) {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return 0, ErrInvalidCode
	}
	var rc ReferralCode
	if err := s.db.WithContext(ctx).Where("code = ? AND status = 'active'", code).Take(&rc).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, ErrInvalidCode
		}
		return 0, err
	}
	return rc.UserID, nil
}

// BindOnRegister 注册时绑定推广关系（幂等；同一用户只能绑定一次）。
func (s *Service) BindOnRegister(ctx context.Context, inviteeID int64, code, ip string) error {
	promoterID, err := s.ResolvePromoter(ctx, code)
	if err != nil {
		return err
	}
	if promoterID == inviteeID {
		return nil // 自推广不绑定
	}
	now := time.Now().UTC()
	rel := Relation{
		ReferralCode: strings.ToLower(strings.TrimSpace(code)), PromoterID: promoterID,
		InviteeID: &inviteeID, FirstTouchAt: now, BoundAt: &now,
		Status: "bound", RewardStatus: "skipped", RegistrationIP: ip, CreatedAt: now,
	}
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&rel).Error
}

// PromoterOf 返回某用户的推广人（未绑定返回 0）。
func (s *Service) PromoterOf(ctx context.Context, buyerID int64) (int64, error) {
	var rel Relation
	err := s.db.WithContext(ctx).Where("invitee_id = ? AND status = 'bound'", buyerID).Take(&rel).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return rel.PromoterID, nil
}

// RatioFor 返回按推广人会员等级取到的佣金比例（基点 0–10000）。
func RatioFor(promoterVIPLevel int, ratioUser, ratioVIP1, ratioVIP2 int) int {
	switch {
	case promoterVIPLevel >= 2:
		return clampBp(ratioVIP2 * 100)
	case promoterVIPLevel == 1:
		return clampBp(ratioVIP1 * 100)
	}
	return clampBp(ratioUser * 100)
}

func clampBp(v int) int {
	if v < 0 {
		return 0
	}
	if v > 10000 {
		return 10000
	}
	return v
}

func randomCode() string {
	b := make([]byte, codeLength)
	_, _ = rand.Read(b)
	out := make([]byte, codeLength)
	for i, v := range b {
		out[i] = codeAlphabet[int(v)%len(codeAlphabet)]
	}
	return string(out)
}

// IdempotencyKeyFor 生成佣金幂等键（订单 + 类型）。
func IdempotencyKeyFor(orderNumber, orderType string) string {
	return ident.Deterministic("affiliate", orderNumber, orderType)
}
