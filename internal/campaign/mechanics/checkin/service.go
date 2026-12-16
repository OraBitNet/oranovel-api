package checkin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
)

// Checkin 记录用户当天的签到，返回签到日期与连签天数。
//
// 以 (campaign_id, user_id, checkin_date) 唯一保证同日只记一次：首次插入后
// 若前一天有记录则连签 +1，否则从 1 重新开始；同日重复调用直接返回已签到
// 状态与现有连签天数，不重复写记录。
func (m *Mechanic) Checkin(ctx context.Context, env *campaign.Env, c *campaign.Campaign, userID int64) (*campaign.CheckinResult, error) {
	if c == nil {
		return nil, fmt.Errorf("签到活动为空")
	}
	if userID <= 0 {
		return nil, fmt.Errorf("签到用户无效")
	}
	if _, err := ParseConfig(c.RuleConfig); err != nil {
		return nil, err
	}
	if env == nil || env.DB == nil {
		return nil, fmt.Errorf("签到缺少数据库连接")
	}

	loc, now := envClock(env)
	local := now.In(loc)
	checkinDate := local.Format("2006-01-02")
	prevDate := local.AddDate(0, 0, -1).Format("2006-01-02")

	result := &campaign.CheckinResult{Date: checkinDate}
	err := env.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`
			INSERT INTO user_campaign_checkins (campaign_id, user_id, checkin_date, streak_days)
			VALUES (?, ?, ?::date, 1)
			ON CONFLICT (campaign_id, user_id, checkin_date) DO NOTHING`,
			c.ID, userID, checkinDate)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			// 同日已签到：读取现有连签天数，幂等返回。
			streak, err := streakOnDate(ctx, tx, c.ID, userID, checkinDate)
			if err != nil {
				return err
			}
			result.StreakDays = streak
			result.Replayed = true
			return nil
		}

		// 新插入：前一天有记录则连签 +1，否则从 1 重新开始（断签重置）。
		streak := 1
		prevStreak, err := streakOnDate(ctx, tx, c.ID, userID, prevDate)
		switch {
		case err == nil:
			streak = prevStreak + 1
		case errors.Is(err, sql.ErrNoRows):
			streak = 1
		default:
			return err
		}
		if err := tx.Exec(`
			UPDATE user_campaign_checkins SET streak_days = ?
			WHERE campaign_id = ? AND user_id = ? AND checkin_date = ?::date`,
			streak, c.ID, userID, checkinDate).Error; err != nil {
			return err
		}
		result.StreakDays = streak
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// State 返回签到日历与节点状态：当月签到日期、当前连签与可领取节点。
func (m *Mechanic) State(ctx context.Context, env *campaign.Env, c *campaign.Campaign, userID int64) (*campaign.CheckinState, error) {
	if c == nil {
		return nil, fmt.Errorf("签到活动为空")
	}
	if userID <= 0 {
		return nil, fmt.Errorf("签到用户无效")
	}
	if _, err := ParseConfig(c.RuleConfig); err != nil {
		return nil, err
	}
	if env == nil || env.DB == nil {
		return nil, fmt.Errorf("签到缺少数据库连接")
	}

	loc, now := envClock(env)
	local := now.In(loc)
	monthStart := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, loc)
	nextMonth := monthStart.AddDate(0, 1, 0)

	var rows []struct {
		CheckinDate time.Time `gorm:"column:checkin_date"`
	}
	if err := env.DB.WithContext(ctx).Raw(`
		SELECT checkin_date FROM user_campaign_checkins
		WHERE campaign_id = ? AND user_id = ?
		  AND checkin_date >= ?::date AND checkin_date < ?::date
		ORDER BY checkin_date ASC`,
		c.ID, userID, monthStart.Format("2006-01-02"), nextMonth.Format("2006-01-02"),
	).Scan(&rows).Error; err != nil {
		return nil, err
	}
	days := make([]string, 0, len(rows))
	for _, r := range rows {
		days = append(days, r.CheckinDate.Format("2006-01-02"))
	}

	streak, err := latestStreak(ctx, env.DB, c.ID, userID)
	if err != nil {
		return nil, err
	}

	nodes, err := m.Evaluate(ctx, env, c, userID, local.Format("20060102"))
	if err != nil {
		return nil, err
	}

	return &campaign.CheckinState{
		Month:      local.Format("2006-01"),
		Days:       days,
		StreakDays: streak,
		Nodes:      nodes,
	}, nil
}

// envClock 解析站点时区与当前时刻（env.Loc/env.Now 为空时回落到本地/当前）。
func envClock(env *campaign.Env) (*time.Location, time.Time) {
	loc := env.Loc
	if loc == nil {
		loc = time.Local
	}
	nowFunc := env.Now
	if nowFunc == nil {
		nowFunc = time.Now
	}
	return loc, nowFunc()
}

// streakOnDate 读取某用户某天的连签天数；无记录返回 sql.ErrNoRows。
func streakOnDate(ctx context.Context, db *gorm.DB, campaignID, userID int64, date string) (int, error) {
	var streak int
	err := db.WithContext(ctx).Raw(`
		SELECT streak_days FROM user_campaign_checkins
		WHERE campaign_id = ? AND user_id = ? AND checkin_date = ?::date`,
		campaignID, userID, date).Row().Scan(&streak)
	if err != nil {
		return 0, err
	}
	return streak, nil
}

// latestStreak 读取用户最新一行的连签天数；无记录返回 0。
func latestStreak(ctx context.Context, db *gorm.DB, campaignID, userID int64) (int, error) {
	var streak int
	err := db.WithContext(ctx).Raw(`
		SELECT streak_days FROM user_campaign_checkins
		WHERE campaign_id = ? AND user_id = ?
		ORDER BY checkin_date DESC LIMIT 1`,
		campaignID, userID).Row().Scan(&streak)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return streak, nil
}
