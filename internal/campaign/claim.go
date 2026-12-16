package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/ident"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
)

// 领奖的两阶段流程。
//
// 顺序是安全性的核心：**先占预算，再发币**。
//   - 反过来（先发币再占额度）一旦额度不足，已经发出去的币收不回来；
//   - 先占额度、发币失败则停在 grant_pending，由 RepairPendingGrants 重放，
//     结果只会是「少发」而绝不可能是「超发」。

// ErrAlreadyClaimed 表示该用户在该周期已经领过这一档。
var ErrAlreadyClaimed = errors.New("该奖励已领取")

// ErrTierNotReached 表示阅读时长还没达到该档位门槛。
var ErrTierNotReached = errors.New("尚未达到该档位")

// ErrTierUnknown 表示档位 key 不存在。
var ErrTierUnknown = errors.New("档位不存在")

// ClaimResult 是一次领奖的结果。
type ClaimResult struct {
	CampaignID   int64     `json:"campaign_id"`
	CampaignCode string    `json:"campaign_code"`
	TierKey      string    `json:"tier_key"`
	CycleKey     string    `json:"cycle_key"`
	Coins        int64     `json:"coins"`
	LotID        int64     `json:"lot_id,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
	Replayed     bool      `json:"replayed"`
}

// ClaimTier 领取指定活动的指定档位。
//
// campaignCode 为空时使用内置阅读宝箱。cycleKey 为空时按站点当日推导。
func (s *Service) ClaimTier(ctx context.Context, userID int64, campaignCode, tierKey, cycleKey string) (*ClaimResult, error) {
	if userID <= 0 {
		return nil, errors.New("请先登录")
	}
	if s == nil || s.db == nil || s.ledger == nil {
		return nil, errors.New("活动服务未装配")
	}
	if cycleKey == "" {
		cycleKey = s.cycleKey(time.Now().UTC())
	}

	var camp *Campaign
	var err error
	if campaignCode == "" || campaignCode == DefaultChestCode {
		camp, err = s.EnsureDefaultChest(ctx)
	} else {
		camp, err = s.ResolveCampaign(ctx, campaignCode)
	}
	if err != nil {
		return nil, err
	}
	rules, err := camp.rules()
	if err != nil {
		return nil, err
	}
	tier, ok := Tiers(rules.Tiers).Find(tierKey)
	if !ok {
		return nil, ErrTierUnknown
	}
	now := time.Now().UTC()
	if !camp.ActiveInWindow(now) {
		return nil, ErrCampaignInactive
	}

	// 领取门槛以进度行为准：心跳已经通过 seedTierClaim 把它推进到
	// claimable/in_progress。这样即使 Redis 被清空（或测试直接预置进度行），
	// 领奖判定依然与用户看到的宝箱状态一致。
	//
	// 若进度行还是 in_progress，再用 Redis 当日秒数兜底校正一次——覆盖
	// 「心跳写入成功但进度行更新失败」这种中间态。
	var claimRow struct {
		ID       int64  `gorm:"column:id"`
		Status   string `gorm:"column:status"`
		Target   int64  `gorm:"column:target_val"`
		Progress int64  `gorm:"column:progress_val"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT id, status, target_val, progress_val FROM user_campaign_claims
		WHERE campaign_id = ? AND user_id = ? AND tier_key = ? AND cycle_key = ?`,
		camp.ID, userID, tier.Key, cycleKey).Scan(&claimRow).Error; err != nil {
		return nil, err
	}
	if claimRow.ID == 0 {
		// 从未建立进度行：用户还没产生任何有效阅读。
		return nil, ErrTierNotReached
	}
	progress := claimRow.Progress
	if claimRow.Status != ClaimClaimable {
		if redisSeconds, rerr := s.todaySeconds(ctx, userID, cycleKey); rerr == nil {
			if redisSeconds > progress {
				progress = redisSeconds
			}
		}
	}
	if claimRow.Status != ClaimClaimable && progress < tier.TargetSeconds() {
		return nil, ErrTierNotReached
	}

	rewardJSON := fmt.Sprintf(
		`{"tier":"%s","minutes":%d,"coins":%d,"expire_days":%d,"cycle":"%s"}`,
		tier.Key, tier.Minutes, tier.Coins, tier.ExpireDays, cycleKey)

	// 第一步：单事务里「占档位 + 占预算」。
	// 两者必须同生同死：档位占到了但额度不足要回滚，否则用户会看到
	// 「已领取」但一分钱没有。
	var outcome budgetOutcome
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 1a. 档位占用。UNIQUE(campaign_id,user_id,tier_key,cycle_key) 保证
		//     同一用户同一档只有一行；状态条件保证只有一次能成功翻转。
		res := tx.Exec(`
			UPDATE user_campaign_claims
			SET status = ?, claimed_at = now(), progress_val = ?, target_val = ?,
			    reward_snapshot = ?::jsonb
			WHERE id = ? AND status IN (?, ?)`,
			ClaimGrantPending, progress, tier.TargetSeconds(), rewardJSON,
			claimRow.ID, ClaimInProgress, ClaimClaimable)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			// 没有可翻转的行：状态已被别的并发请求抢走（或已领过）。
			// 正确反馈是「已领取/不可领取」，而不是默默成功。
			return ErrAlreadyClaimed
		}

		// 1b. 预算 CAS。失败则整笔事务回滚，档位回到原状态。
		bo, berr := s.consumeBudgetTx(ctx, tx, camp.ID, tier.Coins)
		if berr != nil {
			return berr
		}
		outcome = bo
		return nil
	})
	if err != nil {
		return nil, err
	}
	// 熔断翻转已经随事务提交；这时才发告警（只触发一次）。
	if outcome.CircuitTriggered {
		s.notifyCircuitBroken(ctx, camp.ID)
	}

	// 第二步：发赠币（独立事务，幂等）。失败停在 grant_pending。
	res, err := s.grantBonus(ctx, userID, camp.ID, tier, cycleKey)
	if err != nil {
		s.log.Error("活动奖励发放失败，等待重放",
			"campaign_id", camp.ID, "user_id", userID, "tier", tier.Key, "err", err)
		return nil, fmt.Errorf("奖励发放失败，已记录待重试: %w", err)
	}

	// 第三步：标记为已领取。
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE user_campaign_claims
		SET status = ?, ledger_op_key = ?
		WHERE campaign_id = ? AND user_id = ? AND tier_key = ? AND cycle_key = ?
		  AND status = ?`,
		ClaimClaimed, res.SourceOpKey,
		camp.ID, userID, tier.Key, cycleKey, ClaimGrantPending).Error; err != nil {
		// 币已经发了；这里失败只会让下一次 RepairPendingGrants 重放，
		// 由于 SourceOpKey 幂等，不会重复发币。
		s.log.Warn("标记领奖完成失败（币已发放）",
			"campaign_id", camp.ID, "user_id", userID, "err", err)
	}

	if s.events != nil {
		s.events.Publish(ctx, TopicCampaignTierClaimed, TierClaimedEvent{
			CampaignID: camp.ID, UserID: userID, TierKey: tier.Key,
			CycleKey: cycleKey, Coins: tier.Coins,
		})
	}

	return &ClaimResult{
		CampaignID: camp.ID, CampaignCode: camp.Code, TierKey: tier.Key,
		CycleKey: cycleKey, Coins: tier.Coins, LotID: res.LotID,
		ExpiresAt: res.ExpiresAt, Replayed: res.Replayed,
	}, nil
}

// grantBonus 发放赠币。幂等键由 (活动, 用户, 档位, 周期) 派生。
func (s *Service) grantBonus(ctx context.Context, userID, campaignID int64, tier Tier, cycleKey string) (*ledger.GrantBonusResult, error) {
	opKey := ident.Deterministic("campaign-claim",
		fmt.Sprintf("%d", campaignID),
		fmt.Sprintf("%d", userID),
		tier.Key, cycleKey)
	expireDays := tier.ExpireDays
	if expireDays <= 0 {
		expireDays = 7
	}
	return s.ledger.GrantBonusCoins(ctx, &ledger.GrantBonusRequest{
		UserID:           userID,
		SourceOpKey:      opKey,
		InitialCoins:     tier.Coins,
		ExpiresAt:        time.Now().UTC().AddDate(0, 0, expireDays),
		SourceCampaignID: campaignID,
		ActorUserID:      userID,
		Metadata: map[string]any{
			"campaign_id": campaignID,
			"tier_key":    tier.Key,
			"cycle_key":   cycleKey,
		},
	}, ledger.Options{})
}

// RepairPendingGrants 重放 grant_pending 的领奖记录（Asynq 每 5 分钟）。
//
// 返回成功补发的条数。超过 24 小时仍未成功的记录会记 Error 日志并保留，
// 等待人工核对——这类记录对应的额度已经占用，不会被再次发出去。
func (s *Service) RepairPendingGrants(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 200
	}
	var claims []struct {
		ID             int64     `gorm:"column:id"`
		CampaignID     int64     `gorm:"column:campaign_id"`
		UserID         int64     `gorm:"column:user_id"`
		TierKey        string    `gorm:"column:tier_key"`
		CycleKey       string    `gorm:"column:cycle_key"`
		UpdatedAt      time.Time `gorm:"column:updated_at"`
		RuleConfig     []byte    `gorm:"column:rule_config"`
		Code           string    `gorm:"column:code"`
		RewardSnapshot []byte    `gorm:"column:reward_snapshot"`
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT c.id, c.campaign_id, c.user_id, c.tier_key, c.cycle_key, c.updated_at,
		       c.reward_snapshot, k.rule_config, k.code
		FROM user_campaign_claims c
		JOIN campaigns k ON k.id = c.campaign_id
		WHERE c.status = ?
		ORDER BY c.updated_at ASC
		LIMIT ?`, ClaimGrantPending, limit).Scan(&claims).Error
	if err != nil {
		return 0, err
	}

	fixed := 0
	for _, c := range claims {
		// 旧逻辑：按 rule_config.tiers 重放（兼容历史阅读宝箱记录）。
		// 找不到档位时不直接 continue，落到下面的通用补偿。
		if s.replayLegacyTier(ctx, c.ID, c.UserID, c.CampaignID, c.TierKey, c.CycleKey, c.RuleConfig) {
			fixed++
			continue
		}
		// 通用补偿：按 reward_snapshot 解析 RewardSpec，用奖励管线重放。
		ok, gerr := s.repairBySnapshot(ctx, c.ID, c.CampaignID, c.UserID, c.TierKey, c.CycleKey, c.RewardSnapshot)
		if ok {
			fixed++
			continue
		}
		if gerr != nil && time.Since(c.UpdatedAt) > 24*time.Hour {
			s.log.Error("活动奖励超过 24 小时仍未发出，需人工核对",
				"claim_id", c.ID, "campaign_id", c.CampaignID,
				"user_id", c.UserID, "tier", c.TierKey, "err", gerr)
		}
	}
	return fixed, nil
}

// replayLegacyTier 用 rule_config.tiers 重放一条旧领取记录；找不到档位或发奖失败返回 false。
func (s *Service) replayLegacyTier(ctx context.Context, claimID, userID, campaignID int64, tierKey, cycleKey string, ruleConfig []byte) bool {
	rc, perr := ParseRuleConfig(ruleConfig)
	if perr != nil {
		return false
	}
	rc, perr = rc.Normalize()
	if perr != nil {
		return false
	}
	tier, ok := Tiers(rc.Tiers).Find(tierKey)
	if !ok {
		return false
	}
	res, gerr := s.grantBonus(ctx, userID, campaignID, tier, cycleKey)
	if gerr != nil {
		return false
	}
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE user_campaign_claims SET status = ?, ledger_op_key = ?
		WHERE id = ? AND status = ?`,
		ClaimClaimed, res.SourceOpKey, claimID, ClaimGrantPending).Error; err != nil {
		s.log.Warn("补发后标记失败", "claim_id", claimID, "err", err)
		return false
	}
	return true
}

// repairBySnapshot 依据 reward_snapshot 用奖励管线重放一条 grant_pending 记录。
//
// 返回 (是否补发成功, 错误)。快照缺失或非法时返回 (false, nil) 交由调用方跳过。
func (s *Service) repairBySnapshot(ctx context.Context, claimID, campaignID, userID int64, tierKey, cycleKey string, snapshot []byte) (bool, error) {
	if len(snapshot) == 0 {
		return false, nil
	}
	var spec RewardSpec
	if err := json.Unmarshal(snapshot, &spec); err != nil || spec.Type == "" {
		return false, nil
	}
	claim := &Claim{ID: claimID, CampaignID: campaignID, UserID: userID, TierKey: tierKey, CycleKey: cycleKey}
	grantRef, gerr := s.rewards.Grant(ctx, s.MechanicEnv(), claim, spec)
	if gerr != nil {
		return false, gerr
	}
	if spec.Type == rewardTypeBonusCoins {
		if err := s.db.WithContext(ctx).Exec(`
			UPDATE user_campaign_claims SET status = ?, ledger_op_key = ?
			WHERE id = ? AND status = ?`,
			ClaimClaimed, grantRef, claimID, ClaimGrantPending).Error; err != nil {
			s.log.Warn("补发后标记失败", "claim_id", claimID, "err", err)
			return false, err
		}
	} else {
		if err := s.db.WithContext(ctx).Exec(`
			UPDATE user_campaign_claims SET status = ?, grant_ref = ?
			WHERE id = ? AND status = ?`,
			ClaimClaimed, grantRef, claimID, ClaimGrantPending).Error; err != nil {
			s.log.Warn("补发后标记失败", "claim_id", claimID, "err", err)
			return false, err
		}
	}
	return true, nil
}

// SeedTierClaim 确保用户的档位进度行存在（心跳路径调用）。
//
// 状态：达到门槛即 claimable，否则 in_progress。已经 claimed / grant_pending
// 的行绝不回退——用户领过就是领过，进度继续增长不该重开领取资格。
func (s *Service) seedTierClaim(ctx context.Context, campaignID, userID int64, tier Tier, cycleKey string, progress int64) error {
	status := ClaimInProgress
	if progress >= tier.TargetSeconds() {
		status = ClaimClaimable
	}
	return s.db.WithContext(ctx).Exec(`
		INSERT INTO user_campaign_claims
			(campaign_id, user_id, tier_key, cycle_key, progress_val, target_val, status)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (campaign_id, user_id, tier_key, cycle_key) DO UPDATE
			SET progress_val = GREATEST(user_campaign_claims.progress_val, EXCLUDED.progress_val),
			    status = CASE
			        WHEN user_campaign_claims.status IN ('claimed','grant_pending') THEN user_campaign_claims.status
			        WHEN GREATEST(user_campaign_claims.progress_val, EXCLUDED.progress_val) >= user_campaign_claims.target_val
			            THEN 'claimable'
			        ELSE 'in_progress' END`,
		campaignID, userID, tier.Key, cycleKey, progress, tier.TargetSeconds(), status).Error
}
