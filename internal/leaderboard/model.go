// Package leaderboard 实现 Redis ZSET 实时 + 离线混合的多维排行榜。
//
// 六大榜单：bestseller（真金畅销）、readthrough（大热追读）、rising（新书飙升）、
// rating（硬核口碑）、creator（作家创作）、fan（粉丝应援）；每个榜单覆盖
// novel / comic / drama 三个品类与 daily / weekly / monthly / total 四个周期。
//
// 读写模型（与 internal/novel/fans.go 同语义）：
//   - 热路径只写 Redis ZSET（ZINCRBY 本身原子），绝不回写 PostgreSQL；
//   - rising / rating / creator 由 Asynq 周期重算，写临时键后 RENAME 原子替换，
//     重建窗口内旧榜始终可读；
//   - PostgreSQL 是权威来源，Redis 为空或不可用时 TopN 回落到 SQL。
//
// 模块边界（铁律 5）：本包不 import 任何 internal/module/*。
package leaderboard

import "time"

// Board 是榜单类型。
type Board string

const (
	BoardBestseller  Board = "bestseller"
	BoardReadthrough Board = "readthrough"
	BoardRising      Board = "rising"
	BoardRating      Board = "rating"
	BoardCreator     Board = "creator"
	BoardFan         Board = "fan"
)

// Boards 是全部榜单（展示顺序即前台 Tab 顺序）。
var Boards = []Board{
	BoardBestseller, BoardReadthrough, BoardRising,
	BoardRating, BoardCreator, BoardFan,
}

// BoardLabel 返回榜单中文名。
func BoardLabel(b Board) string {
	switch b {
	case BoardBestseller:
		return "真金畅销榜"
	case BoardReadthrough:
		return "大热追读榜"
	case BoardRising:
		return "新书飙升榜"
	case BoardRating:
		return "硬核口碑榜"
	case BoardCreator:
		return "作家创作榜"
	case BoardFan:
		return "粉丝应援榜"
	}
	return string(b)
}

// BoardHint 返回榜单页脚的一句话口径说明。
func BoardHint(b Board) string {
	switch b {
	case BoardBestseller:
		return "仅统计真金充值币消费，赠币不计入"
	case BoardReadthrough:
		return "统计周期内最新章的独立追读人数"
	case BoardRising:
		return "仅限上架 30 天内的新作，按书架增长加速度排序"
	case BoardRating:
		return "按全订加权贝叶斯评分（10 分制）排序"
	case BoardCreator:
		return "按周期内过审更新字数与稿费热度排序"
	case BoardFan:
		return "按周期内真金 + 赠币消费贡献排序"
	}
	return ""
}

// ValidBoard 判断榜单类型是否合法。
func ValidBoard(b Board) bool {
	for _, x := range Boards {
		if x == b {
			return true
		}
	}
	return false
}

// Media 是内容品类。
//
// 漫画与短剧产品线已下线（CLAUDE.md 产品范围），因此只保留小说；
// 常量保留是因为 Redis 键名与既有数据按 media 分节，删除会改变键形状。
type Media string

const (
	MediaNovel Media = "novel"
	// MediaAll 只用于全站粉丝应援榜。
	MediaAll Media = "all"
)

// Medias 是可切换的内容品类。
var Medias = []Media{MediaNovel}

// MediaLabel 返回品类中文名。
func MediaLabel(m Media) string {
	switch m {
	case MediaNovel:
		return "小说"
	case MediaAll:
		return "全站"
	}
	return string(m)
}

// ValidMedia 判断品类是否合法。
func ValidMedia(m Media) bool {
	return m == MediaNovel || m == MediaAll
}

// Period 是榜单周期。
type Period string

const (
	PeriodDaily   Period = "daily"
	PeriodWeekly  Period = "weekly"
	PeriodMonthly Period = "monthly"
	PeriodTotal   Period = "total"
)

// Periods 是全部周期（展示顺序即前台 Tab 顺序）。
var Periods = []Period{PeriodDaily, PeriodWeekly, PeriodMonthly, PeriodTotal}

// PeriodLabel 返回周期中文名。
func PeriodLabel(p Period) string {
	switch p {
	case PeriodDaily:
		return "日榜"
	case PeriodWeekly:
		return "周榜"
	case PeriodMonthly:
		return "月榜"
	case PeriodTotal:
		return "总榜"
	}
	return string(p)
}

// ValidPeriod 判断周期是否合法。
func ValidPeriod(p Period) bool {
	for _, x := range Periods {
		if x == p {
			return true
		}
	}
	return false
}

// 榜单键的存活时间。周期边界靠 bucket 变化自然归零，TTL 只是回收旧数据。
//
// "total" 也必须设 TTL：读者集合如果不回收会随用户数线性膨胀；
// 400 天是产品可接受的「总榜」语义上限（远长于任何活动周期）。
const (
	TTLDaily   = 72 * time.Hour
	TTLWeekly  = 10 * 24 * time.Hour
	TTLMonthly = 40 * 24 * time.Hour
	TTLTotal   = 400 * 24 * time.Hour
)

// TTLFor 返回周期的键存活时间。
func TTLFor(p Period) time.Duration {
	switch p {
	case PeriodDaily:
		return TTLDaily
	case PeriodWeekly:
		return TTLWeekly
	case PeriodMonthly:
		return TTLMonthly
	}
	return TTLTotal
}

// DefaultLimit 是前台默认展示条数。
const DefaultLimit = 50

// maxLimit 是单次查询上限，防止客户端拉全表。
const maxLimit = 100

// Entry 是榜单的一行。
type Entry struct {
	Rank      int    `json:"rank"`
	MemberID  int64  `json:"member_id"`
	Name      string `json:"name"`
	Title     string `json:"title"`
	CoverURL  string `json:"cover_url,omitempty"`
	Href      string `json:"href"`
	Score     int64  `json:"score"`
	ScoreText string `json:"score_text"`
	IsMe      bool   `json:"is_me,omitempty"`
}

// Query 是一次榜单查询。
type Query struct {
	Board Board
	Media Media
	// Period 为空时按 CalendarPeriod 推导（total → 对应周期）。
	Period Period
	Limit  int
	// ViewerID 用于标注 IsMe；0 表示未登录。
	ViewerID int64
	// SeriesID 仅对 fan 的单书应援榜生效；0 表示全站榜。
	SeriesID int64
}

// Normalize 归一化查询参数（非法值回落默认，limit 夹到 [1,100]）。
func (q Query) Normalize() Query {
	if !ValidBoard(q.Board) {
		q.Board = BoardBestseller
	}
	if !ValidMedia(q.Media) {
		q.Media = MediaNovel
	}
	// 粉丝应援是全站榜，品类只用于单书榜。
	if q.Board == BoardFan && q.SeriesID <= 0 {
		q.Media = MediaAll
	} else if q.Media == MediaAll {
		q.Media = MediaNovel
	}
	if !ValidPeriod(q.Period) {
		q.Period = PeriodDaily
	}
	if q.Limit <= 0 {
		q.Limit = DefaultLimit
	}
	if q.Limit > maxLimit {
		q.Limit = maxLimit
	}
	if q.SeriesID < 0 {
		q.SeriesID = 0
	}
	return q
}
