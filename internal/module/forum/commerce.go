package forum

import (
	"context"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/entitlement"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ident"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// 与 payment 包常量保持一致的本地别名（避免拼写漂移）。
const (
	productTopic = payment.ProductForumTopic
	productPlate = payment.ProductForumPlate
)

// PurchaseResult 购买结果。
type PurchaseResult struct {
	Order      *payment.Order `json:"order"`
	Paid       bool           `json:"paid"`
	Replayed   bool           `json:"replayed"`
	PaymentURL string         `json:"payment_url,omitempty"`
	Message    string         `json:"message"`
}

// BuyTopic 解锁付费主题。
func (s *Service) BuyTopic(ctx context.Context, userID, topicID int64, method, requestKey string,
	v Viewer, gw payment.Gateway) (*PurchaseResult, error) {
	if userID <= 0 {
		return nil, httpx.Unauthorized("请先登录后再购买")
	}
	t, err := s.topicByID(ctx, topicID)
	if err != nil {
		return nil, err
	}
	if t.ViewPolicy != PolicyPay {
		return nil, httpx.BadRequest("not_purchasable", "该主题无需购买")
	}
	cash, points := s.topicPrice(t, v.VIPLevel)
	if cash <= 0 && points <= 0 {
		return nil, httpx.BadRequest("not_purchasable", "该主题价格为 0")
	}
	// 只有积分价时强制积分支付。
	if cash <= 0 {
		method = payment.MethodPoints
	}
	amount := cash
	if method == payment.MethodPoints {
		amount = points
	}
	if amount <= 0 {
		return nil, httpx.BadRequest("not_purchasable", "当前支付方式不可用")
	}
	note := map[string]any{
		"topic_id": t.ID, "author_id": t.UserID, "kind": "forum_topic_unlock",
	}
	if method == payment.MethodBalance || method == payment.MethodPoints {
		return s.buyWallet(ctx, userID, productTopic, t.ID, amount, method, requestKey, note, s.FulfillTopicOrder)
	}
	return s.buyGateway(ctx, userID, productTopic, t.ID, amount, method, requestKey, note, "解锁主题："+t.Title, gw)
}

// BuyPlate 付费关注版块。
func (s *Service) BuyPlate(ctx context.Context, userID, plateID int64, method, requestKey string,
	gw payment.Gateway) (*PurchaseResult, error) {
	if userID <= 0 {
		return nil, httpx.Unauthorized("请先登录后再购买")
	}
	p, err := s.PlateByID(ctx, plateID)
	if err != nil {
		return nil, err
	}
	if p.FollowMode == FollowFree {
		return nil, httpx.BadRequest("not_purchasable", "该版块无需付费关注")
	}
	amount := p.FollowPriceMinor
	if method == payment.MethodPoints || p.FollowMode == FollowPoints {
		method = payment.MethodPoints
		amount = p.FollowPoints
	}
	if amount <= 0 {
		return nil, httpx.BadRequest("not_purchasable", "关注价格未设置")
	}
	note := map[string]any{"plate_id": p.ID, "author_id": p.OwnerID, "kind": "forum_plate_follow"}
	if method == payment.MethodBalance || method == payment.MethodPoints {
		return s.buyWallet(ctx, userID, productPlate, p.ID, amount, method, requestKey, note, s.FulfillPlateOrder)
	}
	return s.buyGateway(ctx, userID, productPlate, p.ID, amount, method, requestKey, note, "关注版块："+p.Name, gw)
}

// buyWallet 余额/积分同步购买：账本扣款与建单、履约在同一事务内。
func (s *Service) buyWallet(ctx context.Context, userID int64, productType string, productID, amount int64,
	method, requestKey string, note map[string]any, fulfill func(*gorm.DB, *payment.Order) error) (*PurchaseResult, error) {
	if s.led == nil || s.orders == nil {
		return nil, httpx.New(503, "payment_unavailable", "支付服务不可用", nil)
	}
	asset := money.AssetBalance
	if method == payment.MethodPoints {
		asset = money.AssetPoints
	}
	opKey := ident.Deterministic("forum-"+productType, itoa64(productID), itoa64(userID), requestKeyOrTime(requestKey))

	var order *payment.Order
	_, err := s.led.Post(ctx, &ledger.Command{
		OperationKey: opKey,
		Reason:       "forum_purchase",
		Entries: []ledger.Entry{{
			UserID: userID, Asset: string(asset), DeltaMinor: -amount, EntryType: "debit",
			Remark: "论坛购买",
		}},
		ActorUserID: userID,
		Metadata:    note,
	}, ledger.Options{
		Mutation: func(ctx context.Context, tx *gorm.DB, _ *ledger.Result) error {
			created, err := s.orders.CreateWithTx(ctx, tx, payment.CreateInput{
				UserID: userID, ProductType: productType, ProductID: productID,
				AmountMinor: amount, Currency: currencyFor(method), PaymentMethod: method,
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
			return fulfill(tx, order)
		},
	})
	if err != nil {
		return nil, err
	}
	s.orders.RunAfterPaid(ctx, order)
	return &PurchaseResult{Order: order, Paid: true, Message: "支付成功"}, nil
}

// buyGateway 外部网关：建单后跳转，回调时履约。
func (s *Service) buyGateway(ctx context.Context, userID int64, productType string, productID, amount int64,
	method, requestKey string, note map[string]any, subject string, gw payment.Gateway) (*PurchaseResult, error) {
	if s.orders == nil {
		return nil, httpx.New(503, "payment_unavailable", "支付服务不可用", nil)
	}
	if gw == nil {
		return nil, httpx.BadRequest("gateway_unavailable", "当前支付方式不可用")
	}
	order, err := s.orders.Create(ctx, payment.CreateInput{
		UserID: userID, ProductType: productType, ProductID: productID,
		AmountMinor: amount, Currency: currencyFor(method), PaymentMethod: method,
		Note: note, RequestKey: requestKey,
	})
	if err != nil {
		return nil, err
	}
	if order.Status == payment.StatusPaid {
		return &PurchaseResult{Order: order, Replayed: true, Message: "订单已支付"}, nil
	}
	res, err := gw.Create(ctx, payment.CreateRequest{
		Order: order, OutTradeNo: order.OrderNumber, Subject: subject, Mode: "redirect",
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
		return &PurchaseResult{Order: order, Paid: true, Message: res.Message}, nil
	}
	return &PurchaseResult{Order: order, PaymentURL: res.PaymentURL, Message: res.Message}, nil
}

// FulfillTopicOrder 是付费主题履约器：授权益 + 累加计数。
func (s *Service) FulfillTopicOrder(tx *gorm.DB, o *payment.Order) error {
	if o.ProductType != productTopic {
		return nil
	}
	if err := entitlement.Grant(tx, o.UserID, productTopic, o.ProductID, o.OrderNumber); err != nil {
		return err
	}
	return tx.Exec(`
		INSERT INTO forum_topic_entitlements (topic_id, user_id, order_number, granted_at)
		VALUES (?, ?, ?, now())
		ON CONFLICT (topic_id, user_id) DO UPDATE
		SET order_number = EXCLUDED.order_number, granted_at = EXCLUDED.granted_at, revoked_at = NULL`,
		o.ProductID, o.UserID, o.OrderNumber).Error
}

// ReverseTopicOrder 是付费主题退款冲正器。
func (s *Service) ReverseTopicOrder(tx *gorm.DB, o *payment.Order) error {
	if o.ProductType != productTopic {
		return nil
	}
	if err := entitlement.Revoke(tx, o.OrderNumber); err != nil {
		return err
	}
	return tx.Exec(`
		UPDATE forum_topic_entitlements SET revoked_at = now()
		WHERE topic_id = ? AND user_id = ? AND revoked_at IS NULL`,
		o.ProductID, o.UserID).Error
}

// FulfillPlateOrder 是付费关注履约器：授权益 + 关注关系。
func (s *Service) FulfillPlateOrder(tx *gorm.DB, o *payment.Order) error {
	if o.ProductType != productPlate {
		return nil
	}
	if err := entitlement.Grant(tx, o.UserID, productPlate, o.ProductID, o.OrderNumber); err != nil {
		return err
	}
	if err := tx.Exec(`
		INSERT INTO forum_plate_entitlements (plate_id, user_id, order_number, granted_at)
		VALUES (?, ?, ?, now())
		ON CONFLICT (plate_id, user_id) DO UPDATE
		SET order_number = EXCLUDED.order_number, granted_at = EXCLUDED.granted_at, revoked_at = NULL`,
		o.ProductID, o.UserID, o.OrderNumber).Error; err != nil {
		return err
	}
	res := tx.Exec(`
		INSERT INTO forum_plate_follows (plate_id, user_id, source, order_number)
		VALUES (?, ?, 'pay', ?) ON CONFLICT DO NOTHING`, o.ProductID, o.UserID, o.OrderNumber)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return tx.Exec("UPDATE forum_plates SET follower_count = follower_count + 1 WHERE id = ?", o.ProductID).Error
	}
	return nil
}

// ReversePlateOrder 是付费关注退款冲正器。
func (s *Service) ReversePlateOrder(tx *gorm.DB, o *payment.Order) error {
	if o.ProductType != productPlate {
		return nil
	}
	if err := entitlement.Revoke(tx, o.OrderNumber); err != nil {
		return err
	}
	if err := tx.Exec(`
		UPDATE forum_plate_entitlements SET revoked_at = now()
		WHERE plate_id = ? AND user_id = ? AND revoked_at IS NULL`,
		o.ProductID, o.UserID).Error; err != nil {
		return err
	}
	res := tx.Exec("DELETE FROM forum_plate_follows WHERE plate_id = ? AND user_id = ? AND source = 'pay'",
		o.ProductID, o.UserID)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return tx.Exec("UPDATE forum_plates SET follower_count = GREATEST(follower_count - 1, 0) WHERE id = ?",
			o.ProductID).Error
	}
	return nil
}

func currencyFor(method string) string {
	if method == payment.MethodPoints {
		return "points"
	}
	return "CNY"
}

func requestKeyOrTime(key string) string {
	if key != "" {
		return key
	}
	return itoa64(time.Now().UnixNano())
}

// ---------- 勋章指标 ----------

func (s *Service) countTopics(ctx context.Context, userID int64) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM forum_topics WHERE user_id = ? AND status = 'published' AND deleted_at IS NULL",
		userID).Scan(&n).Error
	return n, err
}

func (s *Service) countReplies(ctx context.Context, userID int64) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM forum_replies WHERE user_id = ? AND status = 'published' AND deleted_at IS NULL",
		userID).Scan(&n).Error
	return n, err
}

func (s *Service) countLikesReceived(ctx context.Context, userID int64) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FROM forum_reply_likes l
		JOIN forum_replies r ON r.id = l.reply_id
		WHERE r.user_id = ?`, userID).Scan(&n).Error
	return n, err
}

func (s *Service) countAdopted(ctx context.Context, userID int64) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FROM forum_topics t JOIN forum_replies r ON r.id = t.adopted_reply_id
		WHERE r.user_id = ?`, userID).Scan(&n).Error
	return n, err
}

func (s *Service) countFavoritesReceived(ctx context.Context, userID int64) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FROM forum_topic_favorites f JOIN forum_topics t ON t.id = f.topic_id
		WHERE t.user_id = ?`, userID).Scan(&n).Error
	return n, err
}
