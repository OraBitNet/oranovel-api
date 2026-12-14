// Package level 实现用户经验、等级与勋章。
//
// 定位：等级是核心层能力（全站通用），论坛是第一个接入方。经验与积分分离：
//   - 经验（exp）只决定等级，不参与交易；
//   - 积分（points）走账本，可消费，属于 V1 已有的 points 资产。
//
// 幂等：user_exp_events.ref_key 唯一；同一业务重复触发只发一次。
// 积分入账的幂等键由 ref_key 派生（level-award:<ref_key>），与经验流水一一对应。
//
// 指标提供者：勋章统计口径（主题数/回复数等）由业务模块通过 RegisterMetric 注册，
// 核心不反向 import 任何模块，保持模块边界（计划书 §1.2）。
package level

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/notify"
)

// 默认等级参数，与旧版一致：阈值 (N-1)*500*N，每日上限 100。
const (
	DefaultMaxLevel      = 10
	DefaultDailyExpCap   = 100
	DefaultDailyPointCap = 100
	BadgeCheckInterval   = 10 * time.Minute
)

// Settings 等级设置（由装配层从 settings 表读出后注入）。
type Settings struct {
	Enabled        bool
	MaxLevel       int
	DailyExpCap    int64 // 0 表示不限
	DailyPointsCap int64 // 0 表示不限
	// AutoUpgrade 为假时经验照常累加，但不再自动改变等级：等级只能由后台调整。
	AutoUpgrade bool
	// Thresholds 是各等级的最低累计经验，索引 0 对应 1 级（通常为 0）。
	Thresholds []int64
}

// DefaultSettings 返回内置默认设置。
func DefaultSettings() Settings {
	max := DefaultMaxLevel
	return Settings{
		Enabled:        true,
		MaxLevel:       max,
		DailyExpCap:    DefaultDailyExpCap,
		DailyPointsCap: DefaultDailyPointCap,
		AutoUpgrade:    true,
		Thresholds:     DefaultThresholds(max),
	}
}

// 勋章指标的完整白名单。核心指标取自论坛与小说两个业务域，新增指标必须
// 同时加在这里，否则后台保存勋章定义会返回「指标无效」。
var knownMetrics = map[string]bool{
	// 人工
	"manual": true,
	// 论坛
	"topics": true, "replies": true, "likes_received": true,
	"adopted": true, "favorites_received": true,
	// 小说
	"books_published": true, "words_written": true, "chapters_read": true,
	"reading_streak_days": true, "coins_spent": true,
}

// DefaultThresholds 生成旧版等级阈值：(N-1)*500*N。
func DefaultThresholds(maxLevel int) []int64 {
	if maxLevel < 1 {
		maxLevel = 1
	}
	out := make([]int64, maxLevel)
	for i := 0; i < maxLevel; i++ {
		n := int64(i + 1)
		out[i] = (n - 1) * 500 * n
	}
	return out
}

// ParseThresholds 解析设置里 `2:500\n3:1500` 形式的阈值文本。
//
// 格式非法或覆盖不足时回落到默认阈值；保证返回长度等于 maxLevel 且单调不减。
func ParseThresholds(raw string, maxLevel int) []int64 {
	def := DefaultThresholds(maxLevel)
	if strings.TrimSpace(raw) == "" {
		return def
	}
	byLevel := map[int]int64{1: 0}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		lvl, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
		val, err2 := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if err1 != nil || err2 != nil || lvl < 1 || lvl > maxLevel || val < 0 {
			continue
		}
		byLevel[lvl] = val
	}
	out := make([]int64, maxLevel)
	var last int64
	for i := 0; i < maxLevel; i++ {
		lvl := i + 1
		v, ok := byLevel[lvl]
		if !ok {
			v = def[i]
		}
		if v < last {
			v = last
		}
		out[i] = v
		last = v
	}
	return out
}

// LevelForExp 按阈值计算等级（1 起）。
func LevelForExp(exp int64, thresholds []int64) int {
	if len(thresholds) == 0 {
		return 1
	}
	lvl := 1
	for i, th := range thresholds {
		if exp >= th {
			lvl = i + 1
		} else {
			break
		}
	}
	return lvl
}

// AwardInput 一次奖励。RefKey 是幂等主键，必须全局唯一（例如 forum-topic-reward:<id>）。
type AwardInput struct {
	UserID  int64
	Reason  string
	RefType string
	RefID   int64
	RefKey  string
	Exp     int64
	Points  int64
}

// AwardResult 奖励结果。
type AwardResult struct {
	Awarded     bool // false 表示命中幂等或参数为 0
	Exp         int64
	Points      int64
	LevelBefore int
	LevelAfter  int
	LeveledUp   bool
	TotalExp    int64
}

// Badge 勋章定义。
type Badge struct {
	ID          int64     `gorm:"column:id;primaryKey" json:"id"`
	Key         string    `gorm:"column:key" json:"key"`
	Name        string    `gorm:"column:name" json:"name"`
	Description string    `gorm:"column:description" json:"description"`
	Icon        string    `gorm:"column:icon" json:"icon"`
	Metric      string    `gorm:"column:metric" json:"metric"`
	Threshold   int       `gorm:"column:threshold" json:"threshold"`
	Sort        int       `gorm:"column:sort" json:"sort"`
	Enabled     bool      `gorm:"column:enabled" json:"enabled"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (Badge) TableName() string { return "badges" }

// UserBadge 用户已获得的勋章（含勋章定义）。
type UserBadge struct {
	UserID    int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	BadgeID   int64     `gorm:"column:badge_id;primaryKey" json:"badge_id"`
	Source    string    `gorm:"column:source" json:"source"`
	AwardedBy int64     `gorm:"column:awarded_by" json:"awarded_by"`
	AwardedAt time.Time `gorm:"column:awarded_at" json:"awarded_at"`
	Badge     Badge     `gorm:"-" json:"badge"`
}

// TableName 固定表名。
func (UserBadge) TableName() string { return "user_badges" }

// Progress 等级进度。
type Progress struct {
	Level      int   `json:"level"`
	Exp        int64 `json:"exp"`
	CurrentMin int64 `json:"current_min"`
	NextMin    int64 `json:"next_min"` // 0 表示已满级
	MaxLevel   int   `json:"max_level"`
}

// MetricFunc 统计用户在某指标上的累计值。
type MetricFunc func(ctx context.Context, userID int64) (int64, error)

// Service 等级与勋章服务。
type Service struct {
	db         *gorm.DB
	led        *ledger.Service
	notify     *notify.Service
	log        Logger
	loc        *time.Location
	settingsFn func(ctx context.Context) Settings

	mu      sync.RWMutex
	metrics map[string]MetricFunc
}

// Logger 是 slog.Logger 的最小接口，便于测试注入。
type Logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

// Options 构造参数。
type Options struct {
	DB         *gorm.DB
	Ledger     *ledger.Service
	Notify     *notify.Service
	Log        Logger
	Loc        *time.Location
	SettingsFn func(ctx context.Context) Settings
}

// NewService 构造等级服务。
func NewService(o Options) *Service {
	loc := o.Loc
	if loc == nil {
		loc = time.UTC
	}
	fn := o.SettingsFn
	if fn == nil {
		fn = func(context.Context) Settings { return DefaultSettings() }
	}
	return &Service{
		db: o.DB, led: o.Ledger, notify: o.Notify, log: o.Log, loc: loc,
		settingsFn: fn, metrics: map[string]MetricFunc{},
	}
}

// RegisterMetric 注册勋章指标提供者（模块装配时调用）。
func (s *Service) RegisterMetric(name string, fn MetricFunc) {
	if s == nil || name == "" || fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metrics[name] = fn
}

// Level 返回用户等级；未初始化返回 1（普通用户）。
func (s *Service) Level(ctx context.Context, userID int64) int {
	if s == nil || s.db == nil || userID <= 0 {
		return 1
	}
	var lvl int
	_ = s.db.WithContext(ctx).Raw(
		"SELECT level FROM user_levels WHERE user_id = ?", userID).Scan(&lvl).Error
	if lvl < 1 {
		return 1
	}
	return lvl
}

// Exp 返回用户累计经验。
func (s *Service) Exp(ctx context.Context, userID int64) int64 {
	if s == nil || s.db == nil || userID <= 0 {
		return 0
	}
	var exp int64
	_ = s.db.WithContext(ctx).Raw(
		"SELECT exp FROM user_levels WHERE user_id = ?", userID).Scan(&exp).Error
	return exp
}

// Progress 返回等级进度。
func (s *Service) Progress(ctx context.Context, userID int64) (*Progress, error) {
	st := s.settingsFn(ctx)
	p := &Progress{Level: 1, MaxLevel: st.MaxLevel}
	if s == nil || s.db == nil || userID <= 0 {
		return p, nil
	}
	row := struct {
		Exp   int64
		Level int
	}{}
	if err := s.db.WithContext(ctx).Raw(
		"SELECT exp, level FROM user_levels WHERE user_id = ?", userID).Scan(&row).Error; err != nil {
		return nil, err
	}
	p.Exp = row.Exp
	p.Level = row.Level
	if p.Level < 1 {
		p.Level = 1
	}
	th := st.Thresholds
	if p.Level-1 >= 0 && p.Level-1 < len(th) {
		p.CurrentMin = th[p.Level-1]
	}
	if p.Level < len(th) {
		p.NextMin = th[p.Level]
	}
	return p, nil
}

// Award 发放经验与积分。
//
// 顺序：先按当日上限截断 → 写账本积分（幂等）→ 写经验流水（唯一键幂等）→ 更新等级。
// 任一步重复提交都返回已存在的结果，不会重复发放。
func (s *Service) Award(ctx context.Context, in AwardInput) (*AwardResult, error) {
	res := &AwardResult{LevelBefore: 1, LevelAfter: 1}
	if s == nil || s.db == nil {
		return res, errors.New("level: 数据库不可用")
	}
	if in.UserID <= 0 || in.RefKey == "" || (in.Exp == 0 && in.Points == 0) {
		return res, nil
	}
	st := s.settingsFn(ctx)
	if !st.Enabled {
		return res, nil
	}
	if in.Reason == "" {
		in.Reason = "reward"
	}

	// 每日上限：按站点时区统计当天已发放值。
	expCap, pointsCap := s.remainingCaps(ctx, in.UserID, st)
	if in.Exp > expCap {
		in.Exp = expCap
	}
	if in.Points > pointsCap {
		in.Points = pointsCap
	}
	if in.Exp <= 0 && in.Points <= 0 {
		return res, nil
	}

	// 积分先入账：账本按 operation key 幂等，失败时经验流水也不会写。
	if in.Points > 0 && s.led != nil {
		if _, err := s.led.Post(ctx, &ledger.Command{
			OperationKey: "level-award:" + in.RefKey,
			Reason:       sanitizeReason(in.Reason),
			Entries: []ledger.Entry{{
				UserID: in.UserID, Asset: string(money.AssetPoints), DeltaMinor: in.Points,
				EntryType: "credit", Remark: "等级奖励",
			}},
			RefType:     in.RefType,
			RefKey:      in.RefKey,
			ActorUserID: in.UserID,
			Metadata:    map[string]any{"exp": in.Exp, "points": in.Points},
		}, ledger.Options{}); err != nil {
			return nil, err
		}
	}

	now := time.Now().UTC()
	var leveledUp, already bool
	var levelBefore, levelAfter int
	var total int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		created := tx.Exec(`
			INSERT INTO user_exp_events
				(user_id, delta_exp, delta_points, reason, ref_type, ref_id, ref_key, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (ref_key) DO NOTHING`,
			in.UserID, in.Exp, in.Points, in.Reason, in.RefType, in.RefID, in.RefKey, now)
		if created.Error != nil {
			return created.Error
		}
		if created.RowsAffected == 0 {
			// 幂等重放：该奖励已发放过，读取现有状态返回。
			already = true
			var lvl int
			_ = tx.Raw("SELECT exp, level FROM user_levels WHERE user_id = ?", in.UserID).
				Row().Scan(&total, &lvl)
			if lvl < 1 {
				lvl = 1
			}
			levelBefore, levelAfter = lvl, lvl
			return nil
		}

		// 行锁 + 累加：并发奖励不会丢更新。用户尚无 user_levels 行时按 0 经验 / 1 级处理。
		var row struct {
			Exp   int64
			Level int
		}
		err := tx.Raw("SELECT exp, level FROM user_levels WHERE user_id = ? FOR UPDATE", in.UserID).
			Row().Scan(&row.Exp, &row.Level)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if row.Level < 1 {
			row.Level = 1
		}
		levelBefore = row.Level
		total = row.Exp + in.Exp
		levelAfter = LevelForExp(total, st.Thresholds)
		if levelAfter > st.MaxLevel {
			levelAfter = st.MaxLevel
		}
		if levelAfter < levelBefore {
			levelAfter = levelBefore
		}
		// 关闭自动升级时等级只由后台改写：经验继续累加，等级保持不变。
		if !st.AutoUpgrade {
			levelAfter = levelBefore
		}
		leveledUp = levelAfter > levelBefore

		return tx.Exec(`
			INSERT INTO user_levels (user_id, exp, level, updated_at)
			VALUES (?, ?, ?, now())
			ON CONFLICT (user_id) DO UPDATE
			SET exp = EXCLUDED.exp, level = EXCLUDED.level, updated_at = now()`,
			in.UserID, total, levelAfter).Error
	})
	if err != nil {
		return nil, err
	}

	res.Awarded = !already
	res.Exp = in.Exp
	res.Points = in.Points
	res.LevelBefore = levelBefore
	res.LevelAfter = levelAfter
	res.LeveledUp = leveledUp
	res.TotalExp = total

	if leveledUp && s.notify != nil {
		_ = s.notify.Send(ctx, notify.SendInput{
			UserID: in.UserID, Type: notify.TypeLevelUp,
			Title: "等级提升", Body: fmt.Sprintf("恭喜你升到 Lv.%d", levelAfter),
			TargetURL: "/me",
		})
	}
	return res, nil
}

// remainingCaps 计算当日剩余可发放的经验与积分上限。
func (s *Service) remainingCaps(ctx context.Context, userID int64, st Settings) (int64, int64) {
	expCap, pointsCap := int64(1<<62), int64(1<<62)
	if st.DailyExpCap > 0 || st.DailyPointsCap > 0 {
		start := startOfDay(time.Now().In(s.loc))
		var row struct {
			Exp    int64
			Points int64
		}
		_ = s.db.WithContext(ctx).Raw(`
			SELECT COALESCE(SUM(delta_exp),0) AS exp, COALESCE(SUM(delta_points),0) AS points
			FROM user_exp_events WHERE user_id = ? AND created_at >= ?`, userID, start).Scan(&row).Error
		if st.DailyExpCap > 0 {
			expCap = st.DailyExpCap - row.Exp
			if expCap < 0 {
				expCap = 0
			}
		}
		if st.DailyPointsCap > 0 {
			pointsCap = st.DailyPointsCap - row.Points
			if pointsCap < 0 {
				pointsCap = 0
			}
		}
	}
	return expCap, pointsCap
}

// CheckBadges 按指标授予勋章。返回本次新授予的勋章。
//
// 节流：同一用户 10 分钟内最多检查一次（user_levels.badge_checked_at）。
func (s *Service) CheckBadges(ctx context.Context, userID int64) ([]Badge, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return nil, nil
	}
	if !s.settingsFn(ctx).Enabled {
		return nil, nil
	}
	var last *time.Time
	_ = s.db.WithContext(ctx).Raw(
		"SELECT badge_checked_at FROM user_levels WHERE user_id = ?", userID).Scan(&last).Error
	now := time.Now().UTC()
	if last != nil && now.Sub(*last) < BadgeCheckInterval {
		return nil, nil
	}
	_ = s.db.WithContext(ctx).Exec(`
		INSERT INTO user_levels (user_id, exp, level, badge_checked_at, updated_at)
		VALUES (?, 0, 1, ?, now())
		ON CONFLICT (user_id) DO UPDATE SET badge_checked_at = EXCLUDED.badge_checked_at`,
		userID, now)

	var defs []Badge
	if err := s.db.WithContext(ctx).Where("enabled = true AND metric <> 'manual'").
		Order("sort ASC, id ASC").Find(&defs).Error; err != nil {
		return nil, err
	}
	if len(defs) == 0 {
		return nil, nil
	}
	var owned []int64
	_ = s.db.WithContext(ctx).Model(&UserBadge{}).Where("user_id = ?", userID).Pluck("badge_id", &owned).Error
	ownedSet := map[int64]bool{}
	for _, id := range owned {
		ownedSet[id] = true
	}

	var granted []Badge
	for _, def := range defs {
		if ownedSet[def.ID] || def.Threshold <= 0 {
			continue
		}
		fn := s.metric(def.Metric)
		if fn == nil {
			continue
		}
		val, err := fn(ctx, userID)
		if err != nil || val < int64(def.Threshold) {
			continue
		}
		res := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).
			Create(&UserBadge{UserID: userID, BadgeID: def.ID, Source: "auto", AwardedAt: now})
		if res.Error != nil || res.RowsAffected == 0 {
			continue
		}
		granted = append(granted, def)
		if s.notify != nil {
			_ = s.notify.Send(ctx, notify.SendInput{
				UserID: userID, Type: notify.TypeModeration,
				Title: "获得新勋章", Body: "你获得了「" + def.Name + "」勋章",
				TargetURL: "/me",
			})
		}
	}
	return granted, nil
}

// metric 返回指标提供者。
func (s *Service) metric(name string) MetricFunc {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.metrics[name]
}

// BadgesOf 返回用户已获得的勋章（按勋章排序）。
func (s *Service) BadgesOf(ctx context.Context, userID int64) ([]Badge, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return nil, nil
	}
	var out []Badge
	err := s.db.WithContext(ctx).Raw(`
		SELECT b.* FROM user_badges ub JOIN badges b ON b.id = ub.badge_id
		WHERE ub.user_id = ? ORDER BY b.sort ASC, b.id ASC`, userID).Scan(&out).Error
	return out, err
}

// GrantBadge 手动授勋（后台）。
func (s *Service) GrantBadge(ctx context.Context, userID, badgeID, operatorID int64) error {
	if s == nil || s.db == nil || userID <= 0 || badgeID <= 0 {
		return errors.New("level: 参数无效")
	}
	var n int64
	if err := s.db.WithContext(ctx).Model(&Badge{}).Where("id = ?", badgeID).Count(&n).Error; err != nil {
		return err
	}
	if n == 0 {
		return errors.New("level: 勋章不存在")
	}
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).
		Create(&UserBadge{UserID: userID, BadgeID: badgeID, Source: "manual",
			AwardedBy: operatorID, AwardedAt: time.Now().UTC()}).Error
}

// RevokeBadge 撤销勋章。
func (s *Service) RevokeBadge(ctx context.Context, userID, badgeID int64) error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.WithContext(ctx).Where("user_id = ? AND badge_id = ?", userID, badgeID).
		Delete(&UserBadge{}).Error
}

// ListBadges 返回全部勋章定义（后台）。
func (s *Service) ListBadges(ctx context.Context) ([]Badge, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	var out []Badge
	err := s.db.WithContext(ctx).Order("sort ASC, id ASC").Find(&out).Error
	return out, err
}

// SaveBadge 新建或更新勋章（后台）。
func (s *Service) SaveBadge(ctx context.Context, in Badge) (*Badge, error) {
	in.Key = strings.TrimSpace(in.Key)
	in.Name = strings.TrimSpace(in.Name)
	if in.Key == "" || in.Name == "" {
		return nil, errors.New("level: 勋章 key 与名称不能为空")
	}
	switch in.Metric {
	case "", "manual":
	default:
		if !knownMetrics[in.Metric] {
			return nil, errors.New("level: 指标无效")
		}
	}
	if in.Metric == "" {
		in.Metric = "manual"
	}
	if in.ID > 0 {
		err := s.db.WithContext(ctx).Model(&Badge{}).Where("id = ?", in.ID).
			Updates(map[string]any{
				"key": in.Key, "name": in.Name, "description": in.Description,
				"icon": in.Icon, "metric": in.Metric, "threshold": in.Threshold,
				"sort": in.Sort, "enabled": in.Enabled,
			}).Error
		if err != nil {
			return nil, err
		}
		var out Badge
		if err := s.db.WithContext(ctx).Take(&out, in.ID).Error; err != nil {
			return nil, err
		}
		return &out, nil
	}
	in.CreatedAt = time.Now().UTC()
	if err := s.db.WithContext(ctx).Create(&in).Error; err != nil {
		return nil, err
	}
	return &in, nil
}

// DeleteBadge 删除勋章定义。
func (s *Service) DeleteBadge(ctx context.Context, id int64) error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.WithContext(ctx).Delete(&Badge{}, id).Error
}

// ReorderBadges 按给定 id 顺序重写 sort（0 起），用于后台拖拽排序。
func (s *Service) ReorderBadges(ctx context.Context, ids []int64) error {
	if s == nil || s.db == nil {
		return errors.New("level: 等级服务不可用")
	}
	if len(ids) == 0 {
		return errors.New("level: 排序列表为空")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for index, id := range ids {
			if err := tx.Model(&Badge{}).Where("id = ?", id).Update("sort", index).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func startOfDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// sanitizeReason 保证账本 reason 满足 ^[a-z0-9_]{1,64}$。
func sanitizeReason(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	var b strings.Builder
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "reward"
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}
