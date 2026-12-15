// Package membership 实现 VIP 会员套餐、购买与等级判定。
//
// 会员是「全站资源折扣 / 权限」这一形态；V2 的周期订阅（internal/module/knowledge）
// 是另一种并行的形态，二者不合并：同时持有时访问判定取并集，定价不叠加折扣。
//
// 本包是 VIP 等级的唯一权威实现：此前 6 处重复的裸 SQL 全部改为调用 Level。
package membership

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ident"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/vip"
)

// Plan 对应 membership_plans 表。
type Plan struct {
	ID                 int64     `gorm:"column:id;primaryKey" json:"id"`
	Level              int16     `gorm:"column:level" json:"level"`
	Name               string    `gorm:"column:name" json:"name"`
	PriceMinor         int64     `gorm:"column:price_minor" json:"price_minor"`
	OriginalPriceMinor int64     `gorm:"column:original_price_minor" json:"original_price_minor"`
	DurationDays       int       `gorm:"column:duration_days" json:"duration_days"`
	Permanent          bool      `gorm:"column:permanent" json:"permanent"`
	Tag                string    `gorm:"column:tag" json:"tag"`
	TagClass           string    `gorm:"column:tag_class" json:"tag_class"`
	EquityHTML         string    `gorm:"column:equity_html" json:"equity_html"`
	Icon               string    `gorm:"column:icon" json:"icon"`
	Sort               int       `gorm:"column:sort" json:"sort"`
	Status             string    `gorm:"column:status" json:"status"`
	CreatedAt          time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Plan) TableName() string { return "membership_plans" }

// Snapshot 是用户会员状态快照。
type Snapshot struct {
	Level         int16      `json:"level"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	BaseLevel     int16      `json:"base_level"`
	BaseExpiresAt *time.Time `json:"base_expires_at,omitempty"`
}

// Service 会员业务。
type Service struct {
	db     *gorm.DB
	led    *ledger.Service
	orders *payment.Service
	loc    *time.Location
}

// NewService 构造会员服务。
func NewService(db *gorm.DB, led *ledger.Service, orders *payment.Service, loc *time.Location) *Service {
	return &Service{db: db, led: led, orders: orders, loc: loc}
}

// Level 返回用户当前有效会员等级；未开通或已过期返回 0。
//
// 这是全站唯一实现：所有需要 VIP 等级的地方都应调用它。
func (s *Service) Level(ctx context.Context, userID int64) int {
	if s == nil {
		return 0
	}
	return vip.Level(ctx, s.db, userID)
}

// Snapshot 读取用户会员快照（含 base 层级，用于降级/恢复）。
func (s *Service) Snapshot(ctx context.Context, userID int64) (Snapshot, error) {
	var row struct {
		Level         int16
		StartedAt     *time.Time
		ExpiresAt     *time.Time
		BaseLevel     int16
		BaseExpiresAt *time.Time
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT level, started_at, expires_at, base_level, base_expires_at
		FROM user_memberships WHERE user_id = ?`, userID).Scan(&row).Error
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{
		Level: row.Level, StartedAt: row.StartedAt, ExpiresAt: row.ExpiresAt,
		BaseLevel: row.BaseLevel, BaseExpiresAt: row.BaseExpiresAt,
	}, nil
}

// Plans 返回启用中的套餐。
func (s *Service) Plans(ctx context.Context) ([]Plan, error) {
	var items []Plan
	err := s.db.WithContext(ctx).Where("status = 'active'").
		Order("sort ASC, level ASC, id ASC").Find(&items).Error
	return items, err
}

// AllPlans 返回全部套餐（后台）。
func (s *Service) AllPlans(ctx context.Context) ([]Plan, error) {
	var items []Plan
	err := s.db.WithContext(ctx).Order("sort ASC, level ASC, id ASC").Find(&items).Error
	return items, err
}

// Plan 读取单个套餐。
func (s *Service) Plan(ctx context.Context, id int64) (*Plan, error) {
	var p Plan
	err := s.db.WithContext(ctx).Take(&p, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, httpx.NotFound("套餐不存在")
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// PlanInput 是套餐写入参数。
type PlanInput struct {
	Level              int16  `json:"level"`
	Name               string `json:"name"`
	PriceMinor         int64  `json:"price_minor"`
	OriginalPriceMinor int64  `json:"original_price_minor"`
	DurationDays       int    `json:"duration_days"`
	Permanent          bool   `json:"permanent"`
	Tag                string `json:"tag"`
	TagClass           string `json:"tag_class"`
	EquityHTML         string `json:"equity_html"`
	Icon               string `json:"icon"`
	Sort               int    `json:"sort"`
	Status             string `json:"status"`
}

func (in *PlanInput) validate() error {
	if in.Level != 1 && in.Level != 2 {
		return httpx.BadRequest("invalid_level", "会员档位只能是 1 或 2")
	}
	if in.Name == "" {
		return httpx.BadRequest("missing_name", "套餐名称不能为空")
	}
	if in.PriceMinor < 0 || in.OriginalPriceMinor < 0 {
		return httpx.BadRequest("invalid_price", "价格不能为负")
	}
	if in.DurationDays < 0 {
		return httpx.BadRequest("invalid_duration", "时长不能为负")
	}
	if !in.Permanent && in.DurationDays == 0 {
		return httpx.BadRequest("invalid_duration", "非永久会员必须设置有效天数")
	}
	if in.Status == "" {
		in.Status = "active"
	}
	if in.Status != "active" && in.Status != "disabled" {
		return httpx.BadRequest("invalid_status", "状态无效")
	}
	return nil
}

// CreatePlan 新建套餐。
func (s *Service) CreatePlan(ctx context.Context, in PlanInput) (*Plan, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	p := &Plan{
		Level: in.Level, Name: in.Name, PriceMinor: in.PriceMinor,
		OriginalPriceMinor: in.OriginalPriceMinor, DurationDays: in.DurationDays,
		Permanent: in.Permanent, Tag: in.Tag, TagClass: in.TagClass,
		EquityHTML: in.EquityHTML, Icon: in.Icon, Sort: in.Sort, Status: in.Status,
		CreatedAt: time.Now().UTC(),
	}
	if err := s.db.WithContext(ctx).Create(p).Error; err != nil {
		return nil, err
	}
	return p, nil
}

// UpdatePlan 更新套餐。
func (s *Service) UpdatePlan(ctx context.Context, id int64, in PlanInput) (*Plan, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	if _, err := s.Plan(ctx, id); err != nil {
		return nil, err
	}
	err := s.db.WithContext(ctx).Model(&Plan{}).Where("id = ?", id).Updates(map[string]any{
		"level": in.Level, "name": in.Name, "price_minor": in.PriceMinor,
		"original_price_minor": in.OriginalPriceMinor, "duration_days": in.DurationDays,
		"permanent": in.Permanent, "tag": in.Tag, "tag_class": in.TagClass,
		"equity_html": in.EquityHTML, "icon": in.Icon, "sort": in.Sort, "status": in.Status,
	}).Error
	if err != nil {
		return nil, err
	}
	return s.Plan(ctx, id)
}

// DeletePlan 删除套餐（历史订单与会员事件不受影响）。
func (s *Service) DeletePlan(ctx context.Context, id int64) error {
	return s.db.WithContext(ctx).Delete(&Plan{}, id).Error
}

// Reorder 按给定 id 顺序重写 sort（0 起），用于后台拖拽排序。
//
// 整体在一个事务里写，避免中途失败留下半截顺序；只更新 sort，不动其它字段。
func (s *Service) Reorder(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return httpx.BadRequest("invalid_payload", "排序列表为空")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for index, id := range ids {
			if err := tx.Model(&Plan{}).Where("id = ?", id).Update("sort", index).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// Grant 在事务内授予/延长会员。
//
// 语义与 V1 的 MembershipExpire 任务一致：当前等级高于 base 层级时，
// 把原状态存入 base_level/base_expires_at，便于到期后回落。
func Grant(tx *gorm.DB, userID int64, level int, days int, permanent bool, operation, source, reason string) error {
	if userID <= 0 || level <= 0 {
		return httpx.BadRequest("invalid_grant", "会员授予参数无效")
	}
	now := time.Now().UTC()
	var cur struct {
		Level         int16
		ExpiresAt     *time.Time
		BaseLevel     int16
		BaseExpiresAt *time.Time
	}
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Raw("SELECT level, expires_at, base_level, base_expires_at FROM user_memberships WHERE user_id = ?", userID).
		Scan(&cur).Error
	if err != nil {
		return err
	}

	// 计算新等级与新到期时间：同一等级顺延；更高等级重新起算；更低等级不降级。
	newLevel := int(cur.Level)
	newExpiry := cur.ExpiresAt
	baseLevel := cur.BaseLevel
	baseExpiry := cur.BaseExpiresAt
	if level > newLevel {
		// 降级目标：把当前有效状态冻结为 base。
		if cur.Level > 0 && cur.ExpiresAt != nil && cur.ExpiresAt.After(now) {
			baseLevel, baseExpiry = cur.Level, cur.ExpiresAt
		}
		newLevel = level
		newExpiry = nextExpiry(now, days, permanent)
	} else {
		// 同等级：从当前到期时间顺延（已过期则从现在起算）。
		start := now
		if newExpiry != nil && newExpiry.After(now) {
			start = *newExpiry
		}
		newExpiry = nextExpiry(start, days, permanent)
	}

	before := Snapshot{Level: cur.Level, ExpiresAt: cur.ExpiresAt, BaseLevel: cur.BaseLevel, BaseExpiresAt: cur.BaseExpiresAt}
	after := Snapshot{Level: int16(newLevel), StartedAt: &now, ExpiresAt: newExpiry, BaseLevel: baseLevel, BaseExpiresAt: baseExpiry}

	err = tx.Exec(`
		INSERT INTO user_memberships (user_id, level, started_at, expires_at, base_level, base_expires_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, now())
		ON CONFLICT (user_id) DO UPDATE SET
			level = EXCLUDED.level, started_at = COALESCE(user_memberships.started_at, EXCLUDED.started_at),
			expires_at = EXCLUDED.expires_at, base_level = EXCLUDED.base_level,
			base_expires_at = EXCLUDED.base_expires_at, updated_at = now()`,
		userID, newLevel, now, newExpiry, baseLevel, baseExpiry).Error
	if err != nil {
		return err
	}
	return tx.Exec(`
		INSERT INTO membership_events
			(user_id, actor_id, operation, source, reason, before_json, after_json, status, created_at, completed_at)
		VALUES (?, 0, ?, ?, ?, ?, ?, 'completed', now(), now())`,
		userID, operation, source, truncate(reason, 255),
		snapshotJSON(before), snapshotJSON(after)).Error
}

// Revoke 取消会员（退款/后台操作）。
func Revoke(tx *gorm.DB, userID int64, operation, source, reason string) error {
	var cur struct {
		Level         int16
		ExpiresAt     *time.Time
		BaseLevel     int16
		BaseExpiresAt *time.Time
	}
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Raw("SELECT level, expires_at, base_level, base_expires_at FROM user_memberships WHERE user_id = ?", userID).
		Scan(&cur).Error; err != nil {
		return err
	}
	if cur.Level == 0 && cur.ExpiresAt == nil {
		return nil // 本来就无会员，幂等
	}
	now := time.Now().UTC()
	before := Snapshot{Level: cur.Level, ExpiresAt: cur.ExpiresAt, BaseLevel: cur.BaseLevel, BaseExpiresAt: cur.BaseExpiresAt}
	// 回落到 base（若有且未过期），否则清零。
	level, expiry := int16(0), (*time.Time)(nil)
	if cur.BaseLevel > 0 && (cur.BaseExpiresAt == nil || cur.BaseExpiresAt.After(now)) {
		level, expiry = cur.BaseLevel, cur.BaseExpiresAt
	}
	after := Snapshot{Level: level, ExpiresAt: expiry}
	if err := tx.Exec(`
		UPDATE user_memberships SET level = ?, expires_at = ?, started_at = ?,
			base_level = 0, base_expires_at = NULL, updated_at = now()
		WHERE user_id = ?`, level, expiry, now, userID).Error; err != nil {
		return err
	}
	return tx.Exec(`
		INSERT INTO membership_events
			(user_id, actor_id, operation, source, reason, before_json, after_json, status, created_at, completed_at)
		VALUES (?, 0, ?, ?, ?, ?, ?, 'completed', now(), now())`,
		userID, operation, source, truncate(reason, 255),
		snapshotJSON(before), snapshotJSON(after)).Error
}

// BuyResult 会员购买结果。
type BuyResult struct {
	Order      *payment.Order
	Replayed   bool
	Paid       bool
	PaymentURL string
	Message    string
}

// Buy 购买会员套餐。余额/积分同步完成；外部网关建单等回调。
//
// 不带优惠券的旧签名保留给既有调用方；带券购买走 BuyWithCoupon。
func (s *Service) Buy(ctx context.Context, userID, planID int64, method, requestKey string, gw payment.Gateway) (*BuyResult, error) {
	return s.BuyWithCoupon(ctx, userID, planID, method, requestKey, "", gw)
}

// BuyWithCoupon 购买会员套餐并支持优惠券（仅现金网关支付可用）。
func (s *Service) BuyWithCoupon(ctx context.Context, userID, planID int64, method, requestKey, couponCode string, gw payment.Gateway) (*BuyResult, error) {
	if userID <= 0 {
		return nil, httpx.Unauthorized("请先登录后再购买")
	}
	if s.led == nil || s.orders == nil {
		return nil, httpx.New(503, "payment_unavailable", "支付服务不可用", nil)
	}
	p, err := s.Plan(ctx, planID)
	if err != nil {
		return nil, err
	}
	if p.Status != "active" {
		return nil, httpx.BadRequest("plan_disabled", "该套餐已下架")
	}
	price := p.PriceMinor
	if price <= 0 {
		return nil, httpx.BadRequest("plan_free", "该套餐无需购买")
	}
	note := map[string]any{
		"plan_id": planID, "level": int(p.Level), "duration_days": p.DurationDays,
		"permanent": p.Permanent, "price_minor": price,
	}

	if method == payment.MethodBalance || method == payment.MethodPoints {
		return s.buyWithWallet(ctx, userID, p, method, requestKey, couponCode, note)
	}
	return s.buyWithGateway(ctx, userID, p, price, method, requestKey, couponCode, note, gw)
}

func (s *Service) buyWithWallet(ctx context.Context, userID int64, p *Plan,
	method, requestKey, couponCode string, note map[string]any) (*BuyResult, error) {
	if strings.TrimSpace(couponCode) != "" {
		return nil, httpx.BadRequest("coupon_not_for_wallet", "优惠券仅支持在线支付")
	}
	asset := money.AssetBalance
	if method == payment.MethodPoints {
		asset = money.AssetPoints
	}
	if requestKey != "" {
		if existing, err := s.orders.GetByRequestKey(ctx, requestKey); err == nil && existing != nil && existing.Status == payment.StatusPaid {
			return &BuyResult{Order: existing, Paid: true, Replayed: true, Message: "订单已支付"}, nil
		}
	}
	opKey := ident.Deterministic("vip-purchase", itoa64(p.ID), itoa64(userID), requestKeyOrTime(requestKey))

	var order *payment.Order
	_, err := s.led.Post(ctx, &ledger.Command{
		OperationKey: opKey,
		Reason:       "vip_purchase",
		Entries: []ledger.Entry{{
			UserID: userID, Asset: string(asset), DeltaMinor: -p.PriceMinor, EntryType: "debit",
			Remark: "购买会员：" + p.Name,
		}},
		ActorUserID: userID,
		Metadata:    note,
	}, ledger.Options{
		Mutation: func(ctx context.Context, tx *gorm.DB, _ *ledger.Result) error {
			created, err := s.orders.CreateWithTx(ctx, tx, payment.CreateInput{
				UserID: userID, ProductType: payment.ProductVIP, ProductID: p.ID,
				AmountMinor: p.PriceMinor, Currency: "CNY", PaymentMethod: method,
				Note: note, RequestKey: requestKey,
			})
			if err != nil {
				return err
			}
			order = created
			if order.Status == payment.StatusPaid {
				return nil
			}
			now := time.Now().UTC()
			res := tx.Model(&payment.Order{}).Where("id = ? AND status = ?", order.ID, payment.StatusPending).
				Updates(map[string]any{
					"status": payment.StatusPaid, "paid_at": now, "updated_at": now,
					"payment_method": method, "payment_transaction_id": "wallet:" + opKey,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return httpx.Conflict("transition_conflict", "订单状态已变化")
			}
			order.Status = payment.StatusPaid
			order.PaidAt = &now
			return Fulfill(tx, order)
		},
	})
	if err != nil {
		return nil, err
	}
	s.orders.RunAfterPaid(ctx, order)
	return &BuyResult{Order: order, Paid: true, Message: "会员已开通"}, nil
}

func (s *Service) buyWithGateway(ctx context.Context, userID int64, p *Plan, price int64,
	method, requestKey, couponCode string, note map[string]any, gw payment.Gateway) (*BuyResult, error) {
	if gw == nil {
		return nil, httpx.BadRequest("gateway_unavailable", "当前支付方式不可用")
	}
	order, err := s.orders.Create(ctx, payment.CreateInput{
		UserID: userID, ProductType: payment.ProductVIP, ProductID: p.ID,
		AmountMinor: price, Currency: "CNY", PaymentMethod: method,
		Note: note, RequestKey: requestKey, CouponCode: couponCode,
	})
	if err != nil {
		return nil, err
	}
	if order.Status == payment.StatusPaid {
		return &BuyResult{Order: order, Replayed: true, Message: "订单已支付"}, nil
	}
	res, err := gw.Create(ctx, payment.CreateRequest{
		Order: order, OutTradeNo: order.OrderNumber, Subject: "购买会员：" + p.Name, Mode: "redirect",
	})
	if err != nil {
		return nil, err
	}
	if res.Paid {
		paid, _, err := s.orders.MarkPaid(ctx, order.OrderNumber, method, "sync:"+gw.ID(), gw.ID())
		if err != nil {
			return nil, err
		}
		s.orders.RunAfterPaid(ctx, paid)
		return &BuyResult{Order: order, Paid: true, Message: res.Message}, nil
	}
	return &BuyResult{Order: order, PaymentURL: res.PaymentURL, Message: res.Message}, nil
}

// Fulfill 是 ProductVIP 的履约器：订单置 paid 的同一事务内授予会员。
func Fulfill(tx *gorm.DB, o *payment.Order) error {
	if o.ProductType != payment.ProductVIP {
		return nil
	}
	level := noteInt(o.Note, "level")
	days := noteInt(o.Note, "duration_days")
	permanent, _ := o.Note["permanent"].(bool)
	if level <= 0 {
		return httpx.BadRequest("invalid_vip_order", "会员订单缺少档位")
	}
	return Grant(tx, o.UserID, level, days, permanent, "purchase", "order", "订单 "+o.OrderNumber)
}

// Reverse 是 ProductVIP 的退款冲正器。
func Reverse(tx *gorm.DB, o *payment.Order) error {
	if o.ProductType != payment.ProductVIP {
		return nil
	}
	return Revoke(tx, o.UserID, "refund", "order", "订单退款 "+o.OrderNumber)
}

// Register 把会员履约器注册到订单服务。
func Register(orders *payment.Service) {
	if orders == nil {
		return
	}
	orders.RegisterProduct(payment.ProductVIP, func(ctx context.Context, tx *gorm.DB, o *payment.Order) error {
		return Fulfill(tx, o)
	}, func(ctx context.Context, tx *gorm.DB, o *payment.Order) error {
		return Reverse(tx, o)
	})
}

func nextExpiry(start time.Time, days int, permanent bool) *time.Time {
	if permanent {
		return nil
	}
	if days <= 0 {
		return nil
	}
	t := start.AddDate(0, 0, days)
	return &t
}

func snapshotJSON(s Snapshot) map[string]any {
	out := map[string]any{"level": s.Level, "base_level": s.BaseLevel}
	if s.ExpiresAt != nil {
		out["expires_at"] = s.ExpiresAt.Format(time.RFC3339)
	}
	if s.BaseExpiresAt != nil {
		out["base_expires_at"] = s.BaseExpiresAt.Format(time.RFC3339)
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func noteInt(note map[string]any, key string) int {
	switch v := note[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

func itoa64(v int64) string {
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

func requestKeyOrTime(requestKey string) string {
	if requestKey != "" {
		return requestKey
	}
	return itoa64(time.Now().UnixNano())
}
