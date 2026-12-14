package affiliate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/vip"
)

// Settings 佣金相关设置。
type Settings struct {
	Enabled    bool
	RatioUser  int // 百分比
	RatioVIP1  int
	RatioVIP2  int
	SelfRebate bool
}

// OrderLike 是佣金计算需要的订单字段（避免依赖 payment 包类型）。
type OrderLike struct {
	OrderNumber string
	UserID      int64
	ProductType string
	AmountMinor int64
	Currency    string
	Note        map[string]any
}

// Ledger 是佣金落账所需的最小账本接口（*ledger.Service 满足）。
type Ledger interface {
	Post(ctx context.Context, cmd *ledger.Command, opts ledger.Options) (*ledger.Result, error)
}

// Recorder 执行佣金入账与冲正。
type Recorder struct {
	db         *gorm.DB
	led        Ledger
	aff        *Service
	settingsFn func(ctx context.Context) Settings
}

// NewRecorder 构造佣金记账器。
func NewRecorder(db *gorm.DB, led Ledger, aff *Service, settingsFn func(ctx context.Context) Settings) *Recorder {
	return &Recorder{db: db, led: led, aff: aff, settingsFn: settingsFn}
}

// orderTypeFor 把产品类型映射到佣金类型。
func orderTypeFor(productType string, note map[string]any) string {
	switch productType {
	case "vip":
		return "membership"
	case "recharge":
		return "recharge"
	case "resource", "subscription", "column", "forum_topic", "forum_plate":
		// 内容类订单统一按 content 计佣：资源单买、周期订阅、专栏买断、
		// 论坛付费主题/付费版块同属内容变现。
		return "content"
	case "service_order":
		// V4 服务交易单独归类，便于按业务线统计推广效果。
		return "service"
	}
	if pt, _ := note["pay_type"].(string); pt != "" {
		return "content"
	}
	return productType
}

// RecordPaidOrder 在订单支付后记录佣金（幂等）。返回入账金额（0 表示不计佣）。
func (r *Recorder) RecordPaidOrder(ctx context.Context, order OrderLike) (int64, error) {
	st := r.settingsFn(ctx)
	if !st.Enabled {
		return 0, nil
	}
	// 积分订单不产生现金佣金。
	if strings.EqualFold(order.Currency, "points") || strings.EqualFold(order.Currency, "POINTS") {
		return 0, nil
	}
	if order.Note != nil {
		if modo, _ := order.Note["pay_modo"].(string); modo == "points" {
			return 0, nil
		}
	}
	if order.AmountMinor <= 0 {
		return 0, nil
	}
	promoterID, err := r.aff.PromoterOf(ctx, order.UserID)
	if err != nil {
		return 0, err
	}
	if promoterID <= 0 {
		return 0, nil
	}
	if promoterID == order.UserID && !st.SelfRebate {
		return 0, nil
	}

	promoterLevel := r.vipLevel(ctx, promoterID)
	ratioBp := RatioFor(promoterLevel, st.RatioUser, st.RatioVIP1, st.RatioVIP2)
	if ratioBp <= 0 {
		return 0, nil
	}
	// 按基点四舍五入（half-up），全程整数：amount * bp / 10000。
	commission := roundBp(order.AmountMinor, ratioBp)
	if commission <= 0 {
		return 0, nil
	}

	orderType := orderTypeFor(order.ProductType, order.Note)
	idemKey := IdempotencyKeyFor(order.OrderNumber, orderType)

	// 1) 幂等检查：已有同键记录直接返回。
	var existing Commission
	err = r.db.WithContext(ctx).Where("idempotency_key = ?", idemKey).Take(&existing).Error
	if err == nil {
		if existing.PromoterID != promoterID || existing.OriginalAmountMinor != commission {
			return 0, fmt.Errorf("佣金幂等冲突: order=%s", order.OrderNumber)
		}
		return existing.OriginalAmountMinor, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, err
	}

	now := time.Now().UTC()
	c := &Commission{
		PromoterID: promoterID, SourceUserID: order.UserID,
		OrderNumber: order.OrderNumber, OrderType: orderType,
		EligibleBaseMinor: order.AmountMinor, RatioBp: ratioBp,
		OriginalAmountMinor: commission, Status: "credited",
		IdempotencyKey: idemKey, CreatedAt: now,
	}
	if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(c).Error; err != nil {
		return 0, err
	}
	if c.ID == 0 {
		// 并发插入：另一个请求已写入。
		if err := r.db.WithContext(ctx).Where("idempotency_key = ?", idemKey).Take(&c).Error; err != nil {
			return 0, err
		}
		return c.OriginalAmountMinor, nil
	}

	// 2) 入账到佣金池；随后机会性抵扣欠款。
	creditKey := "commission-credit:" + itoa64(c.ID)
	if _, err := r.led.Post(ctx, &ledger.Command{
		OperationKey: creditKey,
		Reason:       "affiliate_commission",
		Entries: []ledger.Entry{{
			UserID: promoterID, Asset: string(money.AssetCommission), DeltaMinor: commission,
			EntryType: "credit", Remark: "推广佣金 " + order.OrderNumber,
		}},
		ActorUserID: promoterID,
		Metadata: map[string]any{
			"order_number": order.OrderNumber, "commission_id": c.ID, "ratio_bp": ratioBp,
		},
	}, ledger.Options{}); err != nil {
		// 入账失败：撤销明细，保证明细与池子一致。
		_ = r.db.WithContext(ctx).Delete(c).Error
		return 0, err
	}

	if repaid, err := r.repayDebt(ctx, promoterID); err != nil {
		r.logf("佣金抵扣欠款失败", "promoter", promoterID, "err", err)
	} else if repaid > 0 {
		r.logf("佣金已抵扣欠款", "promoter", promoterID, "amount", repaid)
	}
	return commission, nil
}

// RefundCommission 订单退款时冲正佣金：
//   - 记录负向调整并把佣金明细置为 cancelled（幂等，source_key 唯一）；
//   - 事务提交后从佣金池扣回；不足部分记欠款。
func (r *Recorder) RefundCommission(ctx context.Context, orderNumber string) error {
	var list []Commission
	if err := r.db.WithContext(ctx).Where("order_number = ? AND status = 'credited'", orderNumber).Find(&list).Error; err != nil {
		return err
	}
	for _, c := range list {
		sourceKey := adjustmentSourceKey("order-full-refund", orderNumber)
		adj := &Adjustment{
			LedgerID: c.ID, PromoterID: c.PromoterID, AmountMinor: -c.OriginalAmountMinor,
			Reason: "order_refund", SourceKey: sourceKey, CreatedAt: time.Now().UTC(),
			Note: "订单退款冲正 " + orderNumber,
		}
		err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(adj).Error; err != nil {
				return err
			}
			if adj.ID == 0 {
				return nil // 已冲正
			}
			return tx.Model(&Commission{}).Where("id = ? AND status = 'credited'", c.ID).
				Updates(map[string]any{
					"status":                 "cancelled",
					"adjustment_total_minor": gorm.Expr("adjustment_total_minor + ?", -c.OriginalAmountMinor),
				}).Error
		})
		if err != nil {
			return err
		}
		if adj.ID == 0 {
			continue
		}
		if err := r.clawback(ctx, c); err != nil {
			r.logf("佣金追回失败（已记欠款）", "commission", c.ID, "err", err)
		}
	}
	return nil
}

// clawback 从佣金池扣回；不足部分记欠款（幂等）。
func (r *Recorder) clawback(ctx context.Context, c Commission) error {
	remaining := c.OriginalAmountMinor
	if remaining <= 0 {
		return nil
	}
	// 先尝试从池子扣，最多分 5 次。
	for i := 0; i < 5 && remaining > 0; i++ {
		pool := r.commissionPool(ctx, c.PromoterID)
		if pool <= 0 {
			break
		}
		take := remaining
		if take > pool {
			take = pool
		}
		opKey := "commission-refund-clawback:" + itoa64(c.ID) + ":" + itoa64(int64(i))
		_, err := r.led.Post(ctx, &ledger.Command{
			OperationKey: opKey,
			Reason:       "commission_refund",
			Entries: []ledger.Entry{{
				UserID: c.PromoterID, Asset: string(money.AssetCommission), DeltaMinor: -take,
				EntryType: "debit", Remark: "佣金追回 " + c.OrderNumber,
			}},
			ActorUserID: c.PromoterID,
		}, ledger.Options{})
		if err != nil {
			break
		}
		remaining -= take
	}
	if remaining <= 0 {
		return nil
	}
	// 差额记欠款（唯一 source_key 保证幂等）。
	debtKey := adjustmentSourceKey("commission-refund-debt", c.OrderNumber)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		adj := &Adjustment{
			LedgerID: c.ID, PromoterID: c.PromoterID, AmountMinor: -remaining,
			Reason: "refund_debt", SourceKey: debtKey, CreatedAt: time.Now().UTC(),
			Note: "佣金池不足，记欠款",
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(adj).Error; err != nil {
			return err
		}
		if adj.ID == 0 {
			return nil
		}
		return tx.Exec(`
			INSERT INTO commission_debts (user_id, debt_minor, updated_at) VALUES (?, ?, now())
			ON CONFLICT (user_id) DO UPDATE SET debt_minor = commission_debts.debt_minor + EXCLUDED.debt_minor, updated_at = now()`,
			c.PromoterID, remaining).Error
	})
}

// repayDebt 用新入账的佣金抵扣欠款（机会性，非强制）。
func (r *Recorder) repayDebt(ctx context.Context, promoterID int64) (int64, error) {
	var debt int64
	if err := r.db.WithContext(ctx).Raw(
		"SELECT COALESCE(debt_minor,0) FROM commission_debts WHERE user_id = ?", promoterID).Scan(&debt).Error; err != nil {
		return 0, err
	}
	if debt <= 0 {
		return 0, nil
	}
	pool := r.commissionPool(ctx, promoterID)
	if pool <= 0 {
		return 0, nil
	}
	repay := debt
	if repay > pool {
		repay = pool
	}
	_, err := r.led.Post(ctx, &ledger.Command{
		OperationKey: "commission-debt-repay:" + itoa64(promoterID) + ":" + itoa64(time.Now().UnixNano()),
		Reason:       "commission_debt_repay",
		Entries: []ledger.Entry{{
			UserID: promoterID, Asset: string(money.AssetCommission), DeltaMinor: -repay,
			EntryType: "debit", Remark: "佣金抵扣欠款",
		}},
		ActorUserID: promoterID,
	}, ledger.Options{
		Guard: func(_ context.Context, tx *gorm.DB, _ map[int64]map[string]int64) error {
			var cur int64
			if err := tx.Raw("SELECT COALESCE(debt_minor,0) FROM commission_debts WHERE user_id = ? FOR UPDATE",
				promoterID).Scan(&cur).Error; err != nil {
				return err
			}
			if cur < repay {
				return fmt.Errorf("欠款已变化")
			}
			return nil
		},
		Mutation: func(_ context.Context, tx *gorm.DB, _ *ledger.Result) error {
			return tx.Exec(
				"UPDATE commission_debts SET debt_minor = GREATEST(debt_minor - ?, 0), updated_at = now() WHERE user_id = ?",
				repay, promoterID).Error
		},
	})
	if err != nil {
		return 0, err
	}
	return repay, nil
}

// commissionPool 读取佣金池余额。
func (r *Recorder) commissionPool(ctx context.Context, userID int64) int64 {
	var v int64
	_ = r.db.WithContext(ctx).Raw(
		"SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = ? AND asset = 'commission'",
		userID).Scan(&v).Error
	return v
}

// vipLevel 读取用户当前会员等级。
func (r *Recorder) vipLevel(ctx context.Context, userID int64) int {
	return vip.Level(ctx, r.db, userID)
}

func (r *Recorder) logf(msg string, args ...any) {
	if r.aff != nil && r.aff.log != nil {
		r.aff.log.Warn(msg, args...)
	}
}

// roundBp 按基点四舍五入（half-up），全程整数。
func roundBp(amountMinor int64, bp int) int64 {
	if amountMinor <= 0 || bp <= 0 {
		return 0
	}
	// amount * bp / 10000，四舍五入。
	whole := (amountMinor / 10000) * int64(bp)
	rem := (amountMinor % 10000) * int64(bp)
	return whole + (rem+5000)/10000
}

func adjustmentSourceKey(scope, order string) string {
	return scope + ":" + order
}

func itoa64(v int64) string { return money.FormatAssetMust(money.AssetPoints, v) }
