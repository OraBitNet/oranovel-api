package ledger

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"
)

// JSONMap 把 map[string]any 映射到 jsonb 列。
type JSONMap map[string]any

// Value 实现 driver.Valuer。
func (m JSONMap) Value() (driver.Value, error) {
	if m == nil {
		return nil, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// Scan 实现 sql.Scanner。
func (m *JSONMap) Scan(src any) error {
	if src == nil {
		*m = nil
		return nil
	}
	var raw []byte
	switch v := src.(type) {
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		return fmt.Errorf("JSONMap: 不支持的类型 %T", src)
	}
	if len(raw) == 0 {
		*m = nil
		return nil
	}
	return json.Unmarshal(raw, m)
}

// Account 是每个 (user, asset) 的物化余额。它只用于行锁与快速读取，
// 真相始终是分录里最后一条 balance_after_minor；对账任务负责两者一致。
type Account struct {
	UserID       int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	Asset        string    `gorm:"column:asset;primaryKey" json:"asset"`
	BalanceMinor int64     `gorm:"column:balance_minor;not null;default:0" json:"balance_minor"`
	Version      int64     `gorm:"column:version;not null;default:0" json:"version"`
	UpdatedAt    time.Time `gorm:"column:updated_at" json:"updated_at"`
}

func (Account) TableName() string { return "ledger_accounts" }

// Transaction 一次业务提交的头。OperationKey 唯一，PayloadHash 防止同键不同载荷。
type Transaction struct {
	ID           int64     `gorm:"column:id;primaryKey" json:"id"`
	OperationKey string    `gorm:"column:operation_key;uniqueIndex" json:"operation_key"`
	PayloadHash  string    `gorm:"column:payload_hash" json:"payload_hash"`
	Reason       string    `gorm:"column:reason" json:"reason"`
	RefType      string    `gorm:"column:ref_type" json:"ref_type"`
	RefKey       string    `gorm:"column:ref_key" json:"ref_key"`
	ActorUserID  int64     `gorm:"column:actor_user_id" json:"actor_user_id"`
	Metadata     JSONMap   `gorm:"column:metadata;type:jsonb" json:"metadata"`
	IP           string    `gorm:"column:ip" json:"ip,omitempty"`
	UA           string    `gorm:"column:ua" json:"ua,omitempty"`
	CreatedAt    time.Time `gorm:"column:created_at" json:"created_at"`
}

func (Transaction) TableName() string { return "ledger_transactions" }

// EntryRow 是落库分录。
type EntryRow struct {
	ID                 int64     `gorm:"column:id;primaryKey" json:"id"`
	TransactionID      int64     `gorm:"column:transaction_id" json:"transaction_id"`
	LineNo             int       `gorm:"column:line_no" json:"line_no"`
	UserID             int64     `gorm:"column:user_id" json:"user_id"`
	Asset              string    `gorm:"column:asset" json:"asset"`
	EntryType          string    `gorm:"column:entry_type" json:"entry_type"`
	DeltaMinor         int64     `gorm:"column:delta_minor" json:"delta_minor"`
	BalanceAfterMinor  int64     `gorm:"column:balance_after_minor" json:"balance_after_minor"`
	CounterpartyUserID int64     `gorm:"column:counterparty_user_id" json:"counterparty_user_id,omitempty"`
	Remark             string    `gorm:"column:remark" json:"remark,omitempty"`
	CreatedAt          time.Time `gorm:"column:created_at" json:"created_at"`
}

func (EntryRow) TableName() string { return "ledger_entries" }

// FinancialFlow 是对外可展示的资金流水头。分录用视图从 ledger_entries 投影，
// 避免旧版重复落表与资产白名单导致的佣金打款失败。
type FinancialFlow struct {
	ID                  int64     `gorm:"column:id;primaryKey" json:"id"`
	FlowNumber          string    `gorm:"column:flow_number;uniqueIndex" json:"flow_number"`
	OperationKey        string    `gorm:"column:operation_key;uniqueIndex" json:"operation_key"`
	EventType           string    `gorm:"column:event_type" json:"event_type"`
	RefType             string    `gorm:"column:ref_type" json:"ref_type"`
	RefKey              string    `gorm:"column:ref_key" json:"ref_key"`
	OrderNumber         string    `gorm:"column:order_number" json:"order_number,omitempty"`
	WithdrawalNumber    string    `gorm:"column:withdrawal_number" json:"withdrawal_number,omitempty"`
	LedgerTransactionID int64     `gorm:"column:ledger_transaction_id;uniqueIndex" json:"ledger_transaction_id"`
	Metadata            JSONMap   `gorm:"column:metadata;type:jsonb" json:"metadata"`
	CreatedAt           time.Time `gorm:"column:created_at" json:"created_at"`
}

func (FinancialFlow) TableName() string { return "financial_flows" }
