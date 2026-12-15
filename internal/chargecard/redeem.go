package chargecard

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ident"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/membership"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// RedeemResult 兑换结果。金额 / 积分的展示文本由 handler 生成。
type RedeemResult struct {
	Type        string `json:"type"`
	AmountMinor int64  `json:"amount_minor"`
	Points      int64  `json:"points"`
	VIPLevel    int    `json:"vip_level"`
	VIPDays     int    `json:"vip_days"`
	Replayed    bool   `json:"replayed"`
}

// errCardInvalid 是「卡号不存在 / 卡密错误」的统一错误，避免泄露卡是否存在。
func errCardInvalid() error {
	return httpx.BadRequest("card_invalid", "卡号或卡密错误")
}

// Redeem 兑换卡密。卡号不存在或卡密错误统一返回 card_invalid；同一用户重复
// 提交已由本人兑换的卡返回成功并标记 Replayed，不重复入账。
func (s *Service) Redeem(ctx context.Context, userID int64, cardNo, password string) (*RedeemResult, error) {
	if s.led == nil {
		return nil, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "兑换码服务不可用", nil)
	}
	cardNo = strings.ToUpper(strings.TrimSpace(cardNo))
	password = strings.TrimSpace(password)
	if cardNo == "" || password == "" {
		return nil, errCardInvalid()
	}
	hash := sha256hex(password)

	var out *RedeemResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var card payment.ChargeCard
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("card_no = ?", cardNo).Take(&card).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errCardInvalid()
		}
		if err != nil {
			return err
		}
		if card.PasswordHash != hash {
			return errCardInvalid()
		}

		now := time.Now().UTC()
		switch card.Status {
		case StatusUsed:
			if card.UsedBy == userID {
				// 同一用户重复兑换：幂等成功，不重复履约。
				out = resultFor(&card, true)
				return nil
			}
			return httpx.BadRequest("card_used", "该卡密已被使用")
		case StatusDisabled:
			return httpx.BadRequest("card_disabled", "该卡密已停用")
		case StatusExpired:
			return httpx.BadRequest("card_expired", "该卡密已过期")
		}
		if card.ExpiresAt != nil && !card.ExpiresAt.After(now) {
			return httpx.BadRequest("card_expired", "该卡密已过期")
		}

		// CAS 置为已使用：并发下只有一个赢家。
		res := tx.Model(&payment.ChargeCard{}).
			Where("id = ? AND status = ?", card.ID, StatusActive).
			Updates(map[string]any{
				"status": StatusUsed, "used_by": userID, "used_at": now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return httpx.BadRequest("card_used", "该卡密已被使用")
		}

		if err := s.fulfill(ctx, tx, &card, userID); err != nil {
			return err
		}
		out = resultFor(&card, false)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// fulfill 在兑换事务内履约：coins 入账 coins_paid、points 入账 points、vip 授予会员。
func (s *Service) fulfill(ctx context.Context, tx *gorm.DB, card *payment.ChargeCard, userID int64) error {
	opKey := ident.Deterministic("charge-card", card.CardNo)
	switch card.Type {
	case TypeCoins, "balance": // 兼容旧 type=balance，视同 coins
		if card.AmountMinor <= 0 {
			return httpx.BadRequest("card_invalid", "卡密金额无效")
		}
		_, err := s.led.PostInTx(ctx, tx, &ledger.Command{
			OperationKey: opKey,
			Reason:       "charge_card",
			Entries: []ledger.Entry{{
				UserID: userID, Asset: string(money.AssetCoinsPaid), DeltaMinor: card.AmountMinor,
				EntryType: "coins_credit", Remark: "卡密兑换",
			}},
			RefType: "charge_card", RefKey: card.CardNo, ActorUserID: userID,
			Metadata: map[string]any{"card_no": card.CardNo},
		}, ledger.Options{})
		return err
	case TypePoints:
		if card.Points <= 0 {
			return httpx.BadRequest("card_invalid", "卡密积分无效")
		}
		_, err := s.led.PostInTx(ctx, tx, &ledger.Command{
			OperationKey: opKey,
			Reason:       "charge_card",
			Entries: []ledger.Entry{{
				UserID: userID, Asset: string(money.AssetPoints), DeltaMinor: card.Points,
				EntryType: "credit", Remark: "卡密兑换",
			}},
			RefType: "charge_card", RefKey: card.CardNo, ActorUserID: userID,
			Metadata: map[string]any{"card_no": card.CardNo},
		}, ledger.Options{})
		return err
	case TypeVIP:
		return membership.Grant(tx, userID, int(card.VIPLevel), card.VIPDays, false, "redeem", "charge_card", "卡密 "+card.CardNo)
	default:
		return httpx.BadRequest("card_invalid", "卡密类型无效")
	}
}

// resultFor 按卡类型构造兑换结果。replayed 表示同一用户的幂等重放。
func resultFor(card *payment.ChargeCard, replayed bool) *RedeemResult {
	out := &RedeemResult{Replayed: replayed}
	switch card.Type {
	case TypeCoins, "balance":
		out.Type = TypeCoins
		out.AmountMinor = card.AmountMinor
	case TypePoints:
		out.Type = TypePoints
		out.Points = card.Points
	case TypeVIP:
		out.Type = TypeVIP
		out.VIPLevel = int(card.VIPLevel)
		out.VIPDays = card.VIPDays
	default:
		out.Type = card.Type
	}
	return out
}
