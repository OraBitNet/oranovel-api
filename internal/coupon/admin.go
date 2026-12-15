package coupon

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// ListFilter 后台券列表筛选条件。
type ListFilter struct {
	Keyword  string
	Status   string
	Page     int
	PageSize int
}

// CouponInput 后台新建 / 编辑入参。字段与前端约定为 snake_case。
type CouponInput struct {
	Title            string         `json:"title"`
	Code             string         `json:"code"`
	Description      string         `json:"description"`
	Type             string         `json:"type"`
	Value            int64          `json:"value"`
	MinAmountMinor   int64          `json:"min_amount_minor"`
	MaxDiscountMinor int64          `json:"max_discount_minor"`
	UsageLimit       int            `json:"usage_limit"`
	PerUserLimit     int            `json:"per_user_limit"`
	ProductScope     map[string]any `json:"product_scope"`
	Status           string         `json:"status"`
	ExpiresAt        *time.Time     `json:"expires_at"`
}

// normalizeForCreate 校验并归一化新建入参。空券码自动生成 8-12 位大写。
func (in *CouponInput) normalizeForCreate() error {
	in.Title = strings.TrimSpace(in.Title)
	in.Code = normalizeCode(in.Code)
	in.Description = strings.TrimSpace(in.Description)
	if in.Title == "" {
		return httpx.BadRequest("invalid_coupon", "标题不能为空")
	}
	if in.Code == "" {
		code, err := generateCode(10)
		if err != nil {
			return httpx.Internal("生成券码失败")
		}
		in.Code = code
	}
	if !validCode(in.Code) {
		return httpx.BadRequest("invalid_coupon", "券码需为 3-60 位字母、数字、下划线或短横线")
	}
	switch in.Type {
	case payment.TypeFixed:
		if in.Value <= 0 {
			return httpx.BadRequest("invalid_coupon", "固定金额必须大于 0")
		}
	case payment.TypePercent:
		if in.Value < 1 || in.Value > 100 {
			return httpx.BadRequest("invalid_coupon", "折扣百分比需在 1-100 之间")
		}
	default:
		return httpx.BadRequest("invalid_coupon", "券类型必须为 fixed 或 percent")
	}
	if in.MinAmountMinor < 0 || in.MaxDiscountMinor < 0 || in.UsageLimit < 0 || in.PerUserLimit < 0 {
		return httpx.BadRequest("invalid_coupon", "金额与次数限制不能为负")
	}
	if in.UsageLimit > 0 && in.PerUserLimit > in.UsageLimit {
		return httpx.BadRequest("invalid_coupon", "单用户次数不能大于总使用次数")
	}
	if in.Status == "" {
		in.Status = payment.StatusActive
	}
	if in.Status != payment.StatusActive && in.Status != payment.StatusDisabled {
		return httpx.BadRequest("invalid_coupon", "券状态无效")
	}
	if in.ProductScope == nil {
		in.ProductScope = map[string]any{}
	}
	return nil
}

// Create 新建优惠券。自动生成的券码冲突时重试。
func (s *Service) Create(ctx context.Context, in CouponInput, createdBy int64) (*payment.Coupon, error) {
	auto := strings.TrimSpace(in.Code) == ""
	if err := in.normalizeForCreate(); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	c := &payment.Coupon{
		Code: in.Code, Title: in.Title, Description: in.Description,
		Type: in.Type, Value: in.Value, MinAmountMinor: in.MinAmountMinor,
		MaxDiscountMinor: in.MaxDiscountMinor, UsageLimit: in.UsageLimit,
		UsedCount: 0, PerUserLimit: in.PerUserLimit,
		ProductScope: payment.JSONMap(in.ProductScope), Status: in.Status,
		ExpiresAt: in.ExpiresAt, CreatedBy: createdBy, CreatedAt: now, UpdatedAt: now,
	}
	for attempt := 0; attempt < 5; attempt++ {
		if err := s.db.WithContext(ctx).Create(c).Error; err != nil {
			if isUniqueViolation(err) {
				if auto {
					code, gerr := generateCode(10)
					if gerr != nil {
						return nil, httpx.Internal("生成券码失败")
					}
					c.Code = code
					c.ID = 0
					continue
				}
				return nil, httpx.Conflict("coupon_code_exists", "券码已存在，请更换")
			}
			return nil, err
		}
		return c, nil
	}
	return nil, httpx.Internal("生成券码失败")
}

// Update 编辑优惠券。已有核销记录时只允许改标题、描述、状态与有效期。
func (s *Service) Update(ctx context.Context, id int64, in CouponInput) (*payment.Coupon, error) {
	var c payment.Coupon
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&c).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("优惠券不存在")
		}
		return nil, err
	}
	now := time.Now().UTC()
	if c.UsedCount > 0 {
		in.Title = strings.TrimSpace(in.Title)
		if in.Title == "" {
			return nil, httpx.BadRequest("invalid_coupon", "标题不能为空")
		}
		status := in.Status
		if status == "" {
			status = c.Status
		}
		if status != payment.StatusActive && status != payment.StatusDisabled {
			return nil, httpx.BadRequest("invalid_coupon", "券状态无效")
		}
		updates := map[string]any{
			"title": in.Title, "description": strings.TrimSpace(in.Description),
			"status": status, "expires_at": in.ExpiresAt, "updated_at": now,
		}
		if err := s.db.WithContext(ctx).Model(&payment.Coupon{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			return nil, err
		}
		if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&c).Error; err != nil {
			return nil, err
		}
		return &c, nil
	}
	// 未使用：允许全量修改（含券码、类型、面额、门槛、范围）。
	if strings.TrimSpace(in.Code) != "" {
		in.Code = normalizeCode(in.Code)
	} else {
		in.Code = c.Code
	}
	if err := in.normalizeForCreate(); err != nil {
		return nil, err
	}
	updates := map[string]any{
		"code": in.Code, "title": in.Title, "description": in.Description,
		"type": in.Type, "value": in.Value, "min_amount_minor": in.MinAmountMinor,
		"max_discount_minor": in.MaxDiscountMinor, "usage_limit": in.UsageLimit,
		"per_user_limit": in.PerUserLimit, "product_scope": payment.JSONMap(in.ProductScope),
		"status": in.Status, "expires_at": in.ExpiresAt, "updated_at": now,
	}
	if err := s.db.WithContext(ctx).Model(&payment.Coupon{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		if isUniqueViolation(err) {
			return nil, httpx.Conflict("coupon_code_exists", "券码已存在，请更换")
		}
		return nil, err
	}
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&c).Error; err != nil {
		return nil, err
	}
	return &c, nil
}

// SetStatus 切换券状态（启用 / 停用）。
func (s *Service) SetStatus(ctx context.Context, id int64, status string) (*payment.Coupon, error) {
	if status != payment.StatusActive && status != payment.StatusDisabled {
		return nil, httpx.BadRequest("invalid_status", "券状态无效")
	}
	if err := s.db.WithContext(ctx).Model(&payment.Coupon{}).Where("id = ?", id).
		Updates(map[string]any{"status": status, "updated_at": time.Now().UTC()}).Error; err != nil {
		return nil, err
	}
	var c payment.Coupon
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&c).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("优惠券不存在")
		}
		return nil, err
	}
	return &c, nil
}

// Delete 删除优惠券。已有核销记录时拒绝。
func (s *Service) Delete(ctx context.Context, id int64) error {
	var c payment.Coupon
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&c).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return httpx.NotFound("优惠券不存在")
		}
		return err
	}
	if c.UsedCount > 0 {
		return httpx.Conflict("coupon_in_use", "已有使用记录，不能删除")
	}
	return s.db.WithContext(ctx).Delete(&payment.Coupon{}, id).Error
}

// List 分页列出优惠券（后台）。
func (s *Service) List(ctx context.Context, f ListFilter) ([]payment.Coupon, int64, error) {
	q := s.db.WithContext(ctx).Model(&payment.Coupon{})
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("code ILIKE ? OR title ILIKE ?", like, like)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	page, size := clampPage(f.Page, f.PageSize)
	var rows []payment.Coupon
	if err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// Usages 分页列出某张券的核销记录（后台）。
func (s *Service) Usages(ctx context.Context, couponID int64, page, pageSize int) ([]payment.CouponUsage, int64, error) {
	q := s.db.WithContext(ctx).Model(&payment.CouponUsage{}).Where("coupon_id = ?", couponID)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	page, size := clampPage(page, pageSize)
	var rows []payment.CouponUsage
	if err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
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

// validCode 校验券码字符集与长度（3-60 位字母数字-_）。
func validCode(code string) bool {
	if len(code) < 3 || len(code) > 60 {
		return false
	}
	for _, r := range code {
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// codeAlphabet 去掉了易混淆的字符（0/O/1/I），便于人工抄写。
const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// generateCode 生成指定长度的随机大写券码。
func generateCode(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = codeAlphabet[int(b[i])%len(codeAlphabet)]
	}
	return string(b), nil
}

// isUniqueViolation 判断 PostgreSQL 唯一约束冲突。
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}
