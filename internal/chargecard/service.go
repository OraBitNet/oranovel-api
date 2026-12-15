// Package chargecard 实现兑换码（充值卡 / 卡密）的批量生成、查询、停用与兑换履约。
//
// 卡号全局唯一，明文卡密只在生成时返回一次，库里只保存卡密 SHA-256 哈希；
// 兑换在单个事务内 CAS 置为已使用，并走账本（coins / points）或会员授予（vip）履约。
package chargecard

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// 卡密类型。
const (
	TypeCoins  = "coins"
	TypePoints = "points"
	TypeVIP    = "vip"
)

// 卡密状态。
const (
	StatusActive   = "active"
	StatusUsed     = "used"
	StatusDisabled = "disabled"
	StatusExpired  = "expired"
)

// Service 兑换码服务。只持数据库与账本，用于兑换后的履约入账。
type Service struct {
	db  *gorm.DB
	led *ledger.Service
}

// NewService 构造兑换码服务。
func NewService(db *gorm.DB, led *ledger.Service) *Service {
	return &Service{db: db, led: led}
}

// ListFilter 后台卡密列表筛选条件。
type ListFilter struct {
	Status   string
	Type     string
	BatchID  string
	Keyword  string
	Page     int
	PageSize int
}

// List 分页列出卡密（后台）。卡密哈希带 json:"-"，不会出现在响应里。
func (s *Service) List(ctx context.Context, f ListFilter) ([]payment.ChargeCard, int64, error) {
	q := s.db.WithContext(ctx).Model(&payment.ChargeCard{})
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if f.Type != "" {
		q = q.Where("type = ?", f.Type)
	}
	if f.BatchID != "" {
		q = q.Where("batch_id = ?", f.BatchID)
	}
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		q = q.Where("card_no ILIKE ?", "%"+kw+"%")
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	page, size := clampPage(f.Page, f.PageSize)
	var rows []payment.ChargeCard
	if err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// Disable 停用一张卡密：只有 active 可以改为 disabled。
//
// used 返回 409（已使用的卡密不能停用），不存在返回 404；disabled / expired
// 保持原状（幂等），不再重复变更。
func (s *Service) Disable(ctx context.Context, id int64) (*payment.ChargeCard, error) {
	var card payment.ChargeCard
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&card).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("卡密不存在")
		}
		return nil, err
	}
	switch card.Status {
	case StatusUsed:
		return nil, httpx.Conflict("card_used", "已使用的卡密不能停用")
	case StatusActive:
		if err := s.db.WithContext(ctx).Model(&payment.ChargeCard{}).
			Where("id = ? AND status = ?", id, StatusActive).
			Update("status", StatusDisabled).Error; err != nil {
			return nil, err
		}
		card.Status = StatusDisabled
	}
	return &card, nil
}

// clampPage 归一化分页参数。
func clampPage(page, size int) (int, int) {
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	return page, size
}

// isUniqueViolation 判断 PostgreSQL 唯一约束冲突。
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}
