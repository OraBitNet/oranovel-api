// 双轨货币：赠币批次 FIFO 扣减、真金补足与防洗钱隔离分账。
//
// 不变量：
//   - 用户 coins_bonus 账户余额 == 该用户所有 status='active' 批次 remaining_coins 之和；
//   - 赠币消费只进入作者 subsidy_pool（活动补贴池），永不进入 royalty_cash（可提现现金）；
//   - 真金消费才按分成比例进入 royalty_cash；
//   - 任何批次扣减都带 version CAS，余额绝不扣成负数。
package ledger

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// 资产字符串常量，避免在分录里手写拼错。
const (
	assetCoinsPaid   = string(money.AssetCoinsPaid)
	assetCoinsBonus  = string(money.AssetCoinsBonus)
	assetRoyaltyCash = string(money.AssetRoyaltyCash)
	assetSubsidyPool = string(money.AssetSubsidyPool)
)

// 批次状态，与 user_bonus_coin_lots.status 对齐。
const (
	LotActive    = "active"
	LotExhausted = "exhausted"
	LotExpired   = "expired"
)

// BonusLot 映射 user_bonus_coin_lots。批次是赠币的凭据，账户余额是它的物化和。
type BonusLot struct {
	ID               int64     `gorm:"column:id;primaryKey" json:"id"`
	UserID           int64     `gorm:"column:user_id" json:"user_id"`
	SourceCampaignID int64     `gorm:"column:source_campaign_id" json:"source_campaign_id"`
	SourceOpKey      string    `gorm:"column:source_op_key" json:"source_op_key"`
	InitialCoins     int64     `gorm:"column:initial_coins" json:"initial_coins"`
	RemainingCoins   int64     `gorm:"column:remaining_coins" json:"remaining_coins"`
	Status           string    `gorm:"column:status" json:"status"`
	ExpiresAt        time.Time `gorm:"column:expires_at" json:"expires_at"`
	Version          int32     `gorm:"column:version" json:"version"`
	CreatedAt        time.Time `gorm:"column:created_at" json:"created_at"`
}

func (BonusLot) TableName() string { return "user_bonus_coin_lots" }

// GrantBonusRequest 发放一批赠币。
//
// SourceOpKey 是发放侧幂等键，对应 user_bonus_coin_lots.source_op_key UNIQUE；
// 同一个活动发奖重试必须传同一个键。
type GrantBonusRequest struct {
	UserID           int64
	SourceOpKey      string
	InitialCoins     int64
	ExpiresAt        time.Time
	SourceCampaignID int64
	ActorUserID      int64
	Metadata         map[string]any
}

// GrantBonusResult 返回批次与账务结果。
type GrantBonusResult struct {
	*Result
	LotID        int64     `json:"lot_id"`
	SourceOpKey  string    `json:"source_op_key"`
	InitialCoins int64     `json:"initial_coins"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// DualConsumeRequest 一次双轨货币消费。
//
// AuthorID 为 0 表示没有作者（如 VIP 续费、平台自营），此时不产生分成分录，
// 与 payment.PurchaseService 的单边扣款一致。
type DualConsumeRequest struct {
	OperationKey  string
	UserID        int64
	AmountMinor   int64
	AuthorID      int64
	AuthorShareBP int
	Reason        string
	RefType       string
	RefKey        string
	ActorUserID   int64
	Metadata      map[string]any
}

// DualConsumeResult 除账本结果外，给出本次的实际拆分，供购买凭证落库。
type DualConsumeResult struct {
	*Result
	BonusConsumedMinor int64 `json:"bonus_consumed_minor"`
	PaidConsumedMinor  int64 `json:"paid_consumed_minor"`
	CashShareMinor     int64 `json:"cash_share_minor"`
	SubsidyShareMinor  int64 `json:"subsidy_share_minor"`
}

// grantKey 由发放幂等键派生账本 operation_key，保证 ≤191 且字符集合法。
func grantKey(sourceOpKey string) string {
	return "bonus-grant:" + hashHex("bonus-grant:v1:"+sourceOpKey)
}

// GrantBonusCoins 写入一个赠币批次并同步账本分录。
//
// 批次插入与 coins_bonus 入账在同一个事务内完成，因此「批次存在但账本没记」
// 只可能来自历史漂移；此时返回 409 而不是重复入账。
func (s *Service) GrantBonusCoins(ctx context.Context, req *GrantBonusRequest,
	opts Options) (*GrantBonusResult, error) {
	if err := validateGrant(req); err != nil {
		return nil, err
	}
	hash, err := grantPayloadHash(req)
	if err != nil {
		return nil, err
	}

	cmd, accounts, produce, lotID := grantPlan(req)
	res, err := s.runTx(ctx, cmd, hash, opts, accounts, produce)
	if err != nil {
		return nil, err
	}
	return s.finishGrant(ctx, req, res, lotID)
}

// GrantBonusCoinsInTx 与 GrantBonusCoins 相同，但在调用方的事务内执行。
//
// 用于「订单置 paid 的同一事务里发赠币」：跨度两个事务会出现订单已支付、
// 赠币批次却没写进去的窗口。不做重试，重试责任在调用方事务。
func (s *Service) GrantBonusCoinsInTx(ctx context.Context, tx *gorm.DB,
	req *GrantBonusRequest, opts Options) (*GrantBonusResult, error) {
	if err := validateGrant(req); err != nil {
		return nil, err
	}
	hash, err := grantPayloadHash(req)
	if err != nil {
		return nil, err
	}

	cmd, accounts, produce, lotID := grantPlan(req)
	var outcome txOutcome
	if err := s.execTx(ctx, tx, cmd, hash, opts, accounts, produce, &outcome); err != nil {
		return nil, err
	}
	return s.finishGrant(ctx, req, outcome.result, lotID)
}

// grantPlan 构造发放赠币所需的命令、账户、producer 与批次 id 的落点。
//
// lotID 是 producer 回填的指针：重放路径不执行 producer，因此这里读到的仍是 0，
// finishGrant 会按 source_op_key 重新查回。
func grantPlan(req *GrantBonusRequest) (*Command, []accountRef, entryProducer, *int64) {
	cmd := &Command{
		OperationKey: grantKey(req.SourceOpKey),
		Reason:       "bonus_grant",
		RefType:      "bonus_lot",
		RefKey:       truncate(req.SourceOpKey, 191),
		ActorUserID:  req.ActorUserID,
		Metadata:     grantMetadata(req),
	}
	accounts := sortAccounts([]accountRef{{req.UserID, assetCoinsBonus}})
	lotID := new(int64)
	produce := func(_ context.Context, tx *gorm.DB, now time.Time,
		_ map[int64]map[string]int64) ([]Entry, error) {
		var id int64
		err := tx.Raw(`
			INSERT INTO user_bonus_coin_lots
				(user_id, source_campaign_id, source_op_key, initial_coins, remaining_coins,
				 status, expires_at, version, created_at)
			VALUES (?, ?, ?, ?, ?, 'active', ?, 1, ?)
			ON CONFLICT (source_op_key) DO NOTHING
			RETURNING id`,
			req.UserID, req.SourceCampaignID, req.SourceOpKey,
			req.InitialCoins, req.InitialCoins, req.ExpiresAt.UTC(), now).Scan(&id).Error
		if err != nil {
			return nil, err
		}
		if id == 0 {
			// 批次已存在但账本头不存在：历史漂移，不能重复入账。
			return nil, newError(CodeIdempotencyConflict,
				"赠币批次已存在但缺少对应账务", http.StatusConflict, nil)
		}
		*lotID = id
		return []Entry{{
			UserID: req.UserID, Asset: assetCoinsBonus, DeltaMinor: req.InitialCoins,
			EntryType: "bonus_credit", Remark: "赠币发放",
		}}, nil
	}
	return cmd, accounts, produce, lotID
}

// finishGrant 组装发放结果；重放路径按 source_op_key 读回批次 id。
func (s *Service) finishGrant(ctx context.Context, req *GrantBonusRequest,
	res *Result, lotID *int64) (*GrantBonusResult, error) {
	id := *lotID
	if res.Replayed || id == 0 {
		var lot BonusLot
		if err := s.db.WithContext(ctx).Where("source_op_key = ?", req.SourceOpKey).
			Take(&lot).Error; err != nil {
			return nil, err
		}
		id = lot.ID
	}
	return &GrantBonusResult{
		Result: res, LotID: id, SourceOpKey: req.SourceOpKey,
		InitialCoins: req.InitialCoins, ExpiresAt: req.ExpiresAt.UTC(),
	}, nil
}

// ConsumeDualCurrency 按 FIFO 先扣赠币、不足部分扣真金，并按来源隔离分账。
//
// 赠币与真金的拆分只有锁住批次行之后才知道，因此这里不走 Command.PayloadHash，
// 而是对请求身份字段做哈希（dualPayloadHash）；重放时从已落库分录反推拆分。
func (s *Service) ConsumeDualCurrency(ctx context.Context, req *DualConsumeRequest,
	opts Options) (*DualConsumeResult, error) {
	if err := validateDual(req); err != nil {
		return nil, err
	}
	hash, err := dualPayloadHash(req)
	if err != nil {
		return nil, err
	}

	cmd := &Command{
		OperationKey: req.OperationKey,
		Reason:       req.Reason,
		RefType:      req.RefType,
		RefKey:       req.RefKey,
		ActorUserID:  req.ActorUserID,
		Metadata:     req.Metadata,
	}
	accounts := sortAccounts(dualAccountRefs(req))

	res, err := s.runTx(ctx, cmd, hash, opts, accounts,
		func(ctx context.Context, tx *gorm.DB, now time.Time,
			balances map[int64]map[string]int64) ([]Entry, error) {
			return s.consumeEntries(ctx, tx, req, now, balances)
		})
	if err != nil {
		return nil, err
	}
	return splitResult(res, req), nil
}

// consumeEntries 是双轨消费的 producer：锁批次 → FIFO 扣减 → 计算隔离分账 → 生成分录。
func (s *Service) consumeEntries(ctx context.Context, tx *gorm.DB, req *DualConsumeRequest,
	now time.Time, balances map[int64]map[string]int64) ([]Entry, error) {
	// FIFO：最早过期优先。id ASC 是必须的稳定次序（expires_at 可能重复）。
	var lots []BonusLot
	if err := tx.WithContext(ctx).Raw(`
		SELECT id, user_id, remaining_coins, version, expires_at
		FROM user_bonus_coin_lots
		WHERE user_id = ? AND status = 'active' AND remaining_coins > 0 AND expires_at > ?
		ORDER BY expires_at ASC, id ASC
		FOR UPDATE`, req.UserID, now).Scan(&lots).Error; err != nil {
		return nil, err
	}

	var lotSum int64
	for _, lot := range lots {
		lotSum += lot.RemainingCoins
	}
	// 账户余额是真金口径的真相，批次只是凭据：取两者较小值，账户短于批次时
	// 只消费有背书的部分，剩余批次留给对账修复。
	accountBonus := balances[req.UserID][assetCoinsBonus]
	bonusCap := min64(accountBonus, lotSum)
	bonusConsumed := min64(req.AmountMinor, bonusCap)
	if bonusCap < lotSum {
		s.log.Warn("赠币批次与账户余额不一致，按账户余额消费",
			"user_id", req.UserID, "account", accountBonus, "lots", lotSum)
	}

	// 逐批 FIFO 扣减，带 version CAS。
	left := bonusConsumed
	for i := range lots {
		if left <= 0 {
			break
		}
		lot := lots[i]
		take := min64(lot.RemainingCoins, left)
		remaining := lot.RemainingCoins - take
		status := LotActive
		if remaining == 0 {
			status = LotExhausted
		}
		res := tx.WithContext(ctx).Exec(`
			UPDATE user_bonus_coin_lots
			SET remaining_coins = ?, status = ?, version = version + 1
			WHERE id = ? AND version = ? AND status = 'active' AND remaining_coins >= ?`,
			remaining, status, lot.ID, lot.Version, take)
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected != 1 {
			// 行锁在手，版本不可能并发变化：这是不变量违规，必须响亮失败。
			s.log.Error("赠币批次 CAS 失败（不变量违规）",
				"lot_id", lot.ID, "expected_version", lot.Version, "take", take)
			return nil, fmt.Errorf("bonus_lot_cas_failed: lot=%d version=%d", lot.ID, lot.Version)
		}
		left -= take
	}

	paidConsumed := req.AmountMinor - bonusConsumed
	if paidConsumed > 0 {
		if bal := balances[req.UserID][assetCoinsPaid]; paidConsumed > bal {
			return nil, errInsufficient(assetCoinsPaid, bal, paidConsumed)
		}
	}

	cashShare := roundBasisPoints(paidConsumed, req.AuthorShareBP)
	// Bonus coins are platform subsidy.  They never become withdrawable cash and
	// are credited in full to the author's subsidy pool regardless of the
	// revenue split configured for paid coins.
	subsidyShare := bonusConsumed

	entries := make([]Entry, 0, 4)
	if bonusConsumed > 0 {
		entries = append(entries, Entry{
			UserID: req.UserID, Asset: assetCoinsBonus, DeltaMinor: -bonusConsumed,
			EntryType: "bonus_debit", CounterpartyUserID: req.AuthorID, Remark: "赠币消费",
		})
	}
	if paidConsumed > 0 {
		entries = append(entries, Entry{
			UserID: req.UserID, Asset: assetCoinsPaid, DeltaMinor: -paidConsumed,
			EntryType: "coins_debit", CounterpartyUserID: req.AuthorID, Remark: "书币消费",
		})
	}
	// 隔离分账：真金 → 可提现现金；赠币 → 活动补贴池。两者绝不混流。
	if req.AuthorID > 0 && cashShare > 0 {
		entries = append(entries, Entry{
			UserID: req.AuthorID, Asset: assetRoyaltyCash, DeltaMinor: cashShare,
			EntryType: "royalty_cash", CounterpartyUserID: req.UserID, Remark: "创作分成（真金）",
		})
	}
	if req.AuthorID > 0 && subsidyShare > 0 {
		entries = append(entries, Entry{
			UserID: req.AuthorID, Asset: assetSubsidyPool, DeltaMinor: subsidyShare,
			EntryType: "subsidy_pool", CounterpartyUserID: req.UserID, Remark: "活动补贴",
		})
	}
	return entries, nil
}

// splitResult 从分录反推拆分，保证新建与重放两条路径给出同样的数字。
func splitResult(res *Result, req *DualConsumeRequest) *DualConsumeResult {
	out := &DualConsumeResult{Result: res}
	for _, e := range res.Entries {
		switch {
		case e.UserID == req.UserID && e.Asset == assetCoinsBonus && e.DeltaMinor < 0:
			out.BonusConsumedMinor += -e.DeltaMinor
		case e.UserID == req.UserID && e.Asset == assetCoinsPaid && e.DeltaMinor < 0:
			out.PaidConsumedMinor += -e.DeltaMinor
		case e.UserID == req.AuthorID && e.Asset == assetRoyaltyCash && e.DeltaMinor > 0:
			out.CashShareMinor += e.DeltaMinor
		case e.UserID == req.AuthorID && e.Asset == assetSubsidyPool && e.DeltaMinor > 0:
			out.SubsidyShareMinor += e.DeltaMinor
		}
	}
	return out
}

// dualAccountRefs 是双轨消费要锁的账户集合。
//
// 必须由请求推导而不是由分录推导：分录要等批次锁完才产出。
func dualAccountRefs(req *DualConsumeRequest) []accountRef {
	out := []accountRef{
		{req.UserID, assetCoinsBonus},
		{req.UserID, assetCoinsPaid},
	}
	if req.AuthorID > 0 {
		out = append(out,
			accountRef{req.AuthorID, assetRoyaltyCash},
			accountRef{req.AuthorID, assetSubsidyPool})
	}
	return out
}

// ExpireStats 过期冲正的统计。
type ExpireStats struct {
	Processed int // 写了冲正分录的批次
	Skipped   int // 已被其它 worker 处理或无需冲正
}

// ExpireBonusCoinLots 扫描已过期批次，置 expired 并写冲正分录。
//
// 幂等：operation_key 只由批次 id 派生（不含金额），两个 worker 读到不同
// remaining_coins 时，后者拿到的是重放而不是 409。
func (s *Service) ExpireBonusCoinLots(ctx context.Context, batch int) (ExpireStats, error) {
	var stats ExpireStats
	if batch <= 0 {
		batch = 500
	}
	now := time.Now().UTC()

	var candidates []struct {
		ID             int64
		UserID         int64
		RemainingCoins int64
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT id, user_id, remaining_coins
		FROM user_bonus_coin_lots
		WHERE status = 'active' AND remaining_coins > 0 AND expires_at <= ?
		ORDER BY user_id ASC, expires_at ASC, id ASC
		LIMIT ?`, now, batch).Scan(&candidates).Error; err != nil {
		return stats, err
	}

	for _, c := range candidates {
		done, err := s.expireOne(ctx, c.ID, c.UserID)
		if err != nil {
			return stats, err
		}
		if done {
			stats.Processed++
		} else {
			stats.Skipped++
		}
	}
	return stats, nil
}

// expireOne 处理单个批次。done=false 表示本次调用没有写冲正分录
// （已被其它 worker 处理，或账户已无余额可冲）。
func (s *Service) expireOne(ctx context.Context, lotID, userID int64) (bool, error) {
	cmd := &Command{
		OperationKey: fmt.Sprintf("bonus-expire:%d", lotID),
		Reason:       "bonus_expire",
		RefType:      "bonus_lot",
		RefKey:       itoa64(lotID),
		Metadata:     map[string]any{"lot_id": lotID},
	}
	// 哈希只依赖批次 id：金额不参与，避免两个 worker 读到不同余量时算出 409。
	hash := hashHex("bonus-expire:v1:" + itoa64(lotID))
	accounts := sortAccounts([]accountRef{{userID, assetCoinsBonus}})

	res, err := s.runTx(ctx, cmd, hash, Options{}, accounts,
		func(ctx context.Context, tx *gorm.DB, _ time.Time,
			balances map[int64]map[string]int64) ([]Entry, error) {
			var lot BonusLot
			if err := tx.WithContext(ctx).Raw(`
				SELECT id, user_id, remaining_coins, status, version
				FROM user_bonus_coin_lots WHERE id = ? FOR UPDATE`, lotID).
				Scan(&lot).Error; err != nil {
				return nil, err
			}
			if lot.ID == 0 || lot.Status != LotActive {
				return nil, errNothingToDo
			}
			debit := min64(lot.RemainingCoins, balances[userID][assetCoinsBonus])
			if debit <= 0 {
				return nil, errNothingToDo
			}
			res := tx.WithContext(ctx).Exec(`
				UPDATE user_bonus_coin_lots
				SET remaining_coins = 0, status = 'expired', version = version + 1
				WHERE id = ? AND version = ? AND status = 'active'`, lotID, lot.Version)
			if res.Error != nil {
				return nil, res.Error
			}
			if res.RowsAffected != 1 {
				s.log.Error("赠币过期 CAS 失败（不变量违规）", "lot_id", lotID, "version", lot.Version)
				return nil, fmt.Errorf("bonus_lot_expire_cas_failed: lot=%d", lotID)
			}
			return []Entry{{
				UserID: userID, Asset: assetCoinsBonus, DeltaMinor: -debit,
				EntryType: "bonus_expire", Remark: "赠币过期冲正",
			}}, nil
		})
	if err != nil {
		if errors.Is(err, errNothingToDo) {
			// 账户已无余额可冲：仍需把批次置为 expired，避免每轮重复扫描。
			_ = s.db.WithContext(ctx).Exec(`
				UPDATE user_bonus_coin_lots
				SET remaining_coins = 0, status = 'expired', version = version + 1
				WHERE id = ? AND status = 'active'`, lotID).Error
			return false, nil
		}
		return false, err
	}
	// 重放说明另一个 worker 已经冲正过，本次没有做任何写入。
	return !res.Replayed, nil
}

// ---- 校验与哈希 ----

func validateGrant(req *GrantBonusRequest) error {
	if req == nil {
		return newError(CodeAmount, "赠币发放参数不能为空", http.StatusBadRequest, nil)
	}
	if req.UserID <= 0 {
		return errEntry()
	}
	if req.InitialCoins <= 0 {
		return newError(CodeAmount, "赠币数量必须大于 0", http.StatusBadRequest, nil)
	}
	if !validOperationKey(req.SourceOpKey) || len(req.SourceOpKey) > 128 {
		// 128 与 user_bonus_coin_lots.source_op_key VARCHAR(128) 对齐。
		return errOperationKey()
	}
	if req.ExpiresAt.IsZero() {
		return newError(CodeAmount, "赠币必须带过期时间", http.StatusBadRequest, nil)
	}
	if req.ActorUserID < 0 {
		return errActor()
	}
	return rejectFloats(req.Metadata)
}

func validateDual(req *DualConsumeRequest) error {
	if req == nil {
		return errEntries()
	}
	if !validOperationKey(req.OperationKey) {
		return errOperationKey()
	}
	if !reasonPattern.MatchString(req.Reason) {
		return errReason()
	}
	if req.UserID <= 0 {
		return errEntry()
	}
	if req.AmountMinor <= 0 {
		return newError(CodeAmount, "消费金额必须大于 0", http.StatusBadRequest, nil)
	}
	if req.AuthorID < 0 {
		return errEntry()
	}
	if req.AuthorID == req.UserID && req.AuthorID > 0 {
		return newError(CodeTransfer, "不能购买自己的作品", http.StatusBadRequest, nil)
	}
	if req.AuthorShareBP < 0 || req.AuthorShareBP > 10000 {
		return newError(CodeAmount, "分成基点必须在 0-10000 之间", http.StatusBadRequest, nil)
	}
	if req.ActorUserID < 0 {
		return errActor()
	}
	return rejectFloats(req.Metadata)
}

func grantMetadata(req *GrantBonusRequest) map[string]any {
	meta := make(map[string]any, len(req.Metadata)+4)
	for k, v := range req.Metadata {
		meta[k] = v
	}
	meta["user_id"] = req.UserID
	meta["initial_coins"] = req.InitialCoins
	meta["expires_at"] = req.ExpiresAt.UTC().Format(time.RFC3339)
	meta["source_campaign_id"] = req.SourceCampaignID
	return meta
}

// grantPayloadHash 对发放请求身份做哈希。重放必须与首次载荷一致。
func grantPayloadHash(req *GrantBonusRequest) (string, error) {
	if err := rejectFloats(req.Metadata); err != nil {
		return "", err
	}
	return hashCanonical(grantMetadata(req))
}

// dualPayloadHash 只哈希请求身份字段，不哈希计算出的分录。
//
// 若把分录纳入哈希，赠币/真金拆分变化就会让同一个业务请求算出不同哈希，
// 破坏幂等语义。version 前缀用于未来演进哈希口径。
func dualPayloadHash(req *DualConsumeRequest) (string, error) {
	if err := rejectFloats(req.Metadata); err != nil {
		return "", err
	}
	meta := req.Metadata
	if meta == nil {
		meta = map[string]any{}
	}
	return hashCanonical(struct {
		Version       string         `json:"v"`
		UserID        int64          `json:"user_id"`
		AmountMinor   int64          `json:"amount_minor"`
		AuthorID      int64          `json:"author_id"`
		AuthorShareBP int            `json:"author_share_bp"`
		Reason        string         `json:"reason"`
		RefType       string         `json:"ref_type"`
		RefKey        string         `json:"ref_key"`
		ActorUserID   int64          `json:"actor_user_id"`
		Metadata      map[string]any `json:"metadata"`
	}{
		Version: "v1", UserID: req.UserID, AmountMinor: req.AmountMinor,
		AuthorID: req.AuthorID, AuthorShareBP: req.AuthorShareBP,
		Reason: req.Reason, RefType: req.RefType, RefKey: req.RefKey,
		ActorUserID: req.ActorUserID, Metadata: meta,
	})
}

func hashCanonical(v any) (string, error) {
	b, err := CanonicalJSON(v)
	if err != nil {
		return "", err
	}
	return hashHex(string(b)), nil
}

func hashHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// roundBasisPoints 按基点 half-up 取整，全程整数运算（与 revenue.roundBp 同算法）。
func roundBasisPoints(amount int64, bp int) int64 {
	if amount <= 0 || bp <= 0 {
		return 0
	}
	whole := (amount / 10000) * int64(bp)
	rem := (amount % 10000) * int64(bp)
	return whole + (rem+5000)/10000
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func itoa64(v int64) string { return money.FormatAssetMust(money.AssetPoints, v) }
