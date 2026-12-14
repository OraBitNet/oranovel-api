package campaign

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// 预算熔断守卫。
//
// 铁律 4：`used_budget_amount` 的累加与状态翻转必须在 SQL 层用条件更新完成，
// 严禁「先查后改」。下面的语句是唯一的写入口，任何发奖路径都必须先经过它。

// ErrCircuitBroken 表示本次奖励无法从活动预算中支出。
//
// 两种来源：
//   - 活动已经处于 circuit_broken（之前某次发放把预算用完了）；
//   - 本次奖励放不进剩余额度（如剩 5 币却要发 10 币）。
//
// 调用方一律中止发奖。
var ErrCircuitBroken = errors.New("活动预算不足或已熔断")

// ErrCampaignInactive 表示活动不是 active（草稿/暂停/已结束）。
var ErrCampaignInactive = errors.New("活动当前不可发放")

// ErrCampaignNotFound 表示活动不存在。
var ErrCampaignNotFound = errors.New("活动不存在")

// budgetOutcome 描述一次额度占用的结果。
type budgetOutcome struct {
	// CircuitTriggered 表示本次占用恰好把 used 推到或超过上限，
	// 同一语句把活动置为 circuit_broken（后续需要告警）。
	CircuitTriggered bool
	// Used / Max 是占用后的快照（后台展示与日志用）。
	Used int64
	Max  int64
}

// consumeBudgetTx 在同一个 PG 事务里完成「占用额度 + 必要时熔断」。
//
//	UPDATE campaigns SET used_budget_amount = used_budget_amount + @reward,
//	  status = CASE WHEN used_budget_amount + @reward >= max_budget_amount
//	                THEN 'circuit_broken' ELSE status END
//	WHERE id = @id AND status = 'active'
//	  AND (max_budget_amount = 0 OR used_budget_amount + @reward <= max_budget_amount)
//
// max_budget_amount = 0 表示不限预算，但仍要求活动处于 active。
// reward <= 0 是调用方 bug，直接拒绝（无额度的发放不该占用事务）。
func (s *Service) consumeBudgetTx(ctx context.Context, tx *gorm.DB, campaignID, reward int64) (budgetOutcome, error) {
	var out budgetOutcome
	if campaignID <= 0 {
		return out, ErrCampaignNotFound
	}
	if reward <= 0 {
		return out, fmt.Errorf("campaign: 奖励额度必须为正，实际 %d", reward)
	}

	var row struct {
		Status string `gorm:"column:status"`
		Used   int64  `gorm:"column:used_budget_amount"`
		Max    int64  `gorm:"column:max_budget_amount"`
	}
	res := tx.WithContext(ctx).Raw(`
		UPDATE campaigns
		SET used_budget_amount = used_budget_amount + ?,
		    status = CASE WHEN max_budget_amount > 0
		                   AND used_budget_amount + ? >= max_budget_amount
		                  THEN 'circuit_broken' ELSE status END
		WHERE id = ? AND status = 'active'
		  AND (max_budget_amount = 0 OR used_budget_amount + ? <= max_budget_amount)
		RETURNING status, used_budget_amount, max_budget_amount`,
		reward, reward, campaignID, reward).Scan(&row)
	if res.Error != nil {
		return out, res.Error
	}
	if row.Status == "" {
		// 没更新到行：区分「额度不足/已熔断」与「活动不是 active」。
		// 这次回查只发生在失败路径，不影响热路径性能。
		var cur struct {
			Status string `gorm:"column:status"`
			Used   int64  `gorm:"column:used_budget_amount"`
			Max    int64  `gorm:"column:max_budget_amount"`
		}
		if err := tx.WithContext(ctx).Raw(`
			SELECT status, used_budget_amount, max_budget_amount
			FROM campaigns WHERE id = ?`, campaignID).Scan(&cur).Error; err != nil {
			return out, err
		}
		switch {
		case cur.Status == "":
			return out, ErrCampaignNotFound
		case cur.Status == StatusCircuitBroken:
			return out, ErrCircuitBroken
		case cur.Status != StatusActive:
			return out, ErrCampaignInactive
		default:
			// active 但放不进剩余额度（max>0 且 used+reward > max）。
			// 注意：这不改变活动状态 —— 剩余额度还能发更小的奖励。
			return out, ErrCircuitBroken
		}
	}

	out.Used = row.Used
	out.Max = row.Max
	out.CircuitTriggered = row.Status == StatusCircuitBroken
	return out, nil
}

// notifyCircuitBroken 在活动因本次发放而熔断时发出告警。
//
// 只在「本次事务刚刚把状态翻转」时调用，避免每次超预算尝试都刷告警。
func (s *Service) notifyCircuitBroken(ctx context.Context, campaignID int64) {
	if s.events == nil {
		return
	}
	var c Campaign
	if err := s.db.WithContext(ctx).Where("id = ?", campaignID).Take(&c).Error; err != nil {
		s.log.Warn("读取熔断活动快照失败", "campaign_id", campaignID, "err", err)
		return
	}
	s.log.Error("活动预算熔断，已自动暂停发放",
		"campaign_id", c.ID, "code", c.Code,
		"used", c.UsedBudgetAmount, "max", c.MaxBudgetAmount)
	s.events.Publish(ctx, TopicCampaignCircuitBroken, CircuitBrokenEvent{
		CampaignID: c.ID, Code: c.Code, Title: c.Title,
		UsedMinor: c.UsedBudgetAmount, MaxMinor: c.MaxBudgetAmount,
		At: time.Now().UTC(),
	})
}

// CircuitBrokenEvent 是熔断告警的事件载荷。
type CircuitBrokenEvent struct {
	CampaignID int64     `json:"campaign_id"`
	Code       string    `json:"code"`
	Title      string    `json:"title"`
	UsedMinor  int64     `json:"used_minor"`
	MaxMinor   int64     `json:"max_minor"`
	At         time.Time `json:"at"`
}

// TierClaimedEvent 是用户成功领取某档奖励的事件载荷。
type TierClaimedEvent struct {
	CampaignID int64  `json:"campaign_id"`
	UserID     int64  `json:"user_id"`
	TierKey    string `json:"tier_key"`
	CycleKey   string `json:"cycle_key"`
	Coins      int64  `json:"coins"`
}

// budgetSnapshot 返回活动已用与上限（后台展示用）。
func (s *Service) budgetSnapshot(ctx context.Context, campaignID int64) (used, max int64, err error) {
	var row struct {
		Used int64 `gorm:"column:used_budget_amount"`
		Max  int64 `gorm:"column:max_budget_amount"`
	}
	err = s.db.WithContext(ctx).Raw(
		`SELECT used_budget_amount, max_budget_amount FROM campaigns WHERE id = ?`,
		campaignID).Scan(&row).Error
	return row.Used, row.Max, err
}
