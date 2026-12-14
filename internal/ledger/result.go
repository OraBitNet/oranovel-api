package ledger

// PostedEntry 是落库后的一行分录（带数据库 id 与实际余额快照）。
type PostedEntry struct {
	ID                 int64  `json:"id"`
	TransactionID      int64  `json:"transaction_id"`
	LineNo             int    `json:"line_no"`
	UserID             int64  `json:"user_id"`
	Asset              string `json:"asset"`
	EntryType          string `json:"entry_type"`
	DeltaMinor         int64  `json:"delta_minor"`
	BalanceAfterMinor  int64  `json:"balance_after_minor"`
	CounterpartyUserID int64  `json:"counterparty_user_id,omitempty"`
	Remark             string `json:"remark,omitempty"`
}

// Result 一次账务提交的结果。Replayed 表示命中了既有操作键并原样返回。
type Result struct {
	TransactionID int64                      `json:"transaction_id"`
	Replayed      bool                       `json:"replayed"`
	Entries       []PostedEntry              `json:"entries"`
	Balances      map[int64]map[string]int64 `json:"balances"`
	FlowNumber    string                     `json:"flow_number"`
}

// Balance 读取结果中的某用户某资产余额，缺省为 0。
func (r *Result) Balance(userID int64, asset string) int64 {
	if r == nil || r.Balances == nil {
		return 0
	}
	return r.Balances[userID][asset]
}
