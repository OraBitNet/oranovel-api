package campaign

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// 主题征文大赛与连续日更全勤奖。
//
// 每天凌晨扫描参赛作品「昨日新增过审字数」，满 4000 字则 streak_days + 1；
// 连续达到 rule_config.full_streak_days（默认 30）天时自动发奖：
//   - streak_reward.type = "bonus"    发限时赠币（走与宝箱相同的预算熔断 + 账本）；
//   - streak_reward.type = "exposure" 发赛马池曝光流量券（不占现金预算）。

// ContestScanResult 是一次征文扫描的统计。
type ContestScanResult struct {
	Campaigns int `json:"campaigns"`
	Entries   int `json:"entries"`
	Streaked  int `json:"streaked"`
	Reset     int `json:"reset"`
	Rewarded  int `json:"rewarded"`
	Skipped   int `json:"skipped"`
}

// yesterdayWindow 返回站点时区「昨日」的 [start, end)。
func (s *Service) yesterdayWindow(now time.Time) (time.Time, time.Time, string) {
	loc := s.Loc()
	t := now.In(loc).AddDate(0, 0, -1)
	start := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
	return start, start.AddDate(0, 0, 1), start.Format("20060102")
}

// ScanContestStreaks 扫描全部激活中的征文活动，更新连续日更天数并按需发奖。
//
// 幂等：同一本书在同一天重复扫描只会写同样的 last_update_date 与 streak_days；
// 发奖通过 user_campaign_claims 的 (campaign, user, tier, cycle) 唯一约束去重，
// 周期键用「连续达到目标那天的日期」，因此同一个 30 天冲刺只会发一次。
func (s *Service) ScanContestStreaks(ctx context.Context) (ContestScanResult, error) {
	var out ContestScanResult
	if s == nil || s.db == nil {
		return out, nil
	}
	var camps []Campaign
	if err := s.db.WithContext(ctx).
		Where("campaign_type = ? AND status = ?", TypeWritingContest, StatusActive).
		Find(&camps).Error; err != nil {
		return out, err
	}
	now := time.Now().UTC()
	start, end, dayKey := s.yesterdayWindow(now)

	for _, camp := range camps {
		out.Campaigns++
		rules, err := camp.rules()
		if err != nil {
			s.log.Error("征文活动规则非法，已跳过", "campaign_id", camp.ID, "err", err)
			continue
		}
		var entries []ContestEntry
		if err := s.db.WithContext(ctx).
			Where("campaign_id = ?", camp.ID).Find(&entries).Error; err != nil {
			return out, err
		}
		for _, e := range entries {
			out.Entries++
			words, err := s.wordsPublishedBetween(ctx, e.BookID, start, end)
			if err != nil {
				s.log.Warn("统计昨日过审字数失败", "book_id", e.BookID, "err", err)
				continue
			}
			// CAS：只在自己读到的那一版 streak_days 上更新，避免两个 worker
			// 同时把同一天算成两天。
			nextStreak := 0
			if words >= int64(rules.MinWordsPerDay) {
				nextStreak = e.StreakDays + 1
			}
			res := s.db.WithContext(ctx).Exec(`
				UPDATE novel_contest_entries
				SET valid_words_added = ?, streak_days = ?, last_update_date = ?
				WHERE id = ? AND streak_days = ? AND last_update_date <> ?`,
				words, nextStreak, dayKey, e.ID, e.StreakDays, dayKey)
			if res.Error != nil {
				return out, res.Error
			}
			if res.RowsAffected == 0 {
				continue // 已扫描过这一天
			}
			if nextStreak > 0 {
				out.Streaked++
			} else {
				out.Reset++
			}

			if nextStreak >= rules.FullStreakDays {
				ok, rerr := s.rewardStreak(ctx, camp, rules, e, dayKey)
				if rerr != nil {
					s.log.Warn("发放全勤奖失败", "campaign_id", camp.ID, "book_id", e.BookID, "err", rerr)
					continue
				}
				if ok {
					out.Rewarded++
				} else {
					out.Skipped++
				}
			}
		}
	}
	return out, nil
}

// wordsPublishedBetween 统计某本书在窗口内发布且过审的字数。
func (s *Service) wordsPublishedBetween(ctx context.Context, bookID int64, start, end time.Time) (int64, error) {
	var words int64
	err := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(SUM(word_count), 0) FROM novel_chapters
		WHERE book_id = ? AND status = 'published' AND audit_status = 'approved'
		  AND published_at >= ? AND published_at < ?`, bookID, start, end).Scan(&words).Error
	return words, err
}

// rewardStreak 发放一次全勤奖。返回 false 表示没有真正发（重复/不在池中）。
func (s *Service) rewardStreak(ctx context.Context, camp Campaign, rules RuleConfig,
	e ContestEntry, dayKey string) (bool, error) {
	reward := rules.StreakReward
	if reward.Type == "" {
		// 没配奖励：只记 streak，不发东西（运营可以后补活动规则）。
		return false, nil
	}
	// 周期键 = 冲刺达成日；同一本书的同一个 30 天冲刺只发一次。
	cycle := dayKey
	tierKey := fmt.Sprintf("streak_%d", rules.FullStreakDays)

	switch reward.Type {
	case "bonus":
		if reward.Coins <= 0 {
			return false, errors.New("全勤奖赠币数必须为正")
		}
		// 先建 claim 行（幂等），再占预算、发币。
		inserted, err := s.ensureStreakClaim(ctx, camp.ID, e.AuthorID, tierKey, cycle,
			reward.Coins, int64(reward.ExpireDays))
		if err != nil || !inserted {
			return false, err
		}
		outcome, err := s.consumeBudgetStandalone(ctx, camp.ID, reward.Coins)
		if err != nil {
			// 额度不足：把 claim 回滚到 in_progress，下次活动补额后可再发。
			s.db.WithContext(ctx).Exec(
				`DELETE FROM user_campaign_claims WHERE campaign_id = ? AND user_id = ?
				   AND tier_key = ? AND cycle_key = ? AND status = ?`,
				camp.ID, e.AuthorID, tierKey, cycle, ClaimGrantPending)
			return false, err
		}
		if outcome.CircuitTriggered {
			s.notifyCircuitBroken(ctx, camp.ID)
		}
		tier := Tier{Key: tierKey, Coins: reward.Coins, ExpireDays: reward.ExpireDays}
		res, err := s.grantBonus(ctx, e.AuthorID, camp.ID, tier, cycle)
		if err != nil {
			s.log.Error("全勤奖发币失败，等待重放",
				"campaign_id", camp.ID, "author_id", e.AuthorID, "err", err)
			return false, err
		}
		if err := s.db.WithContext(ctx).Exec(`
			UPDATE user_campaign_claims SET status = ?, ledger_op_key = ?
			WHERE campaign_id = ? AND user_id = ? AND tier_key = ? AND cycle_key = ?`,
			ClaimClaimed, res.SourceOpKey, camp.ID, e.AuthorID, tierKey, cycle).Error; err != nil {
			s.log.Warn("标记全勤奖发放失败（币已发放）", "err", err)
		}
		return true, nil

	case "exposure":
		quota := reward.Quota
		if quota <= 0 {
			return false, errors.New("全勤奖曝光配额必须为正")
		}
		inserted, err := s.ensureStreakClaim(ctx, camp.ID, e.AuthorID, tierKey, cycle, 0, 0)
		if err != nil || !inserted {
			return false, err
		}
		if s.quota == nil {
			s.db.WithContext(ctx).Exec(
				`DELETE FROM user_campaign_claims WHERE campaign_id = ? AND user_id = ?
				   AND tier_key = ? AND cycle_key = ? AND status = ?`,
				camp.ID, e.AuthorID, tierKey, cycle, ClaimGrantPending)
			return false, nil
		}
		granted, err := s.quota.GrantQuotaBoost(ctx, "novel", e.BookID, quota)
		if err != nil {
			s.db.WithContext(ctx).Exec(
				`DELETE FROM user_campaign_claims WHERE campaign_id = ? AND user_id = ?
				   AND tier_key = ? AND cycle_key = ? AND status = ?`,
				camp.ID, e.AuthorID, tierKey, cycle, ClaimGrantPending)
			return false, err
		}
		if !granted {
			// 作品还没进流量池：不发奖，删掉占位行让下次扫描重试。
			s.db.WithContext(ctx).Exec(
				`DELETE FROM user_campaign_claims WHERE campaign_id = ? AND user_id = ?
				   AND tier_key = ? AND cycle_key = ? AND status = ?`,
				camp.ID, e.AuthorID, tierKey, cycle, ClaimGrantPending)
			return false, nil
		}
		s.db.WithContext(ctx).Exec(`
			UPDATE user_campaign_claims SET status = ? WHERE id = (
				SELECT id FROM user_campaign_claims
				WHERE campaign_id = ? AND user_id = ? AND tier_key = ? AND cycle_key = ?)`,
			ClaimClaimed, camp.ID, e.AuthorID, tierKey, cycle)
		return true, nil
	}
	return false, fmt.Errorf("未知的全勤奖类型: %s", reward.Type)
}

// ensureStreakClaim 幂等地建立 grant_pending 占位行；返回是否新建。
func (s *Service) ensureStreakClaim(ctx context.Context, campaignID, userID int64,
	tierKey, cycle string, coins, expireDays int64) (bool, error) {
	res := s.db.WithContext(ctx).Exec(`
		INSERT INTO user_campaign_claims
			(campaign_id, user_id, tier_key, cycle_key, progress_val, target_val,
			 status, reward_snapshot)
		VALUES (?, ?, ?, ?, 1, 1, ?, ?::jsonb)
		ON CONFLICT (campaign_id, user_id, tier_key, cycle_key) DO NOTHING`,
		campaignID, userID, tierKey, cycle, ClaimGrantPending,
		fmt.Sprintf(`{"kind":"streak","coins":%d,"expire_days":%d}`, coins, expireDays))
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// consumeBudgetStandalone 在独立事务里占用预算（征文发奖不在用户请求路径上）。
func (s *Service) consumeBudgetStandalone(ctx context.Context, campaignID, reward int64) (budgetOutcome, error) {
	var out budgetOutcome
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		o, err := s.consumeBudgetTx(ctx, tx, campaignID, reward)
		out = o
		return err
	})
	return out, err
}

// EnrollContestBook 让一本书报名参加征文（后台/作者创作台调用）。
func (s *Service) EnrollContestBook(ctx context.Context, campaignID, bookID, authorID int64, track string) error {
	if campaignID <= 0 || bookID <= 0 || authorID <= 0 {
		return errors.New("活动/作品/作者无效")
	}
	if track == "" {
		track = "main"
	}
	// 校验活动存在且是征文类型。
	var c Campaign
	if err := s.db.WithContext(ctx).Where("id = ?", campaignID).Take(&c).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrCampaignNotFound
		}
		return err
	}
	if c.CampaignType != TypeWritingContest {
		return errors.New("该活动不是征文大赛")
	}
	return s.db.WithContext(ctx).Exec(`
		INSERT INTO novel_contest_entries (campaign_id, book_id, author_id, contest_track)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (campaign_id, book_id) DO NOTHING`,
		campaignID, bookID, authorID, track).Error
}

// ListContestEntries 返回某活动的参赛作品（后台列表）。
func (s *Service) ListContestEntries(ctx context.Context, campaignID int64) ([]ContestEntry, error) {
	var rows []ContestEntry
	if err := s.db.WithContext(ctx).
		Where("campaign_id = ?", campaignID).
		Order("streak_days DESC, valid_words_added DESC, id ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}
