// Package httpx 定义统一响应信封与错误映射。
//
// 对外契约（后台 SPA 与前台共用）：
//
//	成功  {"success":true,"code":"success","data":...,"message":"","request_id":"..."}
//	失败  {"success":false,"code":"error","message":"...","error":{"code":"...","details":{...}},"request_id":"..."}
//
// 业务错误通过 *APIError 携带 HTTP 状态，中间件统一渲染，handler 只返回 error。
//
// Message 是可直接展示给用户的中文文案：写成功时给出结果，失败时说明原因与下一步。
// 原始错误文本只进日志，不要写进 Message（业务校验错误自带的中文文案除外）。
package httpx

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/ledger"
)

// Envelope 是统一响应体。
type Envelope struct {
	Success   bool   `json:"success"`
	Code      string `json:"code,omitempty"`
	Data      any    `json:"data,omitempty"`
	Message   string `json:"message,omitempty"`
	Error     *Error `json:"error,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// Error 描述机器可读错误。
type Error struct {
	Code    string         `json:"code"`
	Details map[string]any `json:"details,omitempty"`
}

// APIError 是带状态码与错误码的业务错误。
type APIError struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

func (e *APIError) Error() string { return e.Message }

// New 构造 APIError。
func New(status int, code, message string, details map[string]any) *APIError {
	return &APIError{Status: status, Code: code, Message: message, Details: details}
}

// 常用错误构造器。
func BadRequest(code, msg string) *APIError { return New(http.StatusBadRequest, code, msg, nil) }
func Unauthorized(msg string) *APIError {
	return New(http.StatusUnauthorized, "unauthorized", msg, nil)
}
func Forbidden(code, msg string) *APIError { return New(http.StatusForbidden, code, msg, nil) }
func NotFound(msg string) *APIError        { return New(http.StatusNotFound, "not_found", msg, nil) }
func Conflict(code, msg string) *APIError  { return New(http.StatusConflict, code, msg, nil) }
func Unprocessable(msg string, details map[string]any) *APIError {
	return New(http.StatusUnprocessableEntity, "validation_failed", msg, details)
}
func TooMany(msg string) *APIError { return New(http.StatusTooManyRequests, "rate_limited", msg, nil) }
func Internal(msg string) *APIError {
	if msg == "" {
		msg = "服务器内部错误"
	}
	return New(http.StatusInternalServerError, "internal_error", msg, nil)
}

// ErrorReporter 记录未归类的内部错误，由装配层注入日志。响应体只给通用文案。
var ErrorReporter = func(err error, requestID string) {}

// FromError 把任意 error 归一成 *APIError。账本错误直接透传其状态码。
func FromError(err error) *APIError {
	if err == nil {
		return nil
	}
	if ae, ok := err.(*APIError); ok {
		return ae
	}
	if le, ok := ledger.IsError(err); ok {
		return New(le.Status, le.Code, le.Message, le.Details)
	}
	var ae *APIError
	if asAPIError(err, &ae) {
		return ae
	}
	// 未归类的错误不把原始文本交给用户，原因由 ErrorReporter 记入日志。
	return Internal("")
}

func asAPIError(err error, target **APIError) bool {
	if e, ok := err.(*APIError); ok {
		*target = e
		return true
	}
	return false
}

// RequestIDKey 是 gin context 中保存请求 id 的键。
const RequestIDKey = "request_id"

// OK 返回成功响应。
func OK(c *gin.Context, data any, message string) {
	c.JSON(http.StatusOK, Envelope{
		Success:   true,
		Code:      "success",
		Data:      data,
		Message:   message,
		RequestID: c.GetString(RequestIDKey),
	})
}

// Fail 返回失败响应。
func Fail(c *gin.Context, err error) {
	ae := FromError(err)
	if ae == nil {
		ae = Internal("")
	}
	if ae.Status >= http.StatusInternalServerError && ae.Code == "internal_error" {
		ErrorReporter(err, c.GetString(RequestIDKey))
	}
	c.AbortWithStatusJSON(ae.Status, Envelope{
		Success:   false,
		Code:      "error",
		Message:   ae.Message,
		Error:     &Error{Code: ae.Code, Details: ae.Details},
		RequestID: c.GetString(RequestIDKey),
	})
}

// Page 是列表响应体。
type Page struct {
	Items    any   `json:"items"`
	Total    int64 `json:"total"`
	Page     int   `json:"page"`
	PageSize int   `json:"page_size"`
}

// NewPage 归一化分页参数并构造响应。
func NewPage(items any, total int64, page, pageSize int) Page {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return Page{Items: items, Total: total, Page: page, PageSize: pageSize}
}

// Paginate 从查询参数解析分页。
func Paginate(c *gin.Context) (page, pageSize int) {
	page = parseIntDefault(c.Query("page"), 1)
	pageSize = parseIntDefault(c.Query("page_size"), 20)
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return page, pageSize
}

func parseIntDefault(s string, fallback int) int {
	n := 0
	if s == "" {
		return fallback
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return fallback
		}
		n = n*10 + int(r-'0')
		if n > 1_000_000 {
			return fallback
		}
	}
	return n
}

// ErrString 便于在日志里拼错误链。
func ErrString(err error) string { return fmt.Sprintf("%v", err) }
