package forum

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/level"
	"git.orabit.net/orabit/oranovel-api/internal/moderation"
	"git.orabit.net/orabit/oranovel-api/internal/notify"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/search"
	"git.orabit.net/orabit/oranovel-api/internal/setting"
)

// Service 是论坛模块的业务服务。
type Service struct {
	db     *gorm.DB
	led    *ledger.Service
	orders *payment.Service
	// subscription 判定「用户是否订阅某作者/计划」。由装配层注入；
	// 未注入时订阅可见策略恒不放行。
	subscription func(ctx context.Context, userID, authorID, planID int64) bool
	setting      *setting.Facade
	notify       *notify.Service
	events       *event.Bus
	levels       *level.Service
	moderate     *moderation.Service
	search       *search.Service
	log          *slog.Logger
	loc          *time.Location
}

// Options 构造参数。
type Options struct {
	DB     *gorm.DB
	Ledger *ledger.Service
	Orders *payment.Service
	// Subscription 见 Service.subscription。
	Subscription func(ctx context.Context, userID, authorID, planID int64) bool
	Setting      *setting.Facade
	Notify       *notify.Service
	Events       *event.Bus
	Levels       *level.Service
	Moderate     *moderation.Service
	Search       *search.Service
	Log          *slog.Logger
	Loc          *time.Location
}

// NewService 构造论坛服务。
func NewService(o Options) *Service {
	logger := o.Log
	if logger == nil {
		logger = slog.Default()
	}
	loc := o.Loc
	if loc == nil {
		loc = time.UTC
	}
	return &Service{
		db: o.DB, led: o.Ledger, orders: o.Orders, subscription: o.Subscription, setting: o.Setting,
		notify: o.Notify, events: o.Events, levels: o.Levels, moderate: o.Moderate, search: o.Search,
		log: logger, loc: loc,
	}
}

// Settings 是论坛运行期设置快照。读取失败一律回落到默认值。
type Settings struct {
	Enabled           bool
	PlateName         string
	TopicName         string
	TopicReview       bool
	ReplyReview       bool
	DailyTopicLimit   int
	TitleMin          int
	TitleMax          int
	ContentMax        int
	ScoreEnabled      bool
	FavoriteEnabled   bool
	VoteEnabled       bool
	QuestionEnabled   bool
	ReplyLikeEnabled  bool
	VoteMaxOptions    int
	ReplyPageSize     int
	ReplyMin          int
	ReplyMax          int
	RewardEnabled     bool
	TopicPoints       int64
	TopicExp          int64
	ReplyPoints       int64
	ReplyExp          int64
	EssenceBonus      int64
	AdoptBonus        int64
	TopicPageSize     int
	FollowingRequired bool
}

// DefaultSettings 返回默认设置。
func DefaultSettings() Settings {
	return Settings{
		Enabled: true, PlateName: "版块", TopicName: "主题",
		DailyTopicLimit: 20, TitleMin: 2, TitleMax: 120, ContentMax: 50000,
		ScoreEnabled: true, FavoriteEnabled: true, VoteEnabled: true, QuestionEnabled: true,
		ReplyLikeEnabled: true, VoteMaxOptions: 10, ReplyPageSize: 20, ReplyMin: 2, ReplyMax: 10000,
		RewardEnabled: true, TopicPoints: 5, TopicExp: 10, ReplyPoints: 2, ReplyExp: 3,
		EssenceBonus: 20, AdoptBonus: 10,
		TopicPageSize: 20,
	}
}

// Settings 读取当前设置。
func (s *Service) Settings(ctx context.Context) Settings {
	st := DefaultSettings()
	if s == nil || s.setting == nil {
		return st
	}
	g := func(section, key string, fallback any) any {
		return s.setting.Get(ctx, "forum", section, key, fallback)
	}
	st.Enabled = boolOf(g("publishing", "enabled", true), true)
	st.PlateName = strOf(g("publishing", "plate_name", "版块"), "版块")
	st.TopicName = strOf(g("publishing", "topic_name", "主题"), "主题")
	st.TopicReview = boolOf(g("publishing", "topic_review", false), false)
	st.ReplyReview = boolOf(g("publishing", "reply_review", false), false)
	st.DailyTopicLimit = intOf(g("publishing", "daily_topic_limit", int64(20)), 20)
	st.TitleMin = intOf(g("publishing", "title_min", int64(2)), 2)
	st.TitleMax = intOf(g("publishing", "title_max", int64(120)), 120)
	st.ContentMax = intOf(g("publishing", "content_max", int64(50000)), 50000)
	st.ScoreEnabled = boolOf(g("engagement", "score_enabled", true), true)
	st.FavoriteEnabled = boolOf(g("engagement", "favorite_enabled", true), true)
	st.VoteEnabled = boolOf(g("engagement", "vote_enabled", true), true)
	st.QuestionEnabled = boolOf(g("engagement", "question_enabled", true), true)
	st.ReplyLikeEnabled = boolOf(g("engagement", "reply_like_enabled", true), true)
	st.VoteMaxOptions = intOf(g("engagement", "vote_max_options", int64(10)), 10)
	st.ReplyPageSize = intOf(g("engagement", "reply_page_size", int64(20)), 20)
	st.ReplyMin = intOf(g("engagement", "reply_min", int64(2)), 2)
	st.ReplyMax = intOf(g("engagement", "reply_max", int64(10000)), 10000)
	st.RewardEnabled = boolOf(g("reward", "reward_enabled", true), true)
	st.TopicPoints = int64Of(g("reward", "topic_points", int64(5)), 5)
	st.TopicExp = int64Of(g("reward", "topic_exp", int64(10)), 10)
	st.ReplyPoints = int64Of(g("reward", "reply_points", int64(2)), 2)
	st.ReplyExp = int64Of(g("reward", "reply_exp", int64(3)), 3)
	st.EssenceBonus = int64Of(g("reward", "essence_bonus", int64(20)), 20)
	st.AdoptBonus = int64Of(g("reward", "adopt_bonus", int64(10)), 10)
	st.TopicPageSize = intOf(g("display", "topic_page_size", int64(20)), 20)
	st.FollowingRequired = boolOf(g("display", "following_required_to_post", false), false)
	if st.DailyTopicLimit < 0 {
		st.DailyTopicLimit = 0
	}
	return st
}

// ---------- 通用工具 ----------

const (
	maxSlugLen  = 160
	pageMaxSize = 100
)

// clampPage 规范化分页参数。
func clampPage(page, size, def int) (int, int) {
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = def
	}
	if size > pageMaxSize {
		size = pageMaxSize
	}
	return page, size
}

// normalizeSlug 生成稳定 slug：优先用给定值，其次回落到名称。
func normalizeSlug(given, name string) string {
	given = strings.TrimSpace(strings.ToLower(given))
	if given != "" {
		return truncateRunes(slugify(given), maxSlugLen)
	}
	return truncateRunes(slugify(name), maxSlugLen)
}

func slugify(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	var b strings.Builder
	lastDash := false
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r >= 0x4e00 && r <= 0x9fff:
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_' || r == ' ':
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "forum"
	}
	return out
}

func truncateRunes(v string, max int) string {
	r := []rune(v)
	if max <= 0 || len(r) <= max {
		return v
	}
	return string(r[:max])
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate key") || strings.Contains(msg, "unique constraint")
}

func boolOf(v any, fallback bool) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return fallback
}

func strOf(v any, fallback string) string {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}

func intOf(v any, fallback int) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return fallback
}

func int64Of(v any, fallback int64) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return fallback
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// errNotEnabled 是模块停用时的统一错误。
func errNotEnabled() error {
	return httpx.New(503, "forum_unavailable", "社区论坛模块未启用", nil)
}

var errNilDB = errors.New("forum: 数据库不可用")
