// Package seed 写入演示数据，供新装站点快速看到完整前台效果。
//
// 幂等策略：所有演示数据都带固定 slug/name 并据此判重，
// 重复执行不会产生重复分类、文章或套餐；已存在的内容不会被覆盖。
package seed

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"gorm.io/gorm"
)

// Options 是演示数据参数。
type Options struct {
	// Force 在生产环境也必须显式传入。
	Force bool
	Log   *slog.Logger
}

// Summary 是写入结果。
type Summary struct {
	Plans       int `json:"plans"`
	Notices     int `json:"notices"`
	SubPlans    int `json:"subscription_plans"`
	ForumPlates int `json:"forum_plates"`
	ForumTopics int `json:"forum_topics"`
}

// Demo 写入全部演示数据。env=production 且未 Force 时直接拒绝。
func Demo(ctx context.Context, db *gorm.DB, env string, opts Options) (*Summary, error) {
	if db == nil {
		return nil, errors.New("数据库未连接")
	}
	if env == "production" && !opts.Force {
		return nil, errors.New("生产环境默认禁止写入演示数据；确认后加 --force")
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	sum := &Summary{}
	plans, err := seedPlans(ctx, db)
	if err != nil {
		return nil, err
	}
	sum.Plans = plans
	notices, err := seedNotices(ctx, db)
	if err != nil {
		return nil, err
	}
	sum.Notices = notices
	fo, err := seedForum(ctx, db)
	if err != nil {
		return nil, err
	}
	sum.ForumPlates, sum.ForumTopics = fo.Plates, fo.Topics

	log.Info("演示数据写入完成", "plans", sum.Plans, "notices", sum.Notices)
	return sum, nil
}

// seedPlans 写入两级会员套餐（不存在才写）。
func seedPlans(ctx context.Context, db *gorm.DB) (int, error) {
	plans := []struct {
		Level      int
		Name       string
		PriceMinor int64
		OrigMinor  int64
		Days       int
		Tag        string
		Equity     string
	}{
		{1, "VIP 一级会员", 9900, 12900, 30, "推荐", "<p>会员资源 8 折、每日下载次数提升。</p>"},
		{2, "VIP 二级会员", 19900, 25900, 365, "超值", "<p>会员资源 7 折、专属客服与全部资源访问。</p>"},
	}
	written := 0
	for i, p := range plans {
		var n int64
		if err := db.WithContext(ctx).Raw(
			"SELECT COUNT(*) FROM membership_plans WHERE level = ?", p.Level).Scan(&n).Error; err != nil {
			return written, err
		}
		if n > 0 {
			continue
		}
		err := db.WithContext(ctx).Exec(`
			INSERT INTO membership_plans
				(level, name, price_minor, original_price_minor, duration_days, permanent,
				 tag, tag_class, equity_html, sort, status, created_at)
			VALUES (?, ?, ?, ?, ?, false, ?, ?, ?, ?, 'active', now())`,
			p.Level, p.Name, p.PriceMinor, p.OrigMinor, p.Days,
			p.Tag, map[int]string{1: "primary", 2: "success"}[p.Level], p.Equity, i*10).Error
		if err != nil {
			return written, err
		}
		written++
	}
	return written, nil
}

// seedNotices 写入两条站内公告（user_id=0 表示全站）。
func seedNotices(ctx context.Context, db *gorm.DB) (int, error) {
	items := []struct{ title, body string }{
		{"欢迎使用 OraBit", "演示数据已写入。可删除本通知后再创建你自己的内容。"},
		{"模拟支付已可用", "开发环境下可用「模拟支付」走通下单到下载的完整链路。"},
	}
	written := 0
	for _, it := range items {
		var n int64
		if err := db.WithContext(ctx).Raw(
			"SELECT COUNT(*) FROM notifications WHERE user_id = 0 AND title = ?", it.title).Scan(&n).Error; err != nil {
			return written, err
		}
		if n > 0 {
			continue
		}
		if err := db.WithContext(ctx).Exec(
			"INSERT INTO notifications (user_id, type, title, body, created_at) VALUES (0, 'notice', ?, ?, ?)",
			it.title, it.body, time.Now().UTC()).Error; err != nil {
			return written, err
		}
		written++
	}
	return written, nil
}

func firstAdminID(ctx context.Context, db *gorm.DB) int64 {
	var id int64
	_ = db.WithContext(ctx).Raw(`
		SELECT u.id FROM users u JOIN user_roles ur ON ur.user_id = u.id
		JOIN roles r ON r.id = ur.role_id WHERE r.key = 'admin'
		ORDER BY u.id LIMIT 1`).Scan(&id).Error
	return id
}
