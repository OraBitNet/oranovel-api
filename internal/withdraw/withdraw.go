// Package withdraw 实现提现申请与状态流转。
//
// 规则（对齐旧版业务语义）：
//   - 来源 balance（余额）或 commission（佣金池）；
//   - 手续费按费率向下取整，净额必须 ≥ 1 分；
//   - 同一来源同时只能有一笔在途（pending/processing）；
//   - 站点时区的「日窗口」限制每日笔数与金额；
//   - 申请时锁定冻结 gross（账本扣款 reason=withdraw_hold）；
//   - 驳回时把 gross 退回原来源；完成时只更新状态并写打款流水。
package withdraw

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// 状态。
const (
	StatusPending    = "pending"
	StatusProcessing = "processing"
	StatusCompleted  = "completed"
	StatusRejected   = "rejected"
)

// Withdrawal 对应 withdrawals 表。
type Withdrawal struct {
	ID                  int64      `gorm:"column:id;primaryKey" json:"id"`
	WithdrawalNumber    string     `gorm:"column:withdrawal_number" json:"withdrawal_number"`
	UserID              int64      `gorm:"column:user_id" json:"user_id"`
	Source              string     `gorm:"column:source" json:"source"`
	GrossMinor          int64      `gorm:"column:gross_minor" json:"gross_minor"`
	FeeMinor            int64      `gorm:"column:fee_minor" json:"fee_minor"`
	NetMinor            int64      `gorm:"column:net_minor" json:"net_minor"`
	Method              string     `gorm:"column:method" json:"method"`
	AccountInfo         JSONMap    `gorm:"column:account_info;type:jsonb" json:"account_info"`
	Status              string     `gorm:"column:status" json:"status"`
	OperationKey        *string    `gorm:"column:operation_key" json:"-"`
	StatusOperations    JSONMap    `gorm:"column:status_operations;type:jsonb" json:"-"`
	LedgerTransactionID *int64     `gorm:"column:ledger_transaction_id" json:"-"`
	Note                string     `gorm:"column:note" json:"note"`
	CreatedAt           time.Time  `gorm:"column:created_at" json:"created_at"`
	ProcessedAt         *time.Time `gorm:"column:processed_at" json:"processed_at,omitempty"`
}

// TableName 固定表名。
func (Withdrawal) TableName() string { return "withdrawals" }

// Settings 提现设置。
type Settings struct {
	Enabled    bool
	MinAmount  int64 // 最低提现金额（minor）
	FeeRate    int   // 手续费率百分比（0–50，向下取整）
	DailyCount int   // 每日最多笔数（0 = 不限）
	DailyLimit int64 // 每日金额上限（minor，0 = 不限）
	ResetTime  string
	Timezone   *time.Location
}

// Service 提现服务。
type Service struct {
	db         *gorm.DB
	led        *ledger.Service
	log        *slog.Logger
	loc        *time.Location
	settingsFn func(ctx context.Context) Settings
}

// NewService 构造提现服务。
func NewService(db *gorm.DB, led *ledger.Service, log *slog.Logger, loc *time.Location, settingsFn func(ctx context.Context) Settings) *Service {
	if loc == nil {
		loc = time.UTC
	}
	return &Service{db: db, led: led, log: log, loc: loc, settingsFn: settingsFn}
}

// CreateInput 申请参数。
type CreateInput struct {
	UserID       int64
	Source       string
	GrossMinor   int64
	Method       string
	Account      map[string]any
	OperationKey string
}

// CreateResult 申请结果。
type CreateResult struct {
	Withdrawal *Withdrawal
	Replayed   bool
}

// Create 申请提现。
func (s *Service) Create(ctx context.Context, in CreateInput) (*CreateResult, error) {
	st := s.settingsFn(ctx)
	if !st.Enabled {
		return nil, httpx.BadRequest("withdraw_disabled", "提现功能未开启")
	}
	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = "balance"
	}
	if source != "balance" && source != "commission" {
		return nil, httpx.BadRequest("invalid_source", "提现来源无效")
	}
	if in.GrossMinor <= 0 {
		return nil, httpx.BadRequest("invalid_amount", "提现金额必须大于 0")
	}
	if st.MinAmount > 0 && in.GrossMinor < st.MinAmount {
		return nil, httpx.BadRequest("below_minimum", "低于最低提现金额 "+money.FormatDecimal(st.MinAmount))
	}
	rate := st.FeeRate
	if rate < 0 {
		rate = 0
	}
	if rate > 50 {
		rate = 50
	}
	fee, err := money.PercentFloor(in.GrossMinor, rate)
	if err != nil {
		return nil, err
	}
	net := in.GrossMinor - fee
	if net < 1 {
		return nil, httpx.BadRequest("net_too_small", "扣除手续费后金额不足 1 分")
	}
	opKey := strings.TrimSpace(in.OperationKey)
	if opKey == "" {
		opKey = "withdraw:" + money.NewNumber(time.Now(), s.loc)
	}
	reqHash := requestHash(in, fee, rate)

	// 幂等：同 operation_key 已存在。
	var existing Withdrawal
	err = s.db.WithContext(ctx).Where("operation_key = ?", opKey).Take(&existing).Error
	if err == nil {
		if h, _ := existing.AccountInfo["request_hash"].(string); h != reqHash {
			return nil, httpx.Conflict("withdraw_idempotency_conflict", "相同操作标识已用于其他提现请求")
		}
		return &CreateResult{Withdrawal: &existing, Replayed: true}, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	asset := money.AssetBalance
	if source == "commission" {
		asset = money.AssetCommission
	}
	number := money.NewNumber(time.Now(), s.loc)
	var created *Withdrawal

	_, err = s.led.Post(ctx, &ledger.Command{
		OperationKey: "withdraw-hold:" + opKey,
		Reason:       "withdraw_hold",
		Entries: []ledger.Entry{{
			UserID: in.UserID, Asset: string(asset), DeltaMinor: -in.GrossMinor,
			EntryType: "withdraw_hold", Remark: "提现冻结",
		}},
		ActorUserID: in.UserID,
		Metadata: map[string]any{
			"source": source, "gross_minor": in.GrossMinor, "fee_minor": fee,
			"net_minor": net, "withdrawal_number": number,
		},
	}, ledger.Options{
		Guard: func(gctx context.Context, tx *gorm.DB, _ map[int64]map[string]int64) error {
			// 同一来源只允许一笔在途。
			var open int64
			if err := tx.Raw(`SELECT COUNT(*) FROM withdrawals WHERE user_id = ? AND source = ? AND status IN ('pending','processing')`,
				in.UserID, source).Scan(&open).Error; err != nil {
				return err
			}
			if open > 0 {
				return httpx.Conflict("withdraw_pending", "已有一笔提现在处理中")
			}
			if err := s.checkDailyWindow(tx, in.UserID, source, in.GrossMinor, st); err != nil {
				return err
			}
			return nil
		},
		Mutation: func(mctx context.Context, tx *gorm.DB, _ *ledger.Result) error {
			accountInfo := JSONMap{}
			for k, v := range in.Account {
				accountInfo[k] = v
			}
			accountInfo["source"] = source
			accountInfo["gross_minor"] = in.GrossMinor
			accountInfo["fee_rate"] = rate
			accountInfo["operation_key"] = opKey
			accountInfo["request_hash"] = reqHash
			accountInfo["status_operations"] = map[string]any{}
			w := &Withdrawal{
				WithdrawalNumber: number, UserID: in.UserID, Source: source,
				GrossMinor: in.GrossMinor, FeeMinor: fee, NetMinor: net,
				Method: strings.TrimSpace(in.Method), AccountInfo: accountInfo,
				Status: StatusPending, OperationKey: &opKey,
				StatusOperations: JSONMap{}, CreatedAt: time.Now().UTC(),
			}
			if err := tx.Create(w).Error; err != nil {
				return err
			}
			created = w
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	return &CreateResult{Withdrawal: created}, nil
}

// checkDailyWindow 校验站点时区的日窗口限额。
func (s *Service) checkDailyWindow(tx *gorm.DB, userID int64, source string, gross int64, st Settings) error {
	start, end := dailyWindow(time.Now(), st.ResetTime, s.loc)
	var count int64
	var total int64
	err := tx.Raw(`
		SELECT COUNT(*), COALESCE(SUM(gross_minor),0) FROM withdrawals
		WHERE user_id = ? AND source = ? AND created_at >= ? AND created_at < ?`,
		userID, source, start, end).Row().Scan(&count, &total)
	if err != nil {
		return err
	}
	if st.DailyCount > 0 && count >= int64(st.DailyCount) {
		return httpx.Conflict("withdraw_count_limit", fmt.Sprintf("今日提现次数已达上限（%d 笔）", st.DailyCount))
	}
	if st.DailyLimit > 0 && total+gross > st.DailyLimit {
		return httpx.Conflict("withdraw_amount_limit", "超过今日提现额度")
	}
	return nil
}

// dailyWindow 计算站点时区下的「日窗口」：从重置时间开始，跨度为 24 小时。
func dailyWindow(now time.Time, resetTime string, loc *time.Location) (time.Time, time.Time) {
	if loc == nil {
		loc = time.UTC
	}
	local := now.In(loc)
	rh, rm := parseResetTime(resetTime)
	start := time.Date(local.Year(), local.Month(), local.Day(), rh, rm, 0, 0, loc)
	if local.Before(start) {
		start = start.AddDate(0, 0, -1)
	}
	return start.UTC(), start.Add(24 * time.Hour).UTC()
}

func parseResetTime(v string) (int, int) {
	parts := strings.Split(strings.TrimSpace(v), ":")
	if len(parts) != 2 {
		return 0, 0
	}
	h, err1 := parseInt(parts[0])
	m, err2 := parseInt(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0
	}
	return h, m
}

func parseInt(s string) (int, error) {
	n := 0
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("not digit")
		}
		n = n*10 + int(r-'0')
	}
	return n, nil
}

// ChangeStatus 流转提现状态。
func (s *Service) ChangeStatus(ctx context.Context, id int64, status, note, operationKey string) (*Withdrawal, error) {
	if status != StatusProcessing && status != StatusCompleted && status != StatusRejected {
		return nil, httpx.BadRequest("invalid_status", "状态无效")
	}
	var w Withdrawal
	if err := s.db.WithContext(ctx).Take(&w, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("提现记录不存在")
		}
		return nil, err
	}
	opKey := strings.TrimSpace(operationKey)
	if opKey == "" {
		opKey = "withdraw-status:" + money.NewNumber(time.Now(), s.loc)
	}
	hash := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%s", id, status, note)))
	payloadHash := hex.EncodeToString(hash[:])

	// 幂等必须先于状态机校验：同一操作键 + 同载荷的重放应直接成功，
	// 即使目标状态已经达成（否则重试会因为「rejected→rejected」被判非法）。
	if ops, ok := w.StatusOperations[opKey].(map[string]any); ok {
		if h, _ := ops["payload_hash"].(string); h != payloadHash {
			return nil, httpx.Conflict("withdraw_idempotency_conflict", "相同操作标识已用于其他状态变更")
		}
		return &w, nil
	}
	if !canTransition(w.Status, status) {
		return nil, httpx.Conflict("invalid_transition", fmt.Sprintf("不允许从 %s 变为 %s", w.Status, status))
	}

	switch status {
	case StatusProcessing:
		if err := s.applyStatusUpdate(ctx, &w, status, note, opKey, payloadHash); err != nil {
			return nil, err
		}
	case StatusRejected:
		// 驳回：退回 gross 到原来源。
		asset := money.AssetBalance
		if w.Source == "commission" {
			asset = money.AssetCommission
		}
		_, err := s.led.Post(ctx, &ledger.Command{
			OperationKey: "withdraw-refund:" + w.WithdrawalNumber,
			Reason:       "withdraw_refund",
			Entries: []ledger.Entry{{
				UserID: w.UserID, Asset: string(asset), DeltaMinor: w.GrossMinor,
				EntryType: "withdraw_refund", Remark: "提现驳回退回",
			}},
			ActorUserID: w.UserID,
			Metadata:    map[string]any{"withdrawal_number": w.WithdrawalNumber},
		}, ledger.Options{
			Mutation: func(_ context.Context, tx *gorm.DB, _ *ledger.Result) error {
				return s.applyStatusUpdateTx(tx, &w, status, note, opKey, payloadHash)
			},
		})
		if err != nil {
			return nil, err
		}
	case StatusCompleted:
		if err := s.applyStatusUpdate(ctx, &w, status, note, opKey, payloadHash); err != nil {
			return nil, err
		}
	}
	return &w, nil
}

func (s *Service) applyStatusUpdate(ctx context.Context, w *Withdrawal, status, note, opKey, hash string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.applyStatusUpdateTx(tx, w, status, note, opKey, hash)
	})
}

func (s *Service) applyStatusUpdateTx(tx *gorm.DB, w *Withdrawal, status, note, opKey, hash string) error {
	now := time.Now().UTC()
	ops := JSONMap{}
	for k, v := range w.StatusOperations {
		ops[k] = v
	}
	ops[opKey] = map[string]any{"payload_hash": hash, "status": status, "at": now.Format(time.RFC3339)}
	res := tx.Model(&Withdrawal{}).Where("id = ? AND status = ?", w.ID, w.Status).Updates(map[string]any{
		"status": status, "processed_at": now, "status_operations": ops,
		"note": appendNote(w.Note, note),
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return httpx.Conflict("transition_conflict", "提现状态已变化")
	}
	w.Status = status
	w.ProcessedAt = &now
	w.StatusOperations = ops
	w.Note = appendNote(w.Note, note)
	return nil
}

func appendNote(old, add string) string {
	add = strings.TrimSpace(add)
	if add == "" {
		return old
	}
	if strings.TrimSpace(old) == "" {
		return add
	}
	return old + " | " + add
}

func canTransition(from, to string) bool {
	switch from {
	case StatusPending:
		return to == StatusProcessing || to == StatusRejected
	case StatusProcessing:
		return to == StatusCompleted || to == StatusRejected
	}
	return false
}

// ListFilter 列表条件。
type ListFilter struct {
	UserID   int64
	Source   string
	Status   string
	Page     int
	PageSize int
}

// List 分页。
func (s *Service) List(ctx context.Context, f ListFilter) ([]Withdrawal, int64, error) {
	q := s.db.WithContext(ctx).Model(&Withdrawal{})
	if f.UserID > 0 {
		q = q.Where("user_id = ?", f.UserID)
	}
	if f.Source != "" {
		q = q.Where("source = ?", f.Source)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	page, size := f.Page, f.PageSize
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	var items []Withdrawal
	err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&items).Error
	return items, total, err
}

func requestHash(in CreateInput, fee int64, rate int) string {
	account := ""
	if len(in.Account) > 0 {
		keys := make([]string, 0, len(in.Account))
		for k := range in.Account {
			keys = append(keys, k)
		}
		// 稳定序：account 字段不多，简单排序即可。
		for i := 0; i < len(keys); i++ {
			for j := i + 1; j < len(keys); j++ {
				if keys[j] < keys[i] {
					keys[i], keys[j] = keys[j], keys[i]
				}
			}
		}
		for _, k := range keys {
			account += k + "=" + fmt.Sprint(in.Account[k]) + ";"
		}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%d|%d|%d|%s|%s",
		in.UserID, in.Source, in.GrossMinor, fee, rate, in.Method, account)))
	return hex.EncodeToString(sum[:])
}

var _ = clause.OnConflict{}
