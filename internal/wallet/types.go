package wallet

// ChargeSplitReq describes one idempotent dual-currency charge.
type ChargeSplitReq struct {
	OperationKey  string
	BuyerID       int64
	AuthorID      int64
	TotalCoins    int64
	AuthorSplitBP int64
	BizType       string
	BizTargetID   int64
}

// ChargeResult reports how a charge was funded and the resulting ledger ids.
type ChargeResult struct {
	LedgerEntryID  int64 `json:"ledger_entry_id"`
	TransactionID  int64 `json:"transaction_id"`
	PaidCoinsUsed  int64 `json:"paid_coins_used"`
	BonusCoinsUsed int64 `json:"bonus_coins_used"`
}

// EscrowHoldReq describes an idempotent escrow hold.
type EscrowHoldReq struct {
	OperationKey string
	PayerID      int64
	ReceiverID   int64
	AmountMinor  int64
	CurrencyType string
	BizOrderNo   string
}
