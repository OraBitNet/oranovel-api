package novel

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ident"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// 催更悬赏的资金执行层。
//
// 记账模型（决策见 urge_plan.go）：
//   - 投入：读者 coins_paid −X / 平台 stake_escrow +X；
//   - 达标：平台 stake_escrow −pool / 作者 royalty_cash +pool；
//   - 未达标：同一事务里平台 stake_escrow −ΣX，并为每位读者写一条 coins_paid +X。
//
// 幂等：
//   - 投入键由 stakeID + userID + 客户端 nonce 派生（此时贡献行还不存在，
//     不能用行 id）；
//   - 结算键是 stake 级的（urge-settle / urge-refund），重入只会命中账本重放。
//
// 状态机：active →(CAS)→ settling →(账本成功)→ fulfilled/refunded。
// 账本失败时保持 settling，下一轮用同一个键重驱动。

// PlatformUsername 是托管账户的保留用户名。
const PlatformUsername = "jio_platform"

// 悬赏结算错误。
var (
	ErrUrgeAlreadySettled = errors.New("urge_already_settled")
	errUrgeLedgerMissing  = errors.New("urge_ledger_missing")
)

// UrgeStakeInput 是发起悬赏的入参。
type UrgeStakeInput struct {
	BookID       int64
	UserID       int64
	TargetWords  int64
	DeadlineDays int
	Coins        int64
	OperationKey string
}

// UrgeContributeInput 是追加投入的入参。
type UrgeContributeInput struct {
	StakeID      int64
	BookID       int64
	UserID       int64
	Coins        int64
	OperationKey string
}

// ValidateUrgeStake 校验发起悬赏的业务区间。
//
// 越界不再静默夹到边界：读者填了 90 天，服务端按 30 天成交却回「已发起」，
// 是在替读者做他没同意的决定。错误文案直接面向用户。
func ValidateUrgeStake(targetWords int64, days int, coins int64) error {
	limits := CurrentUrgeLimits()
	if targetWords < limits.MinTargetWords || targetWords > limits.MaxTargetWords {
		return httpx.BadRequest("invalid_target_words", "目标字数需在 1000 至 200000 字之间")
	}
	if days < limits.MinDays || days > limits.MaxDays {
		return httpx.BadRequest("invalid_days", "期限需在 1 至 30 天之间")
	}
	return ValidateUrgeCoins(coins)
}

// ValidateUrgeCoins 校验单笔投入金额的业务区间。
func ValidateUrgeCoins(coins int64) error {
	limits := CurrentUrgeLimits()
	if coins <= 0 || coins > limits.MaxCoins {
		return httpx.BadRequest("invalid_coins", "单笔投入需在 1 至 100000 书币之间")
	}
	return nil
}

// platformUserID 解析（并惰性创建）托管账户 id。
//
// 迁移已插入该用户，这里只是回查；若部署时迁移未跑（老库），补一条。
// 读一次后缓存到 Service 上：托管账户 id 在进程生命周期内不变。
func (s *Service) platformUserID(ctx context.Context) (int64, error) {
	if s.platformUID > 0 {
		return s.platformUID, nil
	}
	if err := s.db.WithContext(ctx).Raw(
		`SELECT id FROM users WHERE username = ?`, PlatformUsername).Scan(&s.platformUID).Error; err != nil {
		return 0, err
	}
	if s.platformUID == 0 {
		if err := s.db.WithContext(ctx).Raw(`
			INSERT INTO users (username, email, status, display_name, password_hash)
			VALUES (?, 'platform@localhost.invalid', 'disabled', '平台托管账户', '')
			ON CONFLICT (username) DO NOTHING
			RETURNING id`, PlatformUsername).Scan(&s.platformUID).Error; err != nil {
			return 0, err
		}
		if s.platformUID == 0 {
			if err := s.db.WithContext(ctx).Raw(
				`SELECT id FROM users WHERE username = ?`, PlatformUsername).Scan(&s.platformUID).Error; err != nil {
				return 0, err
			}
		}
	}
	if s.platformUID == 0 {
		return 0, errors.New("无法解析平台托管账户")
	}
	return s.platformUID, nil
}

// CreateUrgeStake 发起悬赏；首发读者同时投第一笔。
func (s *Service) CreateUrgeStake(ctx context.Context, in UrgeStakeInput) (*UrgeStake, error) {
	if s.led == nil {
		return nil, httpx.Internal("账本服务未装配")
	}
	if in.UserID <= 0 {
		return nil, httpx.Unauthorized("请先登录")
	}
	if in.OperationKey == "" {
		return nil, httpx.BadRequest("missing_operation_key", "缺少幂等键")
	}
	if err := ValidateUrgeStake(in.TargetWords, in.DeadlineDays, in.Coins); err != nil {
		return nil, err
	}
	coins := NormalizeUrgeCoins(in.Coins)
	if coins <= 0 {
		return nil, httpx.BadRequest("invalid_coins", "投入书币无效")
	}

	var book struct {
		ID         int64 `gorm:"column:id"`
		AuthorID   int64 `gorm:"column:author_id"`
		TotalWords int64 `gorm:"column:total_words"`
	}
	if err := s.db.WithContext(ctx).Raw(
		`SELECT id, author_id, total_words FROM novel_books WHERE id = ? AND deleted_at IS NULL`,
		in.BookID).Scan(&book).Error; err != nil {
		return nil, err
	}
	if book.ID == 0 {
		return nil, httpx.NotFound("作品不存在")
	}
	if book.AuthorID == in.UserID {
		return nil, httpx.Forbidden("self_urge_forbidden", "不能给自己的作品投悬赏")
	}

	now := time.Now().UTC()
	stake := UrgeStake{
		BookID:        book.ID,
		TargetWords:   NormalizeUrgeTarget(in.TargetWords),
		BaselineWords: book.TotalWords,
		DeadlineAt:    NormalizeUrgeDeadline(now, in.DeadlineDays),
		Status:        StakeActive,
		Version:       1,
		CreatedAt:     now,
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return tx.Raw(`
			INSERT INTO novel_urge_stakes
				(book_id, target_words, baseline_words, total_pool_coins, backers_count,
				 deadline_at, status, version, created_at)
			VALUES (?, ?, ?, 0, 0, ?, ?, 1, ?)
			RETURNING id`,
			stake.BookID, stake.TargetWords, stake.BaselineWords,
			stake.DeadlineAt, stake.Status, now).Scan(&stake.ID).Error
	})
	if err != nil {
		return nil, err
	}

	if _, err := s.ContributeUrge(ctx, UrgeContributeInput{
		StakeID: stake.ID, BookID: book.ID, UserID: in.UserID, Coins: coins,
		OperationKey: in.OperationKey,
	}); err != nil {
		// 首笔投入失败时把悬赏一并撤销：留下一个空奖池的悬赏对读者毫无意义。
		_ = s.db.WithContext(ctx).Exec(
			`DELETE FROM novel_urge_stakes WHERE id = ? AND total_pool_coins = 0`, stake.ID).Error
		return nil, err
	}
	return s.GetUrgeStake(ctx, stake.ID)
}

// ContributeUrge 向进行中的悬赏追加大额真金书币。
func (s *Service) ContributeUrge(ctx context.Context, in UrgeContributeInput) (*UrgeContribution, error) {
	if s.led == nil {
		return nil, httpx.Internal("账本服务未装配")
	}
	if in.UserID <= 0 {
		return nil, httpx.Unauthorized("请先登录")
	}
	if in.OperationKey == "" {
		return nil, httpx.BadRequest("missing_operation_key", "缺少幂等键")
	}
	if err := ValidateUrgeCoins(in.Coins); err != nil {
		return nil, err
	}
	coins := NormalizeUrgeCoins(in.Coins)
	if coins <= 0 {
		return nil, httpx.BadRequest("invalid_coins", "投入书币无效")
	}

	var stake UrgeStake
	if err := s.db.WithContext(ctx).Raw(
		`SELECT * FROM novel_urge_stakes WHERE id = ?`, in.StakeID).Scan(&stake).Error; err != nil {
		return nil, err
	}
	if stake.ID == 0 {
		return nil, httpx.NotFound("悬赏不存在")
	}
	// 悬赏必须属于路径上的作品：否则换个 book_id 就能绕过作品维度的可见性与互动开关。
	if in.BookID > 0 && stake.BookID != in.BookID {
		return nil, httpx.NotFound("悬赏不存在")
	}

	var bookAuthorID int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT author_id FROM novel_books WHERE id = ?`, stake.BookID).Scan(&bookAuthorID).Error; err != nil {
		return nil, err
	}
	if bookAuthorID == in.UserID {
		return nil, httpx.Forbidden("self_urge_forbidden", "不能给自己的作品投悬赏")
	}

	platformID, err := s.platformUserID(ctx)
	if err != nil {
		return nil, err
	}

	// 幂等键：此时贡献行不存在，只能由 (stake, user, nonce) 派生。
	opKey := ident.Deterministic("urge-contribute", itoa64(stake.ID), itoa64(in.UserID),
		ident.Token(in.OperationKey))
	var contributionID int64

	res, err := s.led.Post(ctx, &ledger.Command{
		OperationKey: opKey,
		Reason:       "urge_contribute",
		Entries: []ledger.Entry{
			{
				UserID: in.UserID, Asset: string(money.AssetCoinsPaid), DeltaMinor: -coins,
				EntryType: "coins_debit", CounterpartyUserID: platformID, Remark: "催更悬赏投入",
			},
			{
				UserID: platformID, Asset: string(money.AssetStakeEscrow), DeltaMinor: coins,
				EntryType: "escrow_in", CounterpartyUserID: in.UserID, Remark: "催更悬赏托管",
			},
		},
		RefType: "novel_urge_stake", RefKey: itoa64(stake.ID),
		ActorUserID: in.UserID,
		Metadata: map[string]any{
			"book_id": stake.BookID, "stake_id": stake.ID, "coins": coins,
		},
	}, ledger.Options{
		Guard: func(ctx context.Context, tx *gorm.DB, _ map[int64]map[string]int64) error {
			// 锁住合约校验状态：并发投入与结算不能交错。
			var cur UrgeStake
			if err := tx.Raw(
				`SELECT status, deadline_at FROM novel_urge_stakes WHERE id = ? FOR UPDATE`,
				stake.ID).Scan(&cur).Error; err != nil {
				return err
			}
			dbNow, nerr := s.dbNow(ctx)
			if nerr != nil {
				return nerr
			}
			if cur.Status != StakeActive || !cur.DeadlineAt.After(dbNow) {
				return httpx.Conflict("urge_closed", "悬赏已结束，无法继续投入")
			}
			return nil
		},
		Mutation: func(ctx context.Context, tx *gorm.DB, _ *ledger.Result) error {
			if err := tx.Raw(`
				INSERT INTO novel_urge_contributions
					(stake_id, user_id, coins_contributed, ledger_op_key, status, created_at)
				VALUES (?, ?, ?, ?, ?, now())
				RETURNING id`,
				stake.ID, in.UserID, coins, opKey, ContributionHeld).Scan(&contributionID).Error; err != nil {
				return err
			}
			// CAS：只有仍 active 的合约才接受追加，防止与结算竞态。
			res := tx.Exec(`
				UPDATE novel_urge_stakes
				SET total_pool_coins = total_pool_coins + ?, backers_count = backers_count + 1,
				    version = version + 1
				WHERE id = ? AND status = ?`, coins, stake.ID, StakeActive)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return httpx.Conflict("urge_closed", "悬赏已结束，无法继续投入")
			}
			return tx.Exec(`UPDATE novel_books SET urge_pool_coins = urge_pool_coins + ? WHERE id = ?`,
				coins, stake.BookID).Error
		},
	})
	if err != nil {
		return nil, err
	}

	// 重放路径不会执行 Mutation，贡献行由 op_key 回查。
	if res.Replayed || contributionID == 0 {
		if err := s.db.WithContext(ctx).Raw(
			`SELECT id FROM novel_urge_contributions WHERE ledger_op_key = ?`, opKey).
			Scan(&contributionID).Error; err != nil {
			return nil, err
		}
	}
	return &UrgeContribution{
		ID: contributionID, StakeID: stake.ID, UserID: in.UserID,
		Coins: coins, LedgerOpKey: opKey, Status: ContributionHeld,
	}, nil
}

// GetUrgeStake 读取单个悬赏。
func (s *Service) GetUrgeStake(ctx context.Context, stakeID int64) (*UrgeStake, error) {
	var st UrgeStake
	if err := s.db.WithContext(ctx).Raw(
		`SELECT * FROM novel_urge_stakes WHERE id = ?`, stakeID).Scan(&st).Error; err != nil {
		return nil, err
	}
	if st.ID == 0 {
		return nil, httpx.NotFound("悬赏不存在")
	}
	return &st, nil
}

// ActiveUrges 返回作品下进行中的悬赏（按截止时间升序）。
func (s *Service) ActiveUrges(ctx context.Context, bookID int64, limit int) ([]UrgeStake, error) {
	if limit <= 0 || limit > 20 {
		limit = 5
	}
	var out []UrgeStake
	if err := s.db.WithContext(ctx).Raw(`
		SELECT * FROM novel_urge_stakes
		WHERE book_id = ? AND status = ?
		ORDER BY deadline_at ASC LIMIT ?`, bookID, StakeActive, limit).Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// UrgeMyCoins 返回某读者在作品各悬赏上的在托管投入合计，键是 stake id。
//
// 匿名读者返回空表。只看 held：已结算/已退回的投入不再属于「我的当前投入」，
// 混进进度条旁的数字会让读者以为钱还在池子里。
func (s *Service) UrgeMyCoins(ctx context.Context, bookID, userID int64) (map[int64]int64, error) {
	out := map[int64]int64{}
	if userID <= 0 {
		return out, nil
	}
	var rows []struct {
		StakeID int64 `gorm:"column:stake_id"`
		Coins   int64 `gorm:"column:coins"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT c.stake_id, COALESCE(SUM(c.coins_contributed), 0) AS coins
		FROM novel_urge_contributions c
		JOIN novel_urge_stakes st ON st.id = c.stake_id
		WHERE st.book_id = ? AND c.user_id = ? AND c.status = ?
		GROUP BY c.stake_id`, bookID, userID, ContributionHeld).Scan(&rows).Error; err != nil {
		return out, err
	}
	for _, row := range rows {
		out[row.StakeID] = row.Coins
	}
	return out, nil
}

// UrgeProgressOf 返回悬赏的最新进度（已加更字数）。
func (s *Service) UrgeProgressOf(ctx context.Context, stake UrgeStake) (int64, error) {
	var total int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT COALESCE(total_words, 0) FROM novel_books WHERE id = ?`, stake.BookID).Scan(&total).Error; err != nil {
		return 0, err
	}
	return UrgeProgress(total, stake.BaselineWords), nil
}

// SettleUrgeResult 是一次结算扫描的统计。
type SettleUrgeResult struct {
	Fulfilled int
	Refunded  int
	Deferred  int // 保持 settling 等待重试/人工对账
}

// SettleUrgeStakes 结算所有到点的悬赏，供 Asynq 每分钟调用。
//
// 每个合约：
//  1. CAS active → settling（短事务，避免持锁做账本 IO）；
//  2. 读贡献与书籍字数，跑纯函数 PlanUrgeSettlement；
//  3. 用 stake 级幂等键提交一笔账本事务；
//  4. CAS settling → fulfilled/refunded，并同步贡献行状态。
//
// 任一步失败只影响当前合约：保持 settling，下一轮重驱动（账本重放保证不重复付款）。
func (s *Service) SettleUrgeStakes(ctx context.Context, limit int) (SettleUrgeResult, error) {
	var out SettleUrgeResult
	if s.led == nil {
		return out, errUrgeLedgerMissing
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	now, err := s.dbNow(ctx)
	if err != nil {
		return out, err
	}

	var dues []UrgeStake
	if err := s.db.WithContext(ctx).Raw(`
		SELECT * FROM novel_urge_stakes
		WHERE status IN (?, ?) AND deadline_at <= ?
		ORDER BY deadline_at ASC LIMIT ?`,
		StakeActive, StakeSettling, now, limit).Scan(&dues).Error; err != nil {
		return out, err
	}

	for _, st := range dues {
		if st.Status == StakeActive {
			// CAS 抢占：两个 worker 并发时只有一个能推进。
			res := s.db.WithContext(ctx).Exec(`
				UPDATE novel_urge_stakes SET status = ?, version = version + 1
				WHERE id = ? AND status = ? AND deadline_at <= ? AND version = ?`,
				StakeSettling, st.ID, StakeActive, now, st.Version)
			if res.Error != nil {
				s.log.Warn("催更结算抢占失败", "stake_id", st.ID, "err", res.Error)
				out.Deferred++
				continue
			}
			if res.RowsAffected != 1 {
				// 已被其它 worker 抢走或状态已变：本轮跳过，不算失败。
				continue
			}
			st.Status = StakeSettling
		}

		settled, err := s.settleOneUrge(ctx, st, now)
		if err != nil {
			s.log.Error("催更结算失败，保持 settling 等待重试",
				"stake_id", st.ID, "book_id", st.BookID, "err", err)
			out.Deferred++
			continue
		}
		switch settled {
		case StakeFulfilled:
			out.Fulfilled++
		case StakeRefunded:
			out.Refunded++
		}
	}
	return out, nil
}

// settleOneUrge 结算单个已进入 settling 的合约。
func (s *Service) settleOneUrge(ctx context.Context, st UrgeStake, now time.Time) (string, error) {
	var contribs []UrgeContribution
	if err := s.db.WithContext(ctx).Raw(
		`SELECT * FROM novel_urge_contributions WHERE stake_id = ? AND status = ? ORDER BY id ASC`,
		st.ID, ContributionHeld).Scan(&contribs).Error; err != nil {
		return "", err
	}
	var totalWords int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT COALESCE(total_words, 0) FROM novel_books WHERE id = ?`, st.BookID).
		Scan(&totalWords).Error; err != nil {
		return "", err
	}

	decision, err := PlanUrgeSettlement(st, now, contribs, totalWords)
	if err != nil {
		if errors.Is(err, ErrUrgePoolMismatch) {
			// 奖实不符：绝不能部分退款，保持 settling 等人工对账。
			return "", fmt.Errorf("%w: stake=%d pool=%d", err, st.ID, st.TotalPool)
		}
		if errors.Is(err, ErrUrgeNotDue) {
			// 状态或时间已变（例如被人工撤销）：恢复 active 让下一轮重新判定。
			_ = s.db.WithContext(ctx).Exec(`
				UPDATE novel_urge_stakes SET status = ? WHERE id = ? AND status = ?`,
				StakeActive, st.ID, StakeSettling).Error
			return "", nil
		}
		return "", err
	}

	platformID, err := s.platformUserID(ctx)
	if err != nil {
		return "", err
	}

	// 空奖池：没有任何资金动作，只推进状态。
	if decision.SettledCoins == 0 {
		return decision.Status, s.finishUrgeTx(ctx, st, decision)
	}

	res, err := s.led.Post(ctx, s.urgeLedgerCommand(ctx, st, decision, platformID),
		ledger.Options{
			Mutation: func(ctx context.Context, tx *gorm.DB, _ *ledger.Result) error {
				return s.applyUrgeSettlementTx(tx, st, decision)
			},
		})
	if err != nil {
		return "", err
	}
	if res.Replayed {
		// 账本已记过账（上一轮崩溃在 Mutation 之后）：补一次状态收敛。
		if err := s.finishUrgeTx(ctx, st, decision); err != nil {
			return "", err
		}
	}
	return decision.Status, nil
}

// urgeLedgerCommand 按结算计划构造账本命令。
func (s *Service) urgeLedgerCommand(ctx context.Context, st UrgeStake, d UrgeDecision,
	platformID int64) *ledger.Command {
	entries := make([]ledger.Entry, 0, 1+len(d.Refunds))
	if d.Status == StakeFulfilled {
		var authorID int64
		if err := s.db.WithContext(ctx).Raw(
			`SELECT author_id FROM novel_books WHERE id = ?`, st.BookID).Scan(&authorID).Error; err != nil {
			s.log.Error("读取催更作品作者失败", "book_id", st.BookID, "err", err)
		}
		entries = append(entries,
			ledger.Entry{
				UserID: platformID, Asset: string(money.AssetStakeEscrow), DeltaMinor: -d.PayoutMinor,
				EntryType: "escrow_out", CounterpartyUserID: authorID, Remark: "催更悬赏放款",
			},
			ledger.Entry{
				UserID: authorID, Asset: string(money.AssetRoyaltyCash), DeltaMinor: d.PayoutMinor,
				EntryType: "royalty_cash", CounterpartyUserID: platformID, Remark: "催更悬赏稿费",
			})
	} else {
		entries = append(entries, ledger.Entry{
			UserID: platformID, Asset: string(money.AssetStakeEscrow), DeltaMinor: -d.SettledCoins,
			EntryType: "escrow_out", Remark: "催更悬赏未达标退款",
		})
		for _, r := range d.Refunds {
			entries = append(entries, ledger.Entry{
				UserID: r.UserID, Asset: string(money.AssetCoinsPaid), DeltaMinor: r.Coins,
				EntryType: "coins_credit", CounterpartyUserID: platformID, Remark: "催更悬赏退款",
			})
		}
	}
	reason := "urge_settle"
	if d.Status == StakeRefunded {
		reason = "urge_refund"
	}
	return &ledger.Command{
		OperationKey: ident.Deterministic("urge-"+d.Status, itoa64(st.ID)),
		Reason:       reason,
		Entries:      entries,
		RefType:      "novel_urge_stake",
		RefKey:       itoa64(st.ID),
		ActorUserID:  0,
		Metadata: map[string]any{
			"book_id": st.BookID, "stake_id": st.ID,
			"settled_coins": d.SettledCoins, "status": d.Status,
		},
	}
}

// applyUrgeSettlementTx 在账本事务内推进合约与贡献状态。
func (s *Service) applyUrgeSettlementTx(tx *gorm.DB, st UrgeStake, d UrgeDecision) error {
	// 直接用 SQL now()：settled_at 与 deadline_at 必须同一时钟口径。
	return s.applyUrgeSettlementAt(tx, st, d)
}

// applyUrgeSettlementAt 用数据库时间写 settled_at。
func (s *Service) applyUrgeSettlementAt(tx *gorm.DB, st UrgeStake, d UrgeDecision) error {
	res := tx.Exec(`
		UPDATE novel_urge_stakes
		SET status = ?, settled_at = COALESCE(settled_at, now()), version = version + 1
		WHERE id = ? AND status = ?`, d.Status, st.ID, StakeSettling)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		// 已被另一路径结算：不是错误，账本重放入口已经处理过一致性。
		return nil
	}
	contribStatus := ContributionSettled
	if d.Status == StakeRefunded {
		contribStatus = ContributionRefunded
	}
	if err := tx.Exec(`
		UPDATE novel_urge_contributions SET status = ?
		WHERE stake_id = ? AND status = ?`,
		contribStatus, st.ID, ContributionHeld).Error; err != nil {
		return err
	}
	// 作品上的奖池缓存归零：结算完成后该书不应再显示「悬赏中」的金额。
	return tx.Exec(`UPDATE novel_books SET urge_pool_coins = GREATEST(urge_pool_coins - ?, 0) WHERE id = ?`,
		st.TotalPool, st.BookID).Error
}

// finishUrgeTx 在账本重放路径上收敛状态（账本已记账，只需补业务状态）。
func (s *Service) finishUrgeTx(ctx context.Context, st UrgeStake, d UrgeDecision) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.applyUrgeSettlementTx(tx, st, d)
	})
}

// PlatformEscrowBalance 返回托管账户余额，供对账巡检。
func (s *Service) PlatformEscrowBalance(ctx context.Context) (int64, error) {
	platformID, err := s.platformUserID(ctx)
	if err != nil {
		return 0, err
	}
	var bal int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT COALESCE(balance_minor, 0) FROM ledger_accounts WHERE user_id = ? AND asset = ?`,
		platformID, string(money.AssetStakeEscrow)).Scan(&bal).Error; err != nil {
		return 0, err
	}
	return bal, nil
}

// OpenUrgePools 返回所有未结算合约的奖池合计，用于与托管余额对账。
func (s *Service) OpenUrgePools(ctx context.Context) (int64, error) {
	var sum int64
	err := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(SUM(total_pool_coins), 0) FROM novel_urge_stakes
		WHERE status IN (?, ?)`, StakeActive, StakeSettling).Scan(&sum).Error
	return sum, err
}

// dbNow 返回数据库时钟的当前时间（UTC）。
//
// 催更的所有时间判定都以数据库为准：deadline_at 由 SQL 的 now() 写入，
// 应用进程与数据库的时区/时钟偏差（容器里应用 UTC、数据库本地时区很常见）
// 会让「已到期」的判定错开数小时，导致结算任务扫不到本应结算的合约。
func (s *Service) dbNow(ctx context.Context) (time.Time, error) {
	var now time.Time
	// 必须用 Row().Scan：GORM 的 Scan 对应的是「结果集 → 结构体/切片」，
	// 直接 Scan(&time.Time) 会静默留下零值，让所有时间比较都变成 false。
	if err := s.db.WithContext(ctx).Raw(`SELECT now()`).Row().Scan(&now); err != nil {
		return time.Time{}, err
	}
	return now.UTC(), nil
}
