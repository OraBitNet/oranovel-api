package ledger

import (
	"context"
	"net/http"

	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// RoyaltySettleRequest 是「作者稿费结转为可消费余额」的请求。
//
// 稿费科目 royalty_cash 是作者的可提现现金，但它既不能直接下单（服务订单只扣
// balance/佣金），也不能走旧提现通道（withdraw 只认 balance/commission）。
// 在提现网关接通之前，先把稿费在站内转成 balance，作者才能拿去购买封面、
// 剪辑等创作服务——否则稿费是一笔看得见用不了的数字。
type RoyaltySettleRequest struct {
	UserID int64
	// AmountMinor 是本次结转金额（分）。必须 > 0，且不超过 royalty_cash 余额。
	AmountMinor int64
	// OperationKey 是幂等键；同一键重复提交返回原结果，载荷不同返回 409。
	OperationKey string
	ActorUserID  int64
	Metadata     map[string]any
}

// SettleRoyaltyToBalance 把 royalty_cash 结转为 balance（同一用户内部划转）。
//
// 只产生两行分录：royalty_cash 记负、balance 记正，金额相等，借贷天然平衡。
// 余额不足由 applyEntries 的负数守卫统一拦截（402 insufficient_funds），
// 因此这里不再重复查余额——先查后改会在并发下留出竞态窗口。
func (s *Service) SettleRoyaltyToBalance(ctx context.Context, req *RoyaltySettleRequest,
	opts Options) (*Result, error) {
	if req == nil || req.UserID <= 0 {
		return nil, newError(CodeEntry, "用户无效", http.StatusBadRequest, nil)
	}
	if req.AmountMinor <= 0 {
		return nil, newError(CodeAmount, "结转金额必须大于 0", http.StatusBadRequest, nil)
	}
	meta := req.Metadata
	if meta == nil {
		meta = map[string]any{}
	}
	meta["amount_minor"] = req.AmountMinor

	actor := req.ActorUserID
	if actor <= 0 {
		actor = req.UserID
	}
	cmd := &Command{
		OperationKey: req.OperationKey,
		Reason:       "royalty_settle",
		Entries: []Entry{
			{
				UserID: req.UserID, Asset: string(money.AssetRoyaltyCash), DeltaMinor: -req.AmountMinor,
				EntryType: "royalty_settle", Remark: "稿费结转为余额",
			},
			{
				UserID: req.UserID, Asset: string(money.AssetBalance), DeltaMinor: req.AmountMinor,
				EntryType: "credit", Remark: "稿费结转收入",
			},
		},
		RefType:     "royalty_settle",
		RefKey:      req.OperationKey,
		ActorUserID: actor,
		Metadata:    meta,
	}
	return s.Post(ctx, cmd, opts)
}
