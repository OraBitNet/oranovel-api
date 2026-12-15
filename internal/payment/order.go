package payment

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// Fulfiller 在订单首次转为 paid 时于同一事务内履约。
// payment 包不认识内容/会员/钱包等具体领域，由调用方注入。
type Fulfiller func(ctx context.Context, tx *gorm.DB, order *Order) error

// Reverser 在退款时于同一事务内撤销履约（收回权益、冲正收益等）。
type Reverser func(ctx context.Context, tx *gorm.DB, order *Order) error

// Service 订单业务。
type Service struct {
	db      *gorm.DB
	loc     *time.Location
	log     *slog.Logger
	fulfill Fulfiller
	reverse Reverser
	// products 按产品类型注册的履约/冲正器。模块（下载、订阅、专栏…）各自注册，
	// 订单服务不认识具体领域，只按 order.ProductType 分派。
	// 未注册的类型回落到 fulfill/reverse（V1 单履约器兼容路径）。
	products map[string]productHooks
	// afterPaid 在订单事务提交后执行（佣金、收益等跨账本副作用）。
	// 必须幂等：网关重试或重放都会再次触发。
	afterPaid   []func(ctx context.Context, order *Order) error
	afterRefund []func(ctx context.Context, order *Order) error
	orderTTL    time.Duration
	// discount 是优惠券服务的挂载点；未装配时带券下单返回 503。
	discount DiscountProvider
}

// productHooks 是某产品类型的履约与冲正函数。
type productHooks struct {
	fulfill Fulfiller
	reverse Reverser
}

// Options 服务配置。
type Options struct {
	DB       *gorm.DB
	Loc      *time.Location
	Log      *slog.Logger
	Fulfill  Fulfiller
	Reverse  Reverser
	OrderTTL time.Duration // 默认 30 分钟
}

// NewService 构造订单服务。
func NewService(o Options) *Service {
	ttl := o.OrderTTL
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		db: o.DB, loc: o.Loc, log: log, fulfill: o.Fulfill, reverse: o.Reverse,
		products: map[string]productHooks{}, orderTTL: ttl,
	}
}

// SetFulfiller 允许装配阶段稍后注入履约逻辑（避免包循环）。
func (s *Service) SetFulfiller(f Fulfiller, r Reverser) {
	s.fulfill = f
	s.reverse = r
}

// SetDiscountProvider 装配优惠券服务（避免 payment 反向依赖 coupon）。
func (s *Service) SetDiscountProvider(p DiscountProvider) {
	s.discount = p
}

// RegisterProduct 为某产品类型注册履约/冲正器。
//
// 后注册的同类型会覆盖先前注册（装配阶段只发生一次）。
// 这是模块接入支付的正规路径：模块不需要改动支付包代码。
func (s *Service) RegisterProduct(productType string, f Fulfiller, r Reverser) {
	if productType == "" {
		return
	}
	if s.products == nil {
		s.products = map[string]productHooks{}
	}
	s.products[productType] = productHooks{fulfill: f, reverse: r}
}

// HasProduct 判断某产品类型是否注册了履约器（供装配期自检）。
func (s *Service) HasProduct(productType string) bool {
	_, ok := s.products[productType]
	return ok
}

// fulfillFor 按产品类型分派履约；未注册时回落到单履约器。
func (s *Service) fulfillFor(ctx context.Context, tx *gorm.DB, o *Order) error {
	if h, ok := s.products[o.ProductType]; ok && h.fulfill != nil {
		return h.fulfill(ctx, tx, o)
	}
	if s.fulfill != nil {
		return s.fulfill(ctx, tx, o)
	}
	return nil
}

// reverseFor 按产品类型分派冲正；未注册时回落到单冲正器。
func (s *Service) reverseFor(ctx context.Context, tx *gorm.DB, o *Order) error {
	if h, ok := s.products[o.ProductType]; ok && h.reverse != nil {
		return h.reverse(ctx, tx, o)
	}
	if s.reverse != nil {
		return s.reverse(ctx, tx, o)
	}
	return nil
}

// AppendAfterPaid 注册支付后副作用（佣金入账、作者收益等）。必须幂等。
func (s *Service) AppendAfterPaid(fn func(ctx context.Context, order *Order) error) {
	if fn != nil {
		s.afterPaid = append(s.afterPaid, fn)
	}
}

// AppendAfterRefund 注册退款后副作用（佣金冲正、收益冲正）。必须幂等。
func (s *Service) AppendAfterRefund(fn func(ctx context.Context, order *Order) error) {
	if fn != nil {
		s.afterRefund = append(s.afterRefund, fn)
	}
}

// RunAfterRefund 执行全部退款后副作用；单个失败只记日志。
func (s *Service) RunAfterRefund(ctx context.Context, order *Order) {
	for _, fn := range s.afterRefund {
		if err := fn(ctx, order); err != nil {
			s.log.Warn("退款后副作用失败", "order", order.OrderNumber, "err", err)
		}
	}
}

// RunAfterPaid 执行全部支付后副作用；单个失败只记日志，不影响 ACK。
func (s *Service) RunAfterPaid(ctx context.Context, order *Order) {
	for _, fn := range s.afterPaid {
		if err := fn(ctx, order); err != nil {
			s.log.Warn("支付后副作用失败", "order", order.OrderNumber, "err", err)
		}
	}
}

// CreateInput 建单参数。
type CreateInput struct {
	UserID        int64
	ProductType   string
	ProductID     int64
	AmountMinor   int64
	Currency      string
	PaymentMethod string
	Note          map[string]any
	RequestKey    string
	// CouponCode 非空时在建单事务内预留优惠券并回写折后金额。
	CouponCode string
}

// Create 建单。request_key 命中时按业务载荷比对：一致返回原单，不一致 409。
// 携带券码时整个「建单 + 预留」包在同一事务内完成；无券保持原有非事务路径。
func (s *Service) Create(ctx context.Context, in CreateInput) (*Order, error) {
	if in.ProductType == "" {
		return nil, httpx.BadRequest("invalid_product", "商品类型无效")
	}
	if in.AmountMinor < 0 {
		return nil, httpx.BadRequest("invalid_amount", "金额无效")
	}
	currency := in.Currency
	if currency == "" {
		currency = "CNY"
	}
	coupon := normalizeCouponCode(in.CouponCode)
	if coupon != "" && s.discount == nil {
		return nil, httpx.New(http.StatusServiceUnavailable, "coupon_unavailable", "优惠券服务未装配", nil)
	}

	// request_key 预检（事务外只读）：命中即按业务载荷比对。
	if in.RequestKey != "" {
		var existing Order
		err := s.db.WithContext(ctx).Where("request_key = ?", in.RequestKey).Take(&existing).Error
		if err == nil {
			if !sameBusinessPayload(&existing, in, currency, coupon) {
				return nil, httpx.Conflict("request_key_conflict", "相同操作标识已用于其他订单")
			}
			return &existing, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}

	// 无券：保持原有非事务建单路径。
	if coupon == "" {
		return s.createSimple(ctx, in, currency)
	}

	// 有券：建单与预留必须在同一事务内，避免留券成功但建单失败。
	var out *Order
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		o, err := s.createWithCoupon(ctx, tx, in, currency, coupon)
		out = o
		return err
	})
	return out, err
}

// createSimple 是不带优惠券的建单实现（原逻辑）。
func (s *Service) createSimple(ctx context.Context, in CreateInput, currency string) (*Order, error) {
	now := time.Now().UTC()
	note := JSONMap(in.Note)
	if note == nil {
		note = JSONMap{}
	}
	expires := now.Add(s.orderTTL)
	order := &Order{
		UserID: in.UserID, ProductType: in.ProductType, ProductID: in.ProductID,
		AmountMinor: in.AmountMinor, Currency: currency, Status: StatusPending,
		PaymentMethod: in.PaymentMethod, Gateway: gatewayForMethod(in.PaymentMethod),
		Note: note, ExpiresAt: &expires, CreatedAt: now, UpdatedAt: now,
	}
	if in.RequestKey != "" {
		key := in.RequestKey
		order.RequestKey = &key
	}
	// 订单号唯一冲突时换号重试（仅自行分配的号码）。
	for attempt := 1; attempt <= 5; attempt++ {
		order.OrderNumber = money.NewNumber(time.Now(), s.loc)
		err := s.db.WithContext(ctx).Create(order).Error
		if err == nil {
			return order, nil
		}
		if !isUniqueViolation(err) {
			return nil, err
		}
		// request_key 冲突说明是并发重复提交，交回查询处理。
		if in.RequestKey != "" {
			var existing Order
			if err2 := s.db.WithContext(ctx).Where("request_key = ?", in.RequestKey).Take(&existing).Error; err2 == nil {
				if !sameBusinessPayload(&existing, in, currency, "") {
					return nil, httpx.Conflict("request_key_conflict", "相同操作标识已用于其他订单")
				}
				return &existing, nil
			}
		}
	}
	return nil, httpx.Internal("生成唯一订单号失败")
}

// createWithCoupon 在事务内建单并预留优惠券。
func (s *Service) createWithCoupon(ctx context.Context, tx *gorm.DB, in CreateInput, currency, coupon string) (*Order, error) {
	now := time.Now().UTC()
	note := JSONMap(in.Note)
	if note == nil {
		note = JSONMap{}
	}
	expires := now.Add(s.orderTTL)
	order := &Order{
		UserID: in.UserID, ProductType: in.ProductType, ProductID: in.ProductID,
		AmountMinor: in.AmountMinor, Currency: currency, Status: StatusPending,
		PaymentMethod: in.PaymentMethod, Gateway: gatewayForMethod(in.PaymentMethod),
		Note: note, ExpiresAt: &expires, CreatedAt: now, UpdatedAt: now,
	}
	if in.RequestKey != "" {
		key := in.RequestKey
		order.RequestKey = &key
	}
	for attempt := 1; attempt <= 5; attempt++ {
		order.OrderNumber = money.NewNumber(time.Now(), s.loc)
		err := tx.WithContext(ctx).Create(order).Error
		if err == nil {
			return s.applyCoupon(ctx, tx, order, in, coupon)
		}
		if !isUniqueViolation(err) {
			return nil, err
		}
		// request_key 并发命中：比对券码后返回原单或冲突。
		if in.RequestKey != "" {
			var existing Order
			if err2 := tx.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("request_key = ?", in.RequestKey).Take(&existing).Error; err2 == nil {
				if normalizeCouponCode(existing.CouponCode) != coupon {
					return nil, httpx.Conflict("request_key_conflict", "相同操作标识已用于其他订单")
				}
				return &existing, nil
			}
		}
	}
	return nil, httpx.Internal("生成唯一订单号失败")
}

// applyCoupon 调优惠券服务预留，并把折后金额回写到订单。
func (s *Service) applyCoupon(ctx context.Context, tx *gorm.DB, order *Order, in CreateInput, coupon string) (*Order, error) {
	res, err := s.discount.Reserve(ctx, tx, DiscountInput{
		UserID: in.UserID, CouponCode: coupon, ProductType: in.ProductType,
		OrderNumber: order.OrderNumber, OriginalAmountMinor: in.AmountMinor,
	})
	if err != nil {
		return nil, err
	}
	order.OriginalAmountMinor = in.AmountMinor
	order.DiscountMinor = res.DiscountMinor
	order.AmountMinor = res.AmountMinor
	order.CouponID = res.CouponID
	order.CouponCode = res.CouponCode
	if err := tx.WithContext(ctx).Model(&Order{}).Where("id = ?", order.ID).Updates(map[string]any{
		"original_amount_minor": order.OriginalAmountMinor,
		"discount_minor":        order.DiscountMinor,
		"amount_minor":          order.AmountMinor,
		"coupon_id":             order.CouponID,
		"coupon_code":           order.CouponCode,
	}).Error; err != nil {
		return nil, err
	}
	return order, nil
}

// CreateWithTx 是 Create 的事务版本，供账本 Mutation 内建单。
//
// 与 Create 的区别：使用调用方传入的事务，并在 request_key 命中时直接返回
// 已有订单（券码需一致，否则冲突）。会员与论坛的履约器都在账本事务里建单。
func (s *Service) CreateWithTx(ctx context.Context, tx *gorm.DB, in CreateInput) (*Order, error) {
	coupon := normalizeCouponCode(in.CouponCode)
	if coupon != "" && s.discount == nil {
		return nil, httpx.New(http.StatusServiceUnavailable, "coupon_unavailable", "优惠券服务未装配", nil)
	}
	if in.RequestKey != "" {
		var existing Order
		err := tx.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("request_key = ?", in.RequestKey).Take(&existing).Error
		if err == nil {
			// 已存在订单：券码一致（含均无券）则跳过 Reserve 直接返回，不同则冲突。
			if normalizeCouponCode(existing.CouponCode) != coupon {
				return nil, httpx.Conflict("request_key_conflict", "相同操作标识已用于其他订单")
			}
			return &existing, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}
	currency := in.Currency
	if currency == "" {
		currency = "CNY"
	}
	now := time.Now().UTC()
	note := JSONMap(in.Note)
	if note == nil {
		note = JSONMap{}
	}
	expires := now.Add(s.orderTTL)
	order := &Order{
		UserID: in.UserID, ProductType: in.ProductType, ProductID: in.ProductID,
		AmountMinor: in.AmountMinor, Currency: currency, Status: StatusPending,
		PaymentMethod: in.PaymentMethod, Gateway: gatewayForMethod(in.PaymentMethod),
		Note: note, ExpiresAt: &expires, CreatedAt: now, UpdatedAt: now,
	}
	if in.RequestKey != "" {
		key := in.RequestKey
		order.RequestKey = &key
	}
	for attempt := 1; attempt <= 5; attempt++ {
		order.OrderNumber = money.NewNumber(time.Now(), s.loc)
		err := tx.WithContext(ctx).Create(order).Error
		if err == nil {
			if coupon != "" {
				return s.applyCoupon(ctx, tx, order, in, coupon)
			}
			return order, nil
		}
		if !isUniqueViolation(err) {
			return nil, err
		}
	}
	return nil, httpx.Internal("生成唯一订单号失败")
}

func sameBusinessPayload(o *Order, in CreateInput, currency, coupon string) bool {
	return o.UserID == in.UserID &&
		o.ProductType == in.ProductType &&
		o.ProductID == in.ProductID &&
		o.OriginalAmountMinorValue() == in.AmountMinor &&
		o.Currency == currency &&
		o.PaymentMethod == in.PaymentMethod &&
		normalizeCouponCode(o.CouponCode) == coupon
}

// Get 按订单号读取（不存在返回 404）。
func (s *Service) Get(ctx context.Context, number string) (*Order, error) {
	var o Order
	err := s.db.WithContext(ctx).Where("order_number = ?", number).Take(&o).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, httpx.NotFound("订单不存在")
	}
	return &o, err
}

// GetByRequestKey 按幂等键读取订单，未命中返回 (nil, nil)。
func (s *Service) GetByRequestKey(ctx context.Context, key string) (*Order, error) {
	if key == "" {
		return nil, nil
	}
	var o Order
	err := s.db.WithContext(ctx).Where("request_key = ?", key).Take(&o).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// GetForUser 读取订单并校验归属。
func (s *Service) GetForUser(ctx context.Context, number string, userID int64) (*Order, error) {
	o, err := s.Get(ctx, number)
	if err != nil {
		return nil, err
	}
	if userID > 0 && o.UserID != userID {
		return nil, httpx.NotFound("订单不存在")
	}
	return o, nil
}

// MarkPaid 把订单从 pending 推进到 paid（CAS），并在同一事务内履约。
// 返回 (order, replayed, error)：replayed 表示这笔回调是重复 ACK。
func (s *Service) MarkPaid(ctx context.Context, number, method, txnID, gateway string) (*Order, bool, error) {
	var out *Order
	replayed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var o Order
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("order_number = ?", number).Take(&o).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return httpx.NotFound("订单不存在")
			}
			return err
		}
		txnID = normalizeTxnID(txnID)
		if o.Status == StatusPaid {
			// 已支付：只接受同一笔 provider 交易号的重复 ACK。
			if txnID != "" && o.PaymentTransactionID == txnID {
				out, replayed = &o, true
				return nil
			}
			if txnID == "" && method == MethodMock {
				out, replayed = &o, true
				return nil
			}
			return httpx.Conflict("already_paid", "订单已支付且交易号不一致")
		}
		if o.Status != StatusPending {
			return httpx.Conflict("invalid_status", "订单状态不允许支付")
		}
		now := time.Now().UTC()
		res := tx.Model(&Order{}).
			Where("id = ? AND status = ?", o.ID, StatusPending).
			Updates(map[string]any{
				"status": StatusPaid, "paid_at": now, "updated_at": now,
				"payment_method": method, "payment_transaction_id": txnID, "gateway": gateway,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return httpx.Conflict("transition_conflict", "订单状态已被其他回调改变")
		}
		o.Status = StatusPaid
		o.PaidAt = &now
		o.PaymentMethod = method
		o.PaymentTransactionID = txnID
		if gateway != "" {
			o.Gateway = gateway
		}
		if err := s.fulfillFor(ctx, tx, &o); err != nil {
			return err
		}
		// 履约成功后把占用记录置为已使用（同一事务）。
		if s.discount != nil {
			if err := s.discount.Confirm(ctx, tx, &o); err != nil {
				return err
			}
		}
		out = &o
		return nil
	})
	return out, replayed, err
}

// Close 关闭待支付订单（超时或用户取消）。
// 在事务内 CAS 关闭，并释放该订单占用的优惠券。
func (s *Service) Close(ctx context.Context, number string) error {
	return s.closePending(ctx, number)
}

// closePending 是关闭单笔待支付订单的内部实现：事务内 CAS + 释放券。
func (s *Service) closePending(ctx context.Context, number string) error {
	now := time.Now().UTC()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var o Order
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("order_number = ?", number).Take(&o).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return httpx.NotFound("订单不存在")
			}
			return err
		}
		if o.Status == StatusClosed {
			// 已是关闭终态，幂等成功。
			return nil
		}
		if o.Status != StatusPending {
			return httpx.Conflict("invalid_status", "当前状态不可关闭")
		}
		res := tx.Model(&Order{}).
			Where("id = ? AND status = ?", o.ID, StatusPending).
			Updates(map[string]any{"status": StatusClosed, "cancelled_at": now, "updated_at": now})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return httpx.Conflict("transition_conflict", "订单状态已被其他操作改变")
		}
		o.Status = StatusClosed
		if s.discount != nil {
			if err := s.discount.Release(ctx, tx, &o); err != nil {
				return err
			}
		}
		return nil
	})
}

// ExpireDue 关闭超时订单，返回成功关闭条数。
//
// 先查出到期 pending 订单，再逐单走内部关闭逻辑，确保每单的优惠券都被释放。
func (s *Service) ExpireDue(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 500
	}
	now := time.Now().UTC()
	var due []Order
	if err := s.db.WithContext(ctx).
		Where("status = ? AND expires_at IS NOT NULL AND expires_at <= ?", StatusPending, now).
		Order("id").Limit(limit).Find(&due).Error; err != nil {
		return 0, err
	}
	closed := 0
	for i := range due {
		if err := s.closePending(ctx, due[i].OrderNumber); err != nil {
			// 并发的支付/取消可能使该单已不在 pending，跳过并记日志。
			s.log.Warn("超时关单失败", "order", due[i].OrderNumber, "err", err)
			continue
		}
		closed++
	}
	return closed, nil
}

// Refund 退款：CAS paid→refunded，写退款单，并在同一事务内撤销履约。
func (s *Service) Refund(ctx context.Context, number string, operatorID int64, reason string, providerRefundID string) (*Order, error) {
	var out *Order
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		o, err := s.RefundWithTx(ctx, tx, number, operatorID, reason, providerRefundID)
		out = o
		return err
	})
	if err == nil && out != nil {
		s.RunAfterRefund(ctx, out)
	}
	return out, err
}

// RefundWithTx 是 Refund 的事务版本，供调用方把自己的业务写入与退款放进同一事务
// （例如 V4 服务交易要在账本命令里同时完成买家回补、订单置 refunded 与结算冲正）。
//
// 它不做 RunAfterRefund——退款后副作用必须在事务提交后由调用方触发。
func (s *Service) RefundWithTx(ctx context.Context, tx *gorm.DB, number string, operatorID int64,
	reason string, providerRefundID string) (*Order, error) {
	return s.refundWithTx(ctx, tx, number, operatorID, reason, providerRefundID, RefundDone)
}

// RefundPending 是网关异步退款（如微信）的中间状态：申请已受理、结果待确认。
const RefundPending = "pending"

// RefundDone 是退款完成的终态。
const RefundDone = "done"

// RefundFailed 是退款失败的终态（网关判定关闭/异常）。
const RefundFailed = "failed"

// refundWithTx 是 RefundWithTx 的内部实现，可指定退款单状态。
//
// 微信退款是异步的：受理后先记为 pending，等退款结果通知到达再置 done。
// 订单状态与权益冲正不受影响——本地一律按已退款处理，与既有语义一致。
func (s *Service) refundWithTx(ctx context.Context, tx *gorm.DB, number string, operatorID int64,
	reason string, providerRefundID, refundStatus string) (*Order, error) {
	var o Order
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("order_number = ?", number).Take(&o).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("订单不存在")
		}
		return nil, err
	}
	if o.Status != StatusPaid {
		return nil, httpx.Conflict("invalid_status", "只有已支付订单可以退款")
	}
	now := time.Now().UTC()
	res := tx.Model(&Order{}).
		Where("id = ? AND status = ?", o.ID, StatusPaid).
		Updates(map[string]any{"status": StatusRefunded, "refunded_at": now, "updated_at": now})
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected != 1 {
		return nil, httpx.Conflict("transition_conflict", "订单状态已变化")
	}
	if refundStatus == "" {
		refundStatus = RefundDone
	}
	if err := tx.Create(&Refund{
		OrderNumber: number, AmountMinor: o.AmountMinor, Reason: reason,
		OperatorID: operatorID, ProviderRefundID: providerRefundID,
		Status: refundStatus, CreatedAt: now,
	}).Error; err != nil {
		return nil, err
	}
	o.Status = StatusRefunded
	o.RefundedAt = &now
	// 退款成功后释放优惠券额度（同一事务内）。
	if s.discount != nil {
		if err := s.discount.Release(ctx, tx, &o); err != nil {
			return nil, err
		}
	}
	if err := s.reverseFor(ctx, tx, &o); err != nil {
		return nil, err
	}
	return &o, nil
}

// ListFilter 订单列表条件。
type ListFilter struct {
	UserID      int64
	Status      string
	ProductType string
	Keyword     string
	Page        int
	PageSize    int
}

// List 分页订单。
func (s *Service) List(ctx context.Context, f ListFilter) ([]Order, int64, error) {
	q := s.db.WithContext(ctx).Model(&Order{})
	if f.UserID > 0 {
		q = q.Where("user_id = ?", f.UserID)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if f.ProductType != "" {
		q = q.Where("product_type = ?", f.ProductType)
	}
	if f.Keyword != "" {
		like := "%" + f.Keyword + "%"
		q = q.Where("order_number ILIKE ? OR payment_transaction_id ILIKE ?", like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	page, size := clampPage(f.Page, f.PageSize)
	var items []Order
	err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&items).Error
	return items, total, err
}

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

// RefundByProviderRef 按网关退款单号查找退款记录（用于退款结果回调）。
func (s *Service) RefundByProviderRef(ctx context.Context, providerRefundID string) (*Refund, error) {
	if strings.TrimSpace(providerRefundID) == "" {
		return nil, httpx.BadRequest("missing_refund_id", "缺少退款单号")
	}
	var r Refund
	err := s.db.WithContext(ctx).Where("provider_refund_id = ?", providerRefundID).Take(&r).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, httpx.NotFound("退款记录不存在")
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// MarkRefundStatus 更新退款单状态（网关异步结果回填，幂等）。
//
// 只允许从 pending 迁移到终态；已是终态的重复通知直接返回当前记录。
func (s *Service) MarkRefundStatus(ctx context.Context, providerRefundID, status string) (*Refund, error) {
	r, err := s.RefundByProviderRef(ctx, providerRefundID)
	if err != nil {
		return nil, err
	}
	if r.Status == status {
		return r, nil
	}
	res := s.db.WithContext(ctx).Model(&Refund{}).
		Where("id = ? AND status = ?", r.ID, RefundPending).
		Update("status", status)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		// 已被其他通知处理过：返回最新状态，不报错（网关会重复通知）。
		return s.RefundByProviderRef(ctx, providerRefundID)
	}
	r.Status = status
	return r, nil
}

// RefundStatusDone 判断退款状态是否为成功终态。
func RefundStatusDone(status string) bool {
	return status == RefundDone || status == "SUCCESS"
}

// RefundWithStatus 是 Refund 的可指定退款单状态版本（供网关异步退款使用）。
//
// 订单状态与权益冲正与普通退款一致：本地一律视为已退款；退款单的 status
// 仅用于跟踪网关侧最终结果（pending → done/failed）。
func (s *Service) RefundWithStatus(ctx context.Context, number string, operatorID int64, reason,
	providerRefundID, refundStatus string) (*Order, error) {
	var out *Order
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		o, err := s.refundWithTx(ctx, tx, number, operatorID, reason, providerRefundID, refundStatus)
		out = o
		return err
	})
	if err == nil && out != nil {
		s.RunAfterRefund(ctx, out)
	}
	return out, err
}
