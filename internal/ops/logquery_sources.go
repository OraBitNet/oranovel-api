package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// queryAudit 查询 audit_logs。
func (q *LogQuerier) queryAudit(ctx context.Context, f LogFilter) (LogPage, error) {
	page := LogPage{Items: []LogItem{}, Page: f.Page, PageSize: f.PageSize}
	if q.db == nil {
		return page, nil
	}
	db := q.db.WithContext(ctx).Table("audit_logs")

	if f.Category != "" {
		db = db.Where("category = ?", f.Category)
	} else {
		// 未指定分类时只查操作与安全两类，避免把未来新增分类混进来。
		db = db.Where("category IN ?", []string{CategoryOperation, CategorySecurity})
	}
	if f.Severity != "" {
		db = db.Where("severity = ?", f.Severity)
	}
	if f.Action != "" {
		db = db.Where("action LIKE ?", f.Action+"%")
	}
	if f.ActorID > 0 {
		db = db.Where("actor_id = ?", f.ActorID)
	}
	if f.RequestID != "" {
		db = db.Where("request_id = ?", f.RequestID)
	}
	if f.BusinessID != "" {
		db = db.Where("target_id = ? OR action = ?", f.BusinessID, f.BusinessID)
	}
	if !f.From.IsZero() {
		db = db.Where("created_at >= ?", f.From)
	}
	if !f.To.IsZero() {
		db = db.Where("created_at <= ?", f.To)
	}
	if f.Keyword != "" {
		like := "%" + f.Keyword + "%"
		db = db.Where("action ILIKE ? OR target_type ILIKE ? OR target_id ILIKE ? OR payload::text ILIKE ?",
			like, like, like, like)
	}

	var total int64
	if err := db.Count(&total).Error; err != nil {
		return page, err
	}
	page.Total = total

	var rows []struct {
		ID         int64     `gorm:"column:id"`
		ActorID    int64     `gorm:"column:actor_id"`
		Action     string    `gorm:"column:action"`
		TargetType string    `gorm:"column:target_type"`
		TargetID   string    `gorm:"column:target_id"`
		Payload    []byte    `gorm:"column:payload"`
		Category   string    `gorm:"column:category"`
		Severity   string    `gorm:"column:severity"`
		RequestID  string    `gorm:"column:request_id"`
		Result     string    `gorm:"column:result"`
		CreatedAt  time.Time `gorm:"column:created_at"`
	}
	err := db.Select("id, actor_id, action, target_type, target_id, payload, category, severity, request_id, result, created_at").
		Order("created_at DESC, id DESC").
		Offset((f.Page - 1) * f.PageSize).Limit(f.PageSize).
		Scan(&rows).Error
	if err != nil {
		return page, err
	}

	for _, r := range rows {
		payload := decodeJSONMap(r.Payload)
		page.Items = append(page.Items, LogItem{
			ID:         strconv.FormatInt(r.ID, 10),
			Time:       r.CreatedAt,
			Category:   r.Category,
			Severity:   r.Severity,
			ActorID:    r.ActorID,
			Action:     r.Action,
			TargetType: r.TargetType,
			TargetID:   r.TargetID,
			RequestID:  r.RequestID,
			Result:     r.Result,
			Summary:    auditSummary(r.Action, r.TargetType, r.TargetID),
			Source:     "audit_logs",
			Metadata:   RedactMap(payload),
		})
	}
	return page, nil
}

// getAudit 读取单条审计日志。
func (q *LogQuerier) getAudit(ctx context.Context, category, id string) (LogItem, bool, error) {
	if q.db == nil {
		return LogItem{}, false, nil
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return LogItem{}, false, nil
	}
	var row struct {
		ID         int64     `gorm:"column:id"`
		ActorID    int64     `gorm:"column:actor_id"`
		Action     string    `gorm:"column:action"`
		TargetType string    `gorm:"column:target_type"`
		TargetID   string    `gorm:"column:target_id"`
		IP         string    `gorm:"column:ip"`
		UA         string    `gorm:"column:ua"`
		Payload    []byte    `gorm:"column:payload"`
		Category   string    `gorm:"column:category"`
		Severity   string    `gorm:"column:severity"`
		RequestID  string    `gorm:"column:request_id"`
		Result     string    `gorm:"column:result"`
		CreatedAt  time.Time `gorm:"column:created_at"`
	}
	err = q.db.WithContext(ctx).Table("audit_logs").Where("id = ?", n).Take(&row).Error
	if err != nil {
		return LogItem{}, false, nil
	}
	meta := decodeJSONMap(row.Payload)
	meta["ip"] = row.IP
	meta["ua"] = row.UA
	return LogItem{
		ID:         strconv.FormatInt(row.ID, 10),
		Time:       row.CreatedAt,
		Category:   row.Category,
		Severity:   row.Severity,
		ActorID:    row.ActorID,
		Action:     row.Action,
		TargetType: row.TargetType,
		TargetID:   row.TargetID,
		RequestID:  row.RequestID,
		Result:     row.Result,
		Summary:    auditSummary(row.Action, row.TargetType, row.TargetID),
		Source:     "audit_logs",
		Metadata:   RedactMap(meta),
	}, true, nil
}

// queryRing 查询进程内存环。
func (q *LogQuerier) queryRing(f LogFilter) LogPage {
	page := LogPage{Items: []LogItem{}, Page: f.Page, PageSize: f.PageSize}
	if q.ring == nil {
		return page
	}
	entries, total := q.ring.Query(RingQuery{
		Level:     f.Severity,
		Keyword:   f.Keyword,
		RequestID: f.RequestID,
		From:      f.From,
		To:        f.To,
		Offset:    (f.Page - 1) * f.PageSize,
		Limit:     f.PageSize,
	})
	page.Total = int64(total)
	for _, e := range entries {
		page.Items = append(page.Items, ringToItem(e))
	}
	return page
}

func ringToItem(e RingEntry) LogItem {
	action := "log." + e.Level
	return LogItem{
		ID:        strconv.FormatInt(e.Seq, 10),
		Time:      e.Time,
		Category:  CategorySystem,
		Severity:  e.Level,
		Action:    action,
		RequestID: e.RequestID,
		Summary:   e.Message,
		Source:    "process_ring",
		Metadata:  RedactMap(e.Attrs),
	}
}

// queryTasks 查询 Redis 任务日志。
func (q *LogQuerier) queryTasks(ctx context.Context, f LogFilter) LogPage {
	page := LogPage{Items: []LogItem{}, Page: f.Page, PageSize: f.PageSize}
	if q.tasks == nil || !q.tasks.Enabled() {
		return page
	}
	// 任务日志有界（默认 2000 条），一次全取后在内存里过滤与分页。
	events, err := q.tasks.List(ctx, q.tasks.size)
	if err != nil {
		return page
	}
	matched := make([]LogItem, 0, len(events))
	for _, e := range events {
		if !f.From.IsZero() && e.At.Before(f.From) {
			continue
		}
		if !f.To.IsZero() && e.At.After(f.To) {
			continue
		}
		if f.Keyword != "" && !taskEventContains(e, f.Keyword) {
			continue
		}
		if f.BusinessID != "" && e.ID != f.BusinessID {
			continue
		}
		if f.Action != "" && !strings.HasPrefix(e.Type, f.Action) {
			continue
		}
		matched = append(matched, taskToItem(e))
	}
	page.Total = int64(len(matched))
	start := (f.Page - 1) * f.PageSize
	if start >= len(matched) {
		return page
	}
	end := start + f.PageSize
	if end > len(matched) {
		end = len(matched)
	}
	page.Items = matched[start:end]
	return page
}

func taskToItem(e TaskEvent) LogItem {
	sev := "info"
	result := "success"
	switch e.Status {
	case "start":
		sev = "debug"
		result = ""
	case "retry":
		sev = "warn"
		result = "retry"
	case "failure":
		sev = "error"
		result = "failure"
	}
	summary := fmt.Sprintf("%s %s", e.Type, e.Status)
	if e.DurationMS > 0 {
		summary += fmt.Sprintf("（%d ms）", e.DurationMS)
	}
	if e.Error != "" {
		summary += "：" + e.Error
	}
	return LogItem{
		ID:       e.ID,
		Time:     e.At,
		Category: CategoryTask,
		Severity: sev,
		Action:   e.Type,
		Result:   result,
		Summary:  summary,
		Source:   "redis:ops:tasklog",
		Metadata: RedactMap(map[string]any{
			"queue":       e.Queue,
			"status":      e.Status,
			"duration_ms": e.DurationMS,
			"retried":     e.Retried,
			"error":       e.Error,
		}),
	}
}

func taskEventContains(e TaskEvent, kw string) bool {
	return containsFold(e.ID, kw) || containsFold(e.Type, kw) ||
		containsFold(e.Queue, kw) || containsFold(e.Error, kw) ||
		containsFold(e.Status, kw)
}

// queryFinancial 查询资金事实表（只读）。
func (q *LogQuerier) queryFinancial(ctx context.Context, f LogFilter) (LogPage, error) {
	page := LogPage{Items: []LogItem{}, Page: f.Page, PageSize: f.PageSize}
	if q.db == nil {
		return page, nil
	}
	db := q.db.WithContext(ctx).Table("financial_flows")
	if f.BusinessID != "" {
		db = db.Where("flow_number = ? OR order_number = ? OR operation_key = ?",
			f.BusinessID, f.BusinessID, f.BusinessID)
	}
	if f.Action != "" {
		db = db.Where("event_type LIKE ?", f.Action+"%")
	}
	if !f.From.IsZero() {
		db = db.Where("created_at >= ?", f.From)
	}
	if !f.To.IsZero() {
		db = db.Where("created_at <= ?", f.To)
	}
	if f.Keyword != "" {
		like := "%" + f.Keyword + "%"
		db = db.Where("flow_number ILIKE ? OR order_number ILIKE ? OR ref_key ILIKE ? OR operation_key ILIKE ?",
			like, like, like, like)
	}

	var total int64
	if err := db.Count(&total).Error; err != nil {
		return page, err
	}
	page.Total = total

	var rows []struct {
		ID           int64     `gorm:"column:id"`
		FlowNumber   string    `gorm:"column:flow_number"`
		OperationKey string    `gorm:"column:operation_key"`
		EventType    string    `gorm:"column:event_type"`
		RefType      string    `gorm:"column:ref_type"`
		RefKey       string    `gorm:"column:ref_key"`
		OrderNumber  string    `gorm:"column:order_number"`
		Withdrawal   string    `gorm:"column:withdrawal_number"`
		LedgerTxID   int64     `gorm:"column:ledger_transaction_id"`
		Metadata     []byte    `gorm:"column:metadata"`
		CreatedAt    time.Time `gorm:"column:created_at"`
	}
	err := db.Select(`id, flow_number, operation_key, event_type, ref_type, ref_key,
			order_number, withdrawal_number, ledger_transaction_id, metadata, created_at`).
		Order("created_at DESC, id DESC").
		Offset((f.Page - 1) * f.PageSize).Limit(f.PageSize).
		Scan(&rows).Error
	if err != nil {
		return page, err
	}

	for _, r := range rows {
		meta := decodeJSONMap(r.Metadata)
		meta["flow_number"] = r.FlowNumber
		meta["operation_key"] = r.OperationKey
		meta["order_number"] = r.OrderNumber
		meta["withdrawal_number"] = r.Withdrawal
		meta["ref_type"] = r.RefType
		meta["ref_key"] = r.RefKey
		meta["ledger_transaction_id"] = r.LedgerTxID
		page.Items = append(page.Items, LogItem{
			ID:         strconv.FormatInt(r.ID, 10),
			Time:       r.CreatedAt,
			Category:   CategoryFinancial,
			Severity:   "info",
			Action:     r.EventType,
			TargetType: r.RefType,
			TargetID:   r.RefKey,
			Result:     "success",
			Summary:    financialSummary(r.EventType, r.FlowNumber, r.OrderNumber),
			Source:     "financial_flows",
			Metadata:   RedactMap(meta),
		})
	}
	return page, nil
}

// getFinancial 读取单条资金流水，并联查分录。
func (q *LogQuerier) getFinancial(ctx context.Context, id string) (LogItem, bool, error) {
	if q.db == nil {
		return LogItem{}, false, nil
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return LogItem{}, false, nil
	}
	var row struct {
		ID           int64     `gorm:"column:id"`
		FlowNumber   string    `gorm:"column:flow_number"`
		OperationKey string    `gorm:"column:operation_key"`
		EventType    string    `gorm:"column:event_type"`
		RefType      string    `gorm:"column:ref_type"`
		RefKey       string    `gorm:"column:ref_key"`
		OrderNumber  string    `gorm:"column:order_number"`
		Withdrawal   string    `gorm:"column:withdrawal_number"`
		LedgerTxID   int64     `gorm:"column:ledger_transaction_id"`
		Metadata     []byte    `gorm:"column:metadata"`
		CreatedAt    time.Time `gorm:"column:created_at"`
	}
	err = q.db.WithContext(ctx).Table("financial_flows").Where("id = ?", n).Take(&row).Error
	if err != nil {
		return LogItem{}, false, nil
	}

	// 分录来自视图 financial_flow_entries（与账本分录同源，不复制数据）。
	type entryRow struct {
		UserID       int64  `gorm:"column:user_id"`
		Asset        string `gorm:"column:asset"`
		Direction    string `gorm:"column:direction"`
		EntryType    string `gorm:"column:entry_type"`
		DeltaMinor   int64  `gorm:"column:delta_minor"`
		BalanceAfter int64  `gorm:"column:balance_after_minor"`
		LineNo       int    `gorm:"column:line_no"`
	}
	var entries []entryRow
	_ = q.db.WithContext(ctx).Table("financial_flow_entries").
		Where("flow_id = ?", row.ID).Order("line_no").Scan(&entries).Error

	entryList := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		entryList = append(entryList, map[string]any{
			"line_no": e.LineNo, "user_id": e.UserID, "asset": e.Asset,
			"direction": e.Direction, "entry_type": e.EntryType,
			"delta_minor": e.DeltaMinor, "balance_after_minor": e.BalanceAfter,
		})
	}

	meta := decodeJSONMap(row.Metadata)
	meta["flow_number"] = row.FlowNumber
	meta["operation_key"] = row.OperationKey
	meta["order_number"] = row.OrderNumber
	meta["withdrawal_number"] = row.Withdrawal
	meta["ledger_transaction_id"] = row.LedgerTxID
	meta["entries"] = entryList

	return LogItem{
		ID:         strconv.FormatInt(row.ID, 10),
		Time:       row.CreatedAt,
		Category:   CategoryFinancial,
		Severity:   "info",
		Action:     row.EventType,
		TargetType: row.RefType,
		TargetID:   row.RefKey,
		Result:     "success",
		Summary:    financialSummary(row.EventType, row.FlowNumber, row.OrderNumber),
		Source:     "financial_flows",
		Metadata:   RedactMap(meta),
	}, true, nil
}

func decodeJSONMap(b []byte) map[string]any {
	if len(b) == 0 {
		return map[string]any{}
	}
	out := map[string]any{}
	if err := json.Unmarshal(b, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

func auditSummary(action, targetType, targetID string) string {
	s := action
	if targetType != "" {
		s += " → " + targetType
		if targetID != "" {
			s += "#" + targetID
		}
	}
	return s
}

func financialSummary(eventType, flowNumber, orderNumber string) string {
	s := eventType + " " + flowNumber
	if orderNumber != "" {
		s += "（订单 " + orderNumber + "）"
	}
	return s
}
