// Package ledger 实现不可变复式记账。
//
// 不变量：
//   - 每一笔业务是一个 transaction，由若干有序 entry 组成；
//   - operation_key 唯一，重复提交必须返回同一结果（replayed=true）；
//   - 同一 key 但业务载荷不同 → 409，防止冲破幂等防线；
//   - 任何 (user, asset) 余额在事务内不得为负；
//   - 分录顺序、行号、余额快照一经写入不可修改。
package ledger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// Guard 在账户行锁之后、应用分录之前执行。balances 已按 asset/user 锁好。
// 返回非 nil error 会回滚整个事务并原样返回该错误。
type Guard func(ctx context.Context, tx *gorm.DB, balances map[int64]map[string]int64) error

// Mutation 在同一事务内执行额外业务写入（订单置 paid、写入提现单等）。
// 它在分录落库之后、流水头写入之前执行，失败即回滚。
type Mutation func(ctx context.Context, tx *gorm.DB, result *Result) error

// entryProducer 在账户已加锁、Guard 已通过之后产出本次事务的分录。
//
// 它存在的理由是双轨货币：赠币/真金各扣多少只有锁住 user_bonus_coin_lots 批次行
// 之后才知道，无法在开事务前像 Post 那样预先算好分录与载荷哈希。
// produce 内可以继续加锁（批次行），但必须遵守全局锁序：
// 先按 (asset, user_id) 排好序锁 ledger_accounts，再锁批次行。
type entryProducer func(ctx context.Context, tx *gorm.DB, now time.Time,
	balances map[int64]map[string]int64) ([]Entry, error)

// Service 是账本唯一入口。它不做重试以外的业务判断。
type Service struct {
	db  *gorm.DB
	loc *time.Location
	log *slog.Logger
}

// NewService 构造账本服务。loc 决定业务编号的时区。
func NewService(db *gorm.DB, loc *time.Location, log *slog.Logger) *Service {
	return &Service{db: db, loc: loc, log: log}
}

// Options 控制单次提交的附加回调。
type Options struct {
	Guard    Guard
	Mutation Mutation
	// ActorIP / ActorUA 只用于审计，失败不影响入账。
	ActorIP string
	ActorUA string
}

const (
	maxAttempts        = 3
	maxFlowNumberTries = 5
)

// Post 写入一次账务。返回 *Result 或 *Error。
func (s *Service) Post(ctx context.Context, cmd *Command, opts Options) (*Result, error) {
	if err := cmd.Validate(); err != nil {
		return nil, err
	}
	hash, err := cmd.PayloadHash()
	if err != nil {
		return nil, err
	}
	return s.runTx(ctx, cmd, hash, opts, accountKeys(cmd.Entries),
		func(context.Context, *gorm.DB, time.Time, map[int64]map[string]int64) ([]Entry, error) {
			return cmd.Entries, nil
		})
}

// PostInTx 在调用方已经开启的事务内写入一次账务。
//
// 它存在的唯一理由是原子性：订单置 paid 与履约（授会员、充书币）必须共享
// 同一个事务，而 Post 会自己开事务。这里不做重试——外层事务能否重试由调用方
// 决定，账本不做猜测。幂等语义与 Post 一致：operation_key 已存在且载荷相同
// 时返回已落库的结果（重放），载荷不同返回 409。
func (s *Service) PostInTx(ctx context.Context, tx *gorm.DB, cmd *Command, opts Options) (*Result, error) {
	if err := cmd.Validate(); err != nil {
		return nil, err
	}
	hash, err := cmd.PayloadHash()
	if err != nil {
		return nil, err
	}
	var outcome txOutcome
	err = s.execTx(ctx, tx, cmd, hash, opts, accountKeys(cmd.Entries),
		func(context.Context, *gorm.DB, time.Time, map[int64]map[string]int64) ([]Entry, error) {
			return cmd.Entries, nil
		}, &outcome)
	if err != nil {
		return nil, err
	}
	return outcome.result, nil
}

// txOutcome 收集事务回调里读到的重放结果。
//
// 重放时事务被主动回滚并不算错误——结果已经读出来了；runTx 依据 replay 标志
// 把它还原成成功返回。
type txOutcome struct {
	result *Result
	replay bool
}

// runTx 执行一次带重试的完整事务。它承载 Post 与所有派生写入（双轨消费、
// 赠币发放、过期冲正）共用的重试、幂等与错误分类逻辑。
func (s *Service) runTx(ctx context.Context, cmd *Command, hash string, opts Options,
	accounts []accountRef, produce entryProducer) (*Result, error) {
	var outcome txOutcome

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		outcome = txOutcome{}
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return s.execTx(ctx, tx, cmd, hash, opts, accounts, produce, &outcome)
		})
		if err == nil {
			return outcome.result, nil
		}
		if isRetryable(err) {
			if attempt == maxAttempts {
				break
			}
			jitter := time.Duration(10+rand.Intn(41)) * time.Millisecond
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(jitter):
			}
			continue
		}
		// 重放时事务被主动回滚不是错误——结果已经读出来了。
		if outcome.replay && outcome.result != nil {
			return outcome.result, nil
		}
		// 过期冲正等任务的「无事可做」是正常控制流，原样返回给调用方计数。
		if errors.Is(err, errNothingToDo) {
			return nil, err
		}
		if e, ok := IsError(err); ok {
			return nil, e
		}
		s.log.Error("ledger post failed", "operation_key", cmd.OperationKey, "err", err)
		return nil, newError(CodeDB, "账务数据库写入失败", 500, nil)
	}
	return nil, newError(CodeDB, "账务处理失败，请稍后重试", 500, nil)
}

// execTx 是单次事务的完整流程：幂等头 → 建户 → 锁户 → Guard → 产出分录 →
// 落分录 → Mutation → 流水头。所有写入共享同一个 tx。
func (s *Service) execTx(ctx context.Context, tx *gorm.DB, cmd *Command, hash string,
	opts Options, accounts []accountRef, produce entryProducer, outcome *txOutcome) error {
	// 单次 attempt 内只取一次时间，避免过期边界跨多个 time.Now()。
	now := time.Now().UTC()

	t, replay, err := s.beginTx(ctx, tx, cmd, hash, now, opts)
	if err != nil {
		return err
	}
	if replay != nil {
		outcome.result = replay
		outcome.replay = true
		return nil
	}

	if err := ensureAccounts(tx, accounts, now); err != nil {
		return err
	}
	balances, err := lockAccounts(tx, accounts)
	if err != nil {
		return err
	}

	if opts.Guard != nil {
		if err := opts.Guard(ctx, tx, balances); err != nil {
			return err
		}
	}

	entries, err := produce(ctx, tx, now, balances)
	if err != nil {
		return err
	}
	result, err := applyEntries(ctx, tx, t.ID, accounts, entries, balances, now)
	if err != nil {
		return err
	}
	if err := s.finishTx(ctx, tx, cmd, result, opts.Mutation); err != nil {
		return err
	}
	outcome.result = result
	return nil
}

// beginTx 写入账本事务头。operation_key 已存在时：
//   - 载荷哈希一致 → 返回已落库的结果（重放）；
//   - 载荷哈希不同 → 409，防止同键异载荷冲破幂等防线。
func (s *Service) beginTx(ctx context.Context, tx *gorm.DB, cmd *Command, hash string,
	now time.Time, opts Options) (*Transaction, *Result, error) {
	meta := cmd.Metadata
	if meta == nil {
		meta = map[string]any{}
	}
	t := Transaction{
		OperationKey: cmd.OperationKey,
		PayloadHash:  hash,
		Reason:       cmd.Reason,
		RefType:      cmd.RefType,
		RefKey:       cmd.RefKey,
		ActorUserID:  cmd.ActorUserID,
		Metadata:     JSONMap(meta),
		IP:           truncate(opts.ActorIP, 64),
		UA:           truncate(opts.ActorUA, 255),
		CreatedAt:    now,
	}
	inserted := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "operation_key"}},
		DoNothing: true,
	}).Create(&t)
	if inserted.Error != nil {
		return nil, nil, inserted.Error
	}

	if inserted.RowsAffected == 0 {
		// 操作键已存在：比对载荷哈希决定重放还是冲突。
		var existing Transaction
		if err := tx.Where("operation_key = ?", cmd.OperationKey).First(&existing).Error; err != nil {
			return nil, nil, err
		}
		if existing.PayloadHash != hash {
			return nil, nil, errConflict()
		}
		res, err := s.loadResult(ctx, tx, existing.ID, true)
		if err != nil {
			return nil, nil, err
		}
		return nil, res, nil
	}
	return &t, nil, nil
}

// ensureAccounts 按需创建 (user, asset) 账户行，随后才能加行锁。
func ensureAccounts(tx *gorm.DB, accounts []accountRef, now time.Time) error {
	for _, a := range accounts {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&Account{
			UserID: a.userID, Asset: a.asset, UpdatedAt: now,
		}).Error; err != nil {
			return err
		}
	}
	return nil
}

// lockAccounts 按调用方给定的顺序（必须已由 sortAccounts 排好）逐个
// SELECT ... FOR UPDATE，返回加锁时的余额快照。
func lockAccounts(tx *gorm.DB, accounts []accountRef) (map[int64]map[string]int64, error) {
	balances := make(map[int64]map[string]int64, len(accounts))
	for _, a := range accounts {
		var acc Account
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("user_id = ? AND asset = ?", a.userID, a.asset).
			Take(&acc).Error; err != nil {
			return nil, err
		}
		if balances[a.userID] == nil {
			balances[a.userID] = map[string]int64{}
		}
		balances[a.userID][a.asset] = acc.BalanceMinor
	}
	return balances, nil
}

// applyEntries 投影余额、拒绝负数与溢出、更新账户（version+1）并落分录。
//
// accounts 必须是本次事务已经加锁的账户集合，而不是从 entries 反推：
// 双轨消费在分成为 0 时会省略作者分录，但该账户仍需 bump version，
// 否则「每个已锁账户恰好更新一行」的不变量会破裂。
func applyEntries(ctx context.Context, tx *gorm.DB, txID int64, accounts []accountRef,
	entries []Entry, balances map[int64]map[string]int64, now time.Time) (*Result, error) {
	locked := make(map[accountRef]struct{}, len(accounts))
	for _, a := range accounts {
		locked[a] = struct{}{}
	}

	projected := cloneBalances(balances)
	rows := make([]EntryRow, 0, len(entries))
	for i, e := range entries {
		if _, ok := locked[accountRef{e.UserID, e.Asset}]; !ok {
			// 生产方写了未加锁的账户：这是代码缺陷，必须响亮失败而不是静默漏记。
			return nil, fmt.Errorf("ledger_entry_account_not_locked: user=%d asset=%s", e.UserID, e.Asset)
		}
		before := projected[e.UserID][e.Asset]
		after, ovf := safeAdd(before, e.DeltaMinor)
		if ovf {
			return nil, newError(CodeOverflow, "资产余额超出可用范围", 400, nil)
		}
		if after < 0 {
			return nil, errInsufficient(e.Asset, before, abs64(e.DeltaMinor))
		}
		projected[e.UserID][e.Asset] = after
		rows = append(rows, EntryRow{
			TransactionID:      txID,
			LineNo:             i + 1,
			UserID:             e.UserID,
			Asset:              e.Asset,
			EntryType:          e.EntryType,
			DeltaMinor:         e.DeltaMinor,
			BalanceAfterMinor:  after,
			CounterpartyUserID: e.CounterpartyUserID,
			Remark:             truncate(e.Remark, 255),
			CreatedAt:          now,
		})
	}

	for _, a := range accounts {
		res := tx.Model(&Account{}).
			Where("user_id = ? AND asset = ?", a.userID, a.asset).
			Updates(map[string]any{
				"balance_minor": projected[a.userID][a.asset],
				"version":       gorm.Expr("version + 1"),
				"updated_at":    now,
			})
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected != 1 {
			return nil, fmt.Errorf("ledger_account_update_failed: user=%d asset=%s", a.userID, a.asset)
		}
	}

	if len(rows) > 0 {
		if err := tx.Create(&rows).Error; err != nil {
			return nil, err
		}
	}
	posted := make([]PostedEntry, len(rows))
	for i, r := range rows {
		posted[i] = PostedEntry{
			ID: r.ID, TransactionID: r.TransactionID, LineNo: r.LineNo, UserID: r.UserID,
			Asset: r.Asset, EntryType: r.EntryType, DeltaMinor: r.DeltaMinor,
			BalanceAfterMinor: r.BalanceAfterMinor, CounterpartyUserID: r.CounterpartyUserID,
			Remark: r.Remark,
		}
	}
	return &Result{TransactionID: txID, Entries: posted, Balances: projected}, nil
}

// finishTx 在分录落库后执行调用方 Mutation，再写资金流水头。
func (s *Service) finishTx(ctx context.Context, tx *gorm.DB, cmd *Command, result *Result, mutation Mutation) error {
	if mutation != nil {
		if err := mutation(ctx, tx, result); err != nil {
			return err
		}
	}
	flowNumber, err := s.recordFlow(ctx, tx, cmd, result)
	if err != nil {
		return err
	}
	result.FlowNumber = flowNumber
	return nil
}

// loadResult 按 transaction_id 读回分录与余额，用于幂等重放。
func (s *Service) loadResult(ctx context.Context, tx *gorm.DB, transactionID int64, replayed bool) (*Result, error) {
	var rows []EntryRow
	if err := tx.WithContext(ctx).Where("transaction_id = ?", transactionID).
		Order("line_no ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	posted := make([]PostedEntry, len(rows))
	balances := map[int64]map[string]int64{}
	for i, r := range rows {
		posted[i] = PostedEntry{
			ID: r.ID, TransactionID: r.TransactionID, LineNo: r.LineNo, UserID: r.UserID,
			Asset: r.Asset, EntryType: r.EntryType, DeltaMinor: r.DeltaMinor,
			BalanceAfterMinor: r.BalanceAfterMinor, CounterpartyUserID: r.CounterpartyUserID,
			Remark: r.Remark,
		}
		if balances[r.UserID] == nil {
			balances[r.UserID] = map[string]int64{}
		}
		balances[r.UserID][r.Asset] = r.BalanceAfterMinor
	}
	var flow FinancialFlow
	flowNumber := ""
	if err := tx.WithContext(ctx).Where("ledger_transaction_id = ?", transactionID).Take(&flow).Error; err == nil {
		flowNumber = flow.FlowNumber
	}
	return &Result{TransactionID: transactionID, Replayed: replayed, Entries: posted, Balances: balances, FlowNumber: flowNumber}, nil
}

// recordFlow 写入资金流水头（分录用视图投影）。编号冲突时换号重试。
func (s *Service) recordFlow(ctx context.Context, tx *gorm.DB, cmd *Command, result *Result) (string, error) {
	orderNumber := ""
	if cmd.RefType == "order" {
		orderNumber = cmd.RefKey
	} else if v, ok := cmd.Metadata["order_number"].(string); ok {
		orderNumber = v
	}
	withdrawalNumber := ""
	if cmd.RefType == "withdraw" {
		withdrawalNumber = cmd.RefKey
	}
	for i := 0; i < maxFlowNumberTries; i++ {
		meta := cmd.Metadata
		if meta == nil {
			meta = map[string]any{}
		}
		flow := FinancialFlow{
			FlowNumber:          money.NewNumber(time.Now(), s.loc),
			OperationKey:        cmd.OperationKey,
			EventType:           cmd.Reason,
			RefType:             cmd.RefType,
			RefKey:              truncate(cmd.RefKey, 191),
			OrderNumber:         truncate(orderNumber, 32),
			WithdrawalNumber:    truncate(withdrawalNumber, 32),
			LedgerTransactionID: result.TransactionID,
			Metadata:            JSONMap(meta),
			CreatedAt:           time.Now().UTC(),
		}
		err := tx.WithContext(ctx).Create(&flow).Error
		if err == nil {
			return flow.FlowNumber, nil
		}
		if !isUniqueViolation(err) {
			return "", err
		}
	}
	return "", fmt.Errorf("无法生成唯一流水号")
}

type accountRef struct {
	userID int64
	asset  string
}

// accountKeys 返回去重且按 (asset, user_id) 排序的账户集合——锁顺序必须全局一致，
// 否则两个并发转账会互相等待形成死锁。
func accountKeys(entries []Entry) []accountRef {
	out := make([]accountRef, 0, len(entries))
	seen := make(map[accountRef]struct{}, len(entries))
	for _, e := range entries {
		k := accountRef{e.UserID, e.Asset}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return sortAccounts(out)
}

// sortAccounts 去重并按 (asset ASC, user_id ASC) 排序。
//
// 所有写路径必须共用这一个比较器：双轨消费的账户集合由请求推导而不是由分录推导，
// 若两处排序规则漂移，互买场景就会形成锁环。
func sortAccounts(accounts []accountRef) []accountRef {
	seen := make(map[accountRef]struct{}, len(accounts))
	out := make([]accountRef, 0, len(accounts))
	for _, a := range accounts {
		if _, ok := seen[a]; ok {
			continue
		}
		seen[a] = struct{}{}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].asset != out[j].asset {
			return out[i].asset < out[j].asset
		}
		return out[i].userID < out[j].userID
	})
	return out
}

func cloneBalances(in map[int64]map[string]int64) map[int64]map[string]int64 {
	out := make(map[int64]map[string]int64, len(in))
	for u, assets := range in {
		cp := make(map[string]int64, len(assets))
		for a, v := range assets {
			cp[a] = v
		}
		out[u] = cp
	}
	return out
}

func safeAdd(a, b int64) (int64, bool) {
	if b > 0 && a > 1<<63-1-b {
		return 0, true
	}
	if b < 0 && a < -1<<63-b {
		return 0, true
	}
	return a + b, false
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// isRetryable 只把 PostgreSQL 的死锁与序列化失败当作可重试。
func isRetryable(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "40P01" || pgErr.Code == "40001"
	}
	return false
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}
