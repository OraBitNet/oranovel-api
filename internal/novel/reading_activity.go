package novel

import (
	"context"
	"time"
)

// ReadActivityDay 是个人中心热力图的一天。
//
// Seconds 是数据库原始时长；Minutes 在视图层计算，任何有阅读的日期都
// 至少显示 1 分钟，避免只读了十几秒的日期看起来像没读书。
type ReadActivityDay struct {
	Date    string `json:"date"`
	Seconds int64  `json:"-"`
	Minutes int    `json:"count"`
}

// UserReadingStats 是个人中心阅读统计。
//
// json tag 必须与前端 ReadingActivity.stats（oranovel-web src/lib/api/site.ts）
// 的字段一一对应：Go 默认用字段名做 key，缺 tag 会序列化成 TotalChapters 这种
// PascalCase，前端拿到 undefined，进而把 NaN 传进 UI（AnimatedCounter 的
// value !== previous 在 NaN 上恒真，渲染期 setState 不收敛，React 报 #301）。
type UserReadingStats struct {
	TotalChapters int64 `gorm:"column:total_chapters"  json:"total_chapters"`
	TotalBooks    int64 `gorm:"column:total_books"     json:"total_books"`
	TotalSeconds  int64 `gorm:"column:total_seconds"   json:"total_seconds"`
	Last30Seconds int64 `gorm:"column:last30_seconds"  json:"last30_seconds"`
	ActiveDays    int64 `gorm:"column:active_days"     json:"active_days"`
	CurrentStreak int   `                                json:"current_streak"`
}

// UserReadDaily 返回 [from,to] 内有阅读记录的日期。
//
// from/to 都是站点时区语义；SQL 只按 DATE 比较，不包含时刻。
func (s *Service) UserReadDaily(ctx context.Context, userID int64, from, to time.Time) ([]ReadActivityDay, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return nil, nil
	}
	var rows []ReadActivityDay
	err := s.db.WithContext(ctx).Raw(`
		SELECT day::date::text AS date,
		       COALESCE(SUM(seconds), 0) AS seconds
		FROM novel_read_user_daily
		WHERE user_id = ? AND day >= ?::date AND day <= ?::date
		GROUP BY day
		ORDER BY day ASC`,
		userID, from.Format("2006-01-02"), to.Format("2006-01-02")).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].Minutes = activityMinutes(rows[i].Seconds)
	}
	return rows, nil
}

// UserReadingStats 返回个人中心统计卡需要的汇总值。
//
// 连续天数的规则：今天有阅读从今天算；今天还没有阅读时，从昨天向前算，
// 避免“今天刚开始没读”把昨天以前的连续记录清零。
func (s *Service) UserReadingStats(ctx context.Context, userID int64, now time.Time) (UserReadingStats, error) {
	var out UserReadingStats
	if s == nil || s.db == nil || userID <= 0 {
		return out, nil
	}
	today := now.Format("2006-01-02")
	monthAgo := now.AddDate(0, 0, -29).Format("2006-01-02")

	err := s.db.WithContext(ctx).Raw(`
		SELECT
		  COUNT(*) AS total_chapters,
		  COUNT(DISTINCT book_id) AS total_books,
		  COALESCE(SUM(read_seconds), 0) AS total_seconds
		FROM novel_chapter_reads
		WHERE user_id = ?`,
		userID).Row().Scan(&out.TotalChapters, &out.TotalBooks, &out.TotalSeconds)
	if err != nil {
		return out, err
	}

	err = s.db.WithContext(ctx).Raw(`
		SELECT
		  COUNT(DISTINCT day),
		  COALESCE(SUM(CASE WHEN day >= ?::date THEN seconds ELSE 0 END), 0)
		FROM novel_read_user_daily
		WHERE user_id = ?`,
		monthAgo, userID).Row().Scan(&out.ActiveDays, &out.Last30Seconds)
	if err != nil {
		return out, err
	}

	var dates []string
	if err := s.db.WithContext(ctx).Raw(`
		SELECT DISTINCT day::date::text AS day
		FROM novel_read_user_daily
		WHERE user_id = ?
		ORDER BY day DESC`,
		userID).Scan(&dates).Error; err != nil {
		return out, err
	}
	active := make(map[string]struct{}, len(dates))
	for _, date := range dates {
		active[date] = struct{}{}
	}

	cursor := now
	if _, ok := active[today]; !ok {
		cursor = now.AddDate(0, 0, -1)
	}
	for {
		key := cursor.Format("2006-01-02")
		if _, ok := active[key]; !ok {
			break
		}
		out.CurrentStreak++
		cursor = cursor.AddDate(0, 0, -1)
	}
	return out, nil
}

// activityMinutes 把秒转成展示分钟；有活动的日子至少为 1。
func activityMinutes(seconds int64) int {
	if seconds <= 0 {
		return 0
	}
	minutes := int((seconds + 59) / 60)
	if minutes < 1 {
		return 1
	}
	return minutes
}
