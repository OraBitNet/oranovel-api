package ledger

import (
	"errors"
	"net/http"
)

// errNothingToDo 是内部哨兵：任务型写入（如赠币过期冲正）发现目标行已被
// 其它 worker 处理时返回它，让 runTx 原样透出而不是包装成 CodeDB。
// 它不是业务错误，调用方用 errors.Is 判定后计入 skipped。
var errNothingToDo = errors.New("ledger: nothing to do")

// Error 是账本层的业务错误，携带对外错误码与 HTTP 状态。
// handler 直接把 Status 写进响应，message 已中文化，details 用于给前端补足上下文
// （如余额不足时返回当前余额与所需金额）。
type Error struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Status  int            `json:"-"`
	Details map[string]any `json:"details,omitempty"`
}

func (e *Error) Error() string { return e.Message }

func newError(code, message string, status int, details map[string]any) *Error {
	return &Error{Code: code, Message: message, Status: status, Details: details}
}

// 错误码常量与旧版 WP_Error code 保持一致，便于翻译测试与排查。
const (
	CodeOperationKey        = "ledger_operation_key"
	CodeReason              = "ledger_reason"
	CodeEntries             = "ledger_entries"
	CodeActor               = "ledger_actor"
	CodeAsset               = "ledger_asset"
	CodeEntry               = "ledger_entry"
	CodeTransfer            = "ledger_transfer"
	CodeIdempotencyConflict = "ledger_idempotency_conflict"
	CodeNested              = "ledger_nested"
	CodeDB                  = "ledger_db"
	CodeOverflow            = "ledger_overflow"
	CodeAmount              = "ledger_amount"
	CodeInsufficient        = "insufficient_funds"
)

func errOperationKey() *Error {
	return newError(CodeOperationKey, "账务操作标识无效", http.StatusBadRequest, nil)
}
func errReason() *Error {
	return newError(CodeReason, "账务原因无效", http.StatusBadRequest, nil)
}
func errEntries() *Error {
	return newError(CodeEntries, "账务明细不能为空", http.StatusBadRequest, nil)
}
func errActor() *Error {
	return newError(CodeActor, "账务操作者无效", http.StatusBadRequest, nil)
}
func errAsset() *Error {
	return newError(CodeAsset, "资产类型无效", http.StatusBadRequest, nil)
}
func errEntry() *Error {
	return newError(CodeEntry, "账务明细无效", http.StatusBadRequest, nil)
}
func errConflict() *Error {
	return newError(CodeIdempotencyConflict, "相同操作标识已用于其他账务请求", http.StatusConflict, nil)
}
func errInsufficient(asset string, balance, required int64) *Error {
	code, msg := "balance_insufficient", "余额不足"
	if asset == "points" {
		code, msg = "points_insufficient", "积分不足"
	} else if asset == "commission" {
		code, msg = "commission_insufficient", "佣金余额不足"
	}
	return newError(code, msg, http.StatusPaymentRequired, map[string]any{
		"balance_minor":  balance,
		"required_minor": required,
	})
}

// IsError 判断 err 是否为账本业务错误并取出。
func IsError(err error) (*Error, bool) {
	e, ok := err.(*Error)
	return e, ok
}
