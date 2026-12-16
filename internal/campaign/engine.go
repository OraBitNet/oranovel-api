package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// 前台活动中心与通用领奖引擎。
//
// 这一层把「活动详情展示」「按 node_key 领奖」「签到」从按玩法硬编码的旧接口
// 中抽出来，统一走机制注册表：机制只需实现 Mechanic，可选实现 NodeSource
// 以在详情页展示全部档位（而不只是已达标档位）。发奖仍复用两阶段流程
// （先占预算、再发奖，失败停在 grant_pending 由 RepairPendingGrants 补偿）。

// rewardTypeBonusCoins 是赠币奖励类型标识（与 BonusCoinsHandler.Type 一致）。
const rewardTypeBonusCoins = "bonus_coins"

// NodeView 是活动详情页展示的单个档位（奖励节点）状态。
type NodeView struct {
	// Key 是档位/节点稳定标识。
	Key string `json:"key"`
	// Target 是达成该节点所需的目标值。
	Target int64 `json:"target"`
	// Progress 是用户当前周期在该节点指标上的进度。
	Progress int64 `json:"progress"`
	// Status 是节点状态：in_progress / claimable / claimed / grant_pending。
	Status string `json:"status"`
	// Reward 是该节点的奖励配置。
	Reward RewardSpec `json:"reward"`
	// Meta 是机制自定义的附加信息（如 task 的 metric）。
	Meta map[string]any `json:"meta,omitempty"`
}

// CampaignView 是活动详情/列表项，包含活动本身、当前周期、用户进度与档位状态。
type CampaignView struct {
	Campaign Campaign         `json:"campaign"`
	CycleKey string           `json:"cycle_key"`
	Progress map[string]int64 `json:"progress"`
	Nodes    []NodeView       `json:"nodes"`
}

// CheckinResult 是一次签到的结果（字段与原 mechanics/checkin 定义一致）。
type CheckinResult struct {
	// Date 是签到日期（站点时区，yyyy-MM-dd）。
	Date string `json:"date"`
	// StreakDays 是签到后的连续签到天数。
	StreakDays int `json:"streak_days"`
	// Replayed 表示当天已签过、本次为幂等重放。
	Replayed bool `json:"replayed"`
}

// CheckinState 是签到日历与节点状态，供前台日历展示（字段与原定义一致）。
type CheckinState struct {
	// Month 是当前月份（yyyy-MM）。
	Month string `json:"month"`
	// Days 是当月已签到日期列表（yyyy-MM-dd，升序）。
	Days []string `json:"days"`
	// StreakDays 是当前连续签到天数。
	StreakDays int `json:"streak_days"`
	// Nodes 是当前可领取的奖励节点。
	Nodes []ClaimNode `json:"nodes"`
}

// NodeSource 是可选接口：详情页需要展示机制配置的**全部**档位（包括未达标的），
// 而 Mechanic.Evaluate 只返回已达标节点。实现该接口的机制会走 Nodes 组装全量档位。
type NodeSource interface {
	Nodes(c *Campaign) ([]ClaimNode, error)
}

// CampaignView 组装单个活动的详情视图（含用户进度与档位状态）。
func (s *Service) CampaignView(ctx context.Context, userID int64, code string) (*CampaignView, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("活动服务未装配")
	}
	camp, err := s.ResolveCampaign(ctx, code)
	if err != nil {
		return nil, err
	}
	return s.buildView(ctx, userID, camp)
}

// ListCampaignViews 返回当前时间窗内 active 的活动视图（按 id 倒序）。
//
// 匿名用户（userID=0）也能读取：progress 为空，节点状态按 0 进度计算。
func (s *Service) ListCampaignViews(ctx context.Context, userID int64) ([]CampaignView, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("活动服务未装配")
	}
	now := time.Now()
	var camps []Campaign
	if err := s.db.WithContext(ctx).
		Where("status = ? AND start_at <= ? AND end_at > ?", StatusActive, now, now).
		Order("id DESC").Find(&camps).Error; err != nil {
		return nil, err
	}
	out := make([]CampaignView, 0, len(camps))
	for i := range camps {
		v, err := s.buildView(ctx, userID, &camps[i])
		if err != nil {
			// 单个活动配置异常不应拖垮整个列表：记录并跳过。
			if s.log != nil {
				s.log.Warn("组装活动视图失败，已跳过", "campaign_id", camps[i].ID, "err", err)
			}
			continue
		}
		out = append(out, *v)
	}
	return out, nil
}

// buildView 由已知活动对象组装详情视图（内部复用，避免列表逐条重复查库）。
func (s *Service) buildView(ctx context.Context, userID int64, camp *Campaign) (*CampaignView, error) {
	m, ok := s.registry.Resolve(camp.CampaignType)
	if !ok {
		return nil, fmt.Errorf("未知的活动类型: %s", camp.CampaignType)
	}
	now := time.Now()
	cycleKey, err := CycleKeyForCampaign(camp, now, s.loc)
	if err != nil {
		// 周期配置异常时回落到站点当日，保证详情页仍可展示。
		cycleKey, _ = CycleSpec{Kind: CycleDaily}.Key(now, s.loc)
	}
	env := s.MechanicEnv()

	// 进度快照：登录用户读 DB+Redis 合并值，匿名用户为空。
	progress := map[string]int64{}
	if userID > 0 && s.progress != nil {
		snap, err := s.progress.Snapshot(ctx, camp.ID, userID, cycleKey)
		if err != nil {
			return nil, err
		}
		progress = snap
	}

	// 签到活动的进度以 user_campaign_checkins 的连签天数为权威来源：进度快照
	// （user_campaign_progress）并不记录签到天数，若不额外读取，详情页的
	// daily/streak 节点进度会一直显示 0/1。查询失败只记 warn，不阻断视图；
	// 匿名用户（userID<=0）不读，保持 0。
	if camp.CampaignType == "checkin" && userID > 0 {
		streak, serr := s.latestCheckinStreak(ctx, camp.ID, userID)
		if serr != nil {
			if s.log != nil {
				s.log.Warn("读取签到连签天数失败，进度按 0 处理",
					"campaign_id", camp.ID, "user_id", userID, "err", serr)
			}
		} else {
			progress["checkin_days"] = int64(streak)
		}
	}

	// 档位来源：优先 NodeSource（展示全部档位），否则退回 Evaluate（仅达标档位）。
	var nodes []ClaimNode
	if ns, ok := m.(NodeSource); ok {
		nodes, err = ns.Nodes(camp)
	} else {
		nodes, err = m.Evaluate(ctx, env, camp, userID, cycleKey)
	}
	if err != nil {
		return nil, err
	}

	// 该周期已存在的领取记录：tier_key -> status，用于覆盖展示状态。
	claims := map[string]string{}
	if userID > 0 {
		var rows []struct {
			TierKey string `gorm:"column:tier_key"`
			Status  string `gorm:"column:status"`
		}
		if err := s.db.WithContext(ctx).Raw(`
			SELECT tier_key, status FROM user_campaign_claims
			WHERE campaign_id = ? AND user_id = ? AND cycle_key = ?`,
			camp.ID, userID, cycleKey).Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			claims[r.TierKey] = r.Status
		}
	}

	nodeViews := make([]NodeView, 0, len(nodes))
	for _, n := range nodes {
		prog := progress[nodeMetricKey(camp, n)]
		status := nodeStatus(n, prog, claims[n.Key])
		nodeViews = append(nodeViews, NodeView{
			Key:      n.Key,
			Target:   n.Target,
			Progress: prog,
			Status:   status,
			Reward:   n.Reward,
			Meta:     n.Meta,
		})
	}

	return &CampaignView{
		Campaign: *camp,
		CycleKey: cycleKey,
		Progress: progress,
		Nodes:    nodeViews,
	}, nil
}

// nodeMetricKey 返回节点进度对应的指标键：task 从 Meta.metric 取（缺省 read_seconds），
// 签到节点不带 metric，回落到签到天数指标 checkin_days。
func nodeMetricKey(camp *Campaign, node ClaimNode) string {
	if node.Meta != nil {
		if v, ok := node.Meta["metric"].(string); ok && v != "" {
			return v
		}
	}
	if camp.CampaignType == "checkin" {
		return "checkin_days"
	}
	return "read_seconds"
}

// nodeStatus 计算节点展示状态：已有领取行以行状态为准，否则按进度判定可领取/进行中。
func nodeStatus(node ClaimNode, progress int64, claimStatus string) string {
	if claimStatus != "" {
		return claimStatus
	}
	if progress >= node.Target {
		return ClaimClaimable
	}
	return ClaimInProgress
}

// latestCheckinStreak 读取用户在某签到活动上最新一行的连签天数；无记录返回 0。
//
// 用结构体扫描而不是 Row().Scan：后者在无记录时返回 sql.ErrNoRows，而这里希望
// 「从未签到」是正常的 0 值，不作为错误上抛。
func (s *Service) latestCheckinStreak(ctx context.Context, campaignID, userID int64) (int, error) {
	var row struct {
		StreakDays int `gorm:"column:streak_days"`
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT streak_days FROM user_campaign_checkins
		WHERE campaign_id = ? AND user_id = ?
		ORDER BY checkin_date DESC LIMIT 1`,
		campaignID, userID).Scan(&row).Error
	if err != nil {
		return 0, err
	}
	return row.StreakDays, nil
}

// ClaimNode 按 node_key 领取指定活动的一个档位。
//
// 两阶段流程与旧 ClaimTier 一致：先在同一事务里「占档位 + 占预算」，再单独发奖；
// 发奖失败停在 grant_pending，由 RepairPendingGrants 重放，方向只会少发、不会超发。
func (s *Service) ClaimNode(ctx context.Context, userID int64, campaignCode, nodeKey string) (*ClaimResult, error) {
	if userID <= 0 {
		return nil, errors.New("请先登录")
	}
	if s == nil || s.db == nil {
		return nil, errors.New("活动服务未装配")
	}
	camp, err := s.ResolveCampaign(ctx, campaignCode)
	if err != nil {
		return nil, err
	}
	m, ok := s.registry.Resolve(camp.CampaignType)
	if !ok {
		return nil, fmt.Errorf("未知的活动类型: %s", camp.CampaignType)
	}
	now := time.Now()
	cycleKey, err := CycleKeyForCampaign(camp, now, s.loc)
	if err != nil {
		return nil, err
	}
	if !camp.ActiveInWindow(now) {
		return nil, ErrCampaignInactive
	}
	env := s.MechanicEnv()

	// 先查该档位本周期是否已有领取行。
	var row struct {
		ID             int64  `gorm:"column:id"`
		Status         string `gorm:"column:status"`
		RewardSnapshot []byte `gorm:"column:reward_snapshot"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT id, status, reward_snapshot FROM user_campaign_claims
		WHERE campaign_id = ? AND user_id = ? AND tier_key = ? AND cycle_key = ?`,
		camp.ID, userID, nodeKey, cycleKey).Scan(&row).Error; err != nil {
		return nil, err
	}

	var node ClaimNode
	node.Key = nodeKey
	if row.ID == 0 {
		// 尚无领取行：用 Evaluate（仅达标节点）解析目标档位，找不到即未达标。
		nodes, err := m.Evaluate(ctx, env, camp, userID, cycleKey)
		if err != nil {
			return nil, err
		}
		found := false
		for _, n := range nodes {
			if n.Key == nodeKey {
				node = n
				found = true
				break
			}
		}
		if !found {
			return nil, ErrTierNotReached
		}
		rewardJSON, err := json.Marshal(node.Reward)
		if err != nil {
			return nil, err
		}
		// 建立领取行（status=claimable，快照奖励，进度=目标）。
		if err := s.db.WithContext(ctx).Exec(`
			INSERT INTO user_campaign_claims
				(campaign_id, user_id, tier_key, cycle_key, progress_val, target_val, status, reward_snapshot)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?::jsonb)
			ON CONFLICT (campaign_id, user_id, tier_key, cycle_key) DO NOTHING`,
			camp.ID, userID, nodeKey, cycleKey, node.Target, node.Target,
			ClaimClaimable, string(rewardJSON)).Error; err != nil {
			return nil, err
		}
		// 重新读取行 id（并发下可能是别的请求刚插入的那一行）。
		if err := s.db.WithContext(ctx).Raw(`
			SELECT id, status, reward_snapshot FROM user_campaign_claims
			WHERE campaign_id = ? AND user_id = ? AND tier_key = ? AND cycle_key = ?`,
			camp.ID, userID, nodeKey, cycleKey).Scan(&row).Error; err != nil {
			return nil, err
		}
	} else {
		// 已有领取行：优先用快照奖励；老记录（无快照）退回全量档位反查。
		if len(row.RewardSnapshot) > 0 {
			_ = json.Unmarshal(row.RewardSnapshot, &node.Reward)
		}
		if node.Reward.Type == "" {
			if all, aerr := s.allNodes(ctx, m, camp, env, userID, cycleKey); aerr == nil {
				for _, n := range all {
					if n.Key == nodeKey {
						node = n
						break
					}
				}
			}
		}
	}

	rewardJSON, err := json.Marshal(node.Reward)
	if err != nil {
		return nil, err
	}

	// 第一步：单事务里「占档位 + 占预算」，两者同生同死。
	var outcome budgetOutcome
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`
			UPDATE user_campaign_claims
			SET status = ?, claimed_at = now(), progress_val = ?, target_val = ?,
			    reward_snapshot = ?::jsonb
			WHERE id = ? AND status IN (?, ?)`,
			ClaimGrantPending, node.Target, node.Target, string(rewardJSON),
			row.ID, ClaimInProgress, ClaimClaimable)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			// 状态已被并发请求抢走或已领取。
			return ErrAlreadyClaimed
		}
		// 仅赠币奖励占用预算；其它奖励类型跳过预算（不消耗活动额度）。
		if node.Reward.Type == rewardTypeBonusCoins && node.Reward.Coins > 0 {
			bo, berr := s.consumeBudgetTx(ctx, tx, camp.ID, node.Reward.Coins)
			if berr != nil {
				return berr
			}
			outcome = bo
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// 熔断翻转随事务提交后才告警（只触发一次）。
	if outcome.CircuitTriggered {
		s.notifyCircuitBroken(ctx, camp.ID)
	}

	// 第二步：发奖（独立路径，幂等）。失败停在 grant_pending。
	claim := &Claim{
		ID: row.ID, CampaignID: camp.ID, UserID: userID,
		TierKey: nodeKey, CycleKey: cycleKey,
	}
	grantRef, gerr := s.rewards.Grant(ctx, env, claim, node.Reward)
	if gerr != nil {
		if s.log != nil {
			s.log.Error("活动奖励发放失败，等待重放",
				"campaign_id", camp.ID, "user_id", userID, "node", nodeKey, "err", gerr)
		}
		return nil, fmt.Errorf("奖励发放失败，已记录待重试: %w", gerr)
	}

	// 第三步：标记已领取。bonus 写 ledger_op_key，其它写 grant_ref。
	if node.Reward.Type == rewardTypeBonusCoins {
		if err := s.db.WithContext(ctx).Exec(`
			UPDATE user_campaign_claims SET status = ?, ledger_op_key = ?
			WHERE id = ? AND status = ?`,
			ClaimClaimed, grantRef, row.ID, ClaimGrantPending).Error; err != nil && s.log != nil {
			s.log.Warn("标记领奖完成失败（奖励已发放）", "campaign_id", camp.ID, "user_id", userID, "err", err)
		}
	} else {
		if err := s.db.WithContext(ctx).Exec(`
			UPDATE user_campaign_claims SET status = ?, grant_ref = ?
			WHERE id = ? AND status = ?`,
			ClaimClaimed, grantRef, row.ID, ClaimGrantPending).Error; err != nil && s.log != nil {
			s.log.Warn("标记领奖完成失败（奖励已发放）", "campaign_id", camp.ID, "user_id", userID, "err", err)
		}
	}

	coins := int64(0)
	if node.Reward.Type == rewardTypeBonusCoins {
		coins = node.Reward.Coins
	}
	if s.events != nil {
		s.events.Publish(ctx, TopicCampaignTierClaimed, TierClaimedEvent{
			CampaignID: camp.ID, UserID: userID, TierKey: nodeKey,
			CycleKey: cycleKey, Coins: coins,
		})
	}

	return &ClaimResult{
		CampaignID: camp.ID, CampaignCode: camp.Code, TierKey: nodeKey,
		CycleKey: cycleKey, Coins: coins,
	}, nil
}

// allNodes 返回机制配置的全部节点：优先 NodeSource，否则退回 Evaluate。
func (s *Service) allNodes(ctx context.Context, m Mechanic, camp *Campaign, env *Env, userID int64, cycleKey string) ([]ClaimNode, error) {
	if ns, ok := m.(NodeSource); ok {
		return ns.Nodes(camp)
	}
	return m.Evaluate(ctx, env, camp, userID, cycleKey)
}

// ErrNotCheckinCampaign 表示目标活动不是签到类型，无法提供签到能力。
var ErrNotCheckinCampaign = errors.New("该活动不是签到活动")

// checkinMechanic 是签到机制对引擎暴露的执行接口。
type checkinMechanic interface {
	Checkin(ctx context.Context, env *Env, c *Campaign, userID int64) (*CheckinResult, error)
}

// checkinStateMechanic 是签到机制对引擎暴露的日历状态接口。
type checkinStateMechanic interface {
	State(ctx context.Context, env *Env, c *Campaign, userID int64) (*CheckinState, error)
}

// Checkin 执行一次签到（仅签到机制支持）。
func (s *Service) Checkin(ctx context.Context, userID int64, code string) (*CheckinResult, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("活动服务未装配")
	}
	camp, err := s.ResolveCampaign(ctx, code)
	if err != nil {
		return nil, err
	}
	m, ok := s.registry.Resolve(camp.CampaignType)
	if !ok {
		return nil, fmt.Errorf("未知的活动类型: %s", camp.CampaignType)
	}
	ci, ok := m.(checkinMechanic)
	if !ok {
		return nil, ErrNotCheckinCampaign
	}
	env := s.MechanicEnv()
	result, err := ci.Checkin(ctx, env, camp, userID)
	if err != nil {
		return nil, err
	}

	// 签到记录已落库：解析当前周期，对达到条件的节点（daily、streak_N）自动领取。
	// 自动发奖的失败不影响签到本身（签到记录已落库），只记日志；ErrAlreadyClaimed
	// 视为正常（同日重复签到 / 并发已领），直接忽略。ClaimNode 不会再回调 Checkin，
	// 因此不存在递归。
	cycleKey, err := CycleKeyForCampaign(camp, time.Now(), s.loc)
	if err != nil {
		if s.log != nil {
			s.log.Warn("签到后解析活动周期失败，跳过自动发奖",
				"campaign_id", camp.ID, "user_id", userID, "err", err)
		}
		return result, nil
	}
	nodes, err := m.Evaluate(ctx, env, camp, userID, cycleKey)
	if err != nil {
		if s.log != nil {
			s.log.Warn("签到后求值可领取节点失败，跳过自动发奖",
				"campaign_id", camp.ID, "user_id", userID, "err", err)
		}
		return result, nil
	}
	for _, node := range nodes {
		if _, cerr := s.ClaimNode(ctx, userID, code, node.Key); cerr != nil {
			if errors.Is(cerr, ErrAlreadyClaimed) {
				continue
			}
			if s.log != nil {
				s.log.Warn("签到自动发奖失败",
					"campaign_id", camp.ID, "user_id", userID, "node", node.Key, "err", cerr)
			}
		}
	}
	return result, nil
}

// CampaignCheckinState 返回签到日历与节点状态（仅签到机制支持）。
func (s *Service) CampaignCheckinState(ctx context.Context, userID int64, code string) (*CheckinState, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("活动服务未装配")
	}
	camp, err := s.ResolveCampaign(ctx, code)
	if err != nil {
		return nil, err
	}
	m, ok := s.registry.Resolve(camp.CampaignType)
	if !ok {
		return nil, fmt.Errorf("未知的活动类型: %s", camp.CampaignType)
	}
	st, ok := m.(checkinStateMechanic)
	if !ok {
		return nil, ErrNotCheckinCampaign
	}
	return st.State(ctx, s.MechanicEnv(), camp, userID)
}
