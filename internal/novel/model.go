// Package novel 是小说业务模块：多维分类树、标签矩阵、找书频道与作品元数据管理。
//
// 模块边界（CLAUDE.md 铁律 5）：本包严禁 import 其他业务模块
// （comic/drama/forum/mall/service/knowledge），跨模块联动只能走
// internal/event 事件总线或 internal/contract 顶层的载荷类型。
package novel

import (
	"time"
)

// ContentCategory 对应 content_categories 表（物化路径分类树）。
//
// 注意：该表没有 updated_at 列（见 00001_baseline.sql），
// 因此结构体刻意不声明 UpdatedAt，否则 GORM 会拼出不存在的列。
type ContentCategory struct {
	ID          int64     `gorm:"column:id;primaryKey" json:"id"`
	ParentID    int64     `gorm:"column:parent_id" json:"parent_id"`
	ContentType string    `gorm:"column:content_type" json:"content_type"`
	Channel     string    `gorm:"column:channel" json:"channel"`
	Name        string    `gorm:"column:name" json:"name"`
	Slug        string    `gorm:"column:slug" json:"slug"`
	Path        string    `gorm:"column:path" json:"path"`
	SortOrder   int       `gorm:"column:sort_order" json:"sort_order"`
	IconURL     string    `gorm:"column:icon_url" json:"icon_url"`
	ItemCount   int       `gorm:"column:item_count" json:"item_count"`
	IsVisible   bool      `gorm:"column:is_visible" json:"is_visible"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
}

func (ContentCategory) TableName() string { return "content_categories" }

// ContentTag 对应 content_tags 表。
type ContentTag struct {
	ID          int64     `gorm:"column:id;primaryKey" json:"id"`
	ContentType string    `gorm:"column:content_type" json:"content_type"`
	Name        string    `gorm:"column:name" json:"name"`
	Slug        string    `gorm:"column:slug" json:"slug"`
	TagGroup    string    `gorm:"column:tag_group" json:"tag_group"`
	UsageCount  int       `gorm:"column:usage_count" json:"usage_count"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
}

func (ContentTag) TableName() string { return "content_tags" }

// ContentTagRelation 对应 content_tag_relations 表（多对多，无自增主键）。
type ContentTagRelation struct {
	ContentType string `gorm:"column:content_type;primaryKey"`
	TargetID    int64  `gorm:"column:target_id;primaryKey"`
	TagID       int64  `gorm:"column:tag_id;primaryKey"`
}

func (ContentTagRelation) TableName() string { return "content_tag_relations" }

// NovelBook 对应 novel_books 表。
//
// 金额/价格字段一律 int64（书币最小整数单位），贝叶斯评分是 NUMERIC(4,2)，
// 读取时用 string 承载，绝不经 float64（CLAUDE.md 铁律 1）。
type NovelBook struct {
	ID               int64      `gorm:"column:id;primaryKey" json:"id"`
	AuthorID         int64      `gorm:"column:author_id" json:"author_id"`
	CategoryID       int64      `gorm:"column:category_id" json:"category_id"`
	Channel          string     `gorm:"column:channel" json:"channel"`
	Title            string     `gorm:"column:title" json:"title"`
	Synopsis         string     `gorm:"column:synopsis" json:"synopsis"`
	CoverURL         string     `gorm:"column:cover_url" json:"cover_url"`
	Status           string     `gorm:"column:status" json:"status"`
	AuditStatus      string     `gorm:"column:audit_status" json:"audit_status"`
	IsVIPContract    bool       `gorm:"column:is_vip_contract" json:"is_vip_contract"`
	PaywallMode      string     `gorm:"column:paywall_mode" json:"paywall_mode"`
	FreeChapterCount int        `gorm:"column:free_chapter_count" json:"free_chapter_count"`
	PricePerThousand int64      `gorm:"column:price_per_thousand" json:"price_per_thousand"`
	VIPDiscountBP    int64      `gorm:"column:vip_discount_bp" json:"vip_discount_bp"`
	BuyoutPriceCoins int64      `gorm:"column:buyout_price_coins" json:"buyout_price_coins"`
	BatchDiscount    []byte     `gorm:"column:batch_discount_json;type:jsonb" json:"batch_discount_json"`
	TotalWords       int64      `gorm:"column:total_words" json:"total_words"`
	TotalChapters    int        `gorm:"column:total_chapters" json:"total_chapters"`
	LatestChapterID  int64      `gorm:"column:latest_chapter_id" json:"latest_chapter_id"`
	LatestChapterNo  int        `gorm:"column:latest_chapter_no" json:"latest_chapter_no"`
	LatestPublishAt  *time.Time `gorm:"column:latest_published_at" json:"latest_published_at"`
	TotalViews       int64      `gorm:"column:total_views" json:"total_views"`
	BookmarkCount    int        `gorm:"column:bookmark_count" json:"bookmark_count"`
	// BayesianRating 是 NUMERIC(4,2)，扫描进 string 避免 float 误差。
	BayesianRating string     `gorm:"column:bayesian_rating" json:"bayesian_rating"`
	RatingCount    int        `gorm:"column:rating_count" json:"rating_count"`
	UrgePoolCoins  int64      `gorm:"column:urge_pool_coins" json:"urge_pool_coins"`
	CreatedAt      time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt      time.Time  `gorm:"column:updated_at" json:"updated_at"`
	DeletedAt      *time.Time `gorm:"column:deleted_at" json:"deleted_at,omitempty"`

	// 生命周期：隐藏 / 下架 / 申请删除（冷却冻结）。见 lifecycle.go。
	Visibility        string     `gorm:"column:visibility" json:"visibility"`
	DeleteRequestedAt *time.Time `gorm:"column:delete_requested_at" json:"delete_requested_at,omitempty"`
	DeleteLockedAt    *time.Time `gorm:"column:delete_locked_at" json:"delete_locked_at,omitempty"`
	DeleteReason      string     `gorm:"column:delete_reason" json:"delete_reason,omitempty"`
	DeleteReviewState string     `gorm:"column:delete_review_state" json:"delete_review_state,omitempty"`
	DeletedBy         int64      `gorm:"column:deleted_by" json:"deleted_by,omitempty"`
}

func (NovelBook) TableName() string { return "novel_books" }

// 频道、状态、排序的取值白名单。集中在一处，HTTP 层与查询构造器共用。
const (
	ChannelMale    = "male"
	ChannelFemale  = "female"
	ChannelPublish = "publish"

	StatusSerializing = "serializing"
	StatusCompleted   = "completed"
	StatusPaused      = "paused"

	AuditApproved = "approved"
	AuditPending  = "pending_audit"
	AuditRejected = "rejected"

	SortHorse  = "horse"  // 综合赛马分
	SortLatest = "latest" // 最新更新
	SortWords  = "words"  // 总字数
	SortRating = "rating" // 贝叶斯评分

	WordRangeUnder30W  = "under_30w"
	WordRange30WTo100W = "30w_100w"
	WordRangeOver100W  = "over_100w"
)

// ValidChannel 判断频道取值是否合法（空串表示不限）。
func ValidChannel(v string) bool {
	switch v {
	case "", ChannelMale, ChannelFemale, ChannelPublish:
		return true
	}
	return false
}

// ValidStatus 判断连载状态取值是否合法（空串表示不限）。
func ValidStatus(v string) bool {
	switch v {
	case "", StatusSerializing, StatusCompleted, StatusPaused:
		return true
	}
	return false
}

// ValidAuditStatus 判断作品审核状态取值是否合法（空串表示不限）。
//
// 与章节共用同一套审计语义：运营只能在这三态之间切换，不允许写入自由文本。
func ValidAuditStatus(v string) bool {
	switch v {
	case "", AuditApproved, AuditPending, AuditRejected:
		return true
	}
	return false
}

// NormalizeSort 把排序参数收敛到白名单，非法值回落综合赛马分。
func NormalizeSort(v string) string {
	switch v {
	case SortLatest, SortWords, SortRating:
		return v
	default:
		return SortHorse
	}
}

// NovelChapter 对应 novel_chapters 表。
//
// 注意 volume_id 是 NOT NULL：章节必须挂在卷下，SaveChapter 会在缺卷时
// 自动建「正文」卷（见 chapter.go）。
type NovelChapter struct {
	ID                 int64  `gorm:"column:id;primaryKey" json:"id"`
	BookID             int64  `gorm:"column:book_id" json:"book_id"`
	VolumeID           int64  `gorm:"column:volume_id" json:"volume_id"`
	ChapterNo          int    `gorm:"column:chapter_no" json:"chapter_no"`
	Title              string `gorm:"column:title" json:"title"`
	WordCount          int    `gorm:"column:word_count" json:"word_count"`
	AccessType         string `gorm:"column:access_type" json:"access_type"`
	PriceCoins         int64  `gorm:"column:price_coins" json:"price_coins"`
	IsAccessOverride   bool   `gorm:"column:is_access_override" json:"is_access_override"`
	ContentText        string `gorm:"column:content_text" json:"-"`
	ParagraphsJSON     []byte `gorm:"column:paragraphs_json;type:jsonb" json:"-"`
	AuthorNote         string `gorm:"column:author_note" json:"author_note"`
	Status             string `gorm:"column:status" json:"status"`
	AuditStatus        string `gorm:"column:audit_status" json:"audit_status"`
	PendingTitle       string `gorm:"column:pending_title" json:"pending_title,omitempty"`
	PendingContentText string `gorm:"column:pending_content_text" json:"-"`
	AuditRejectReason  string `gorm:"column:audit_reject_reason" json:"audit_reject_reason,omitempty"`
	TTSAudioURL        string `gorm:"column:tts_audio_url" json:"tts_audio_url,omitempty"`
	TTSDurationSecs    int    `gorm:"column:tts_duration_secs" json:"tts_duration_secs,omitempty"`
	TTSStatus          string `gorm:"column:tts_status" json:"tts_status,omitempty"`
	// TTSRequestedAt / TTSError 只给读取侧判定「合成是否卡住」与作者排障，
	// 不进章节 JSON，避免把服务商错误带到公开接口。
	TTSRequestedAt     *time.Time `gorm:"column:tts_requested_at" json:"-"`
	TTSError           string     `gorm:"column:tts_error" json:"-"`
	PublishedAt        *time.Time `gorm:"column:published_at" json:"published_at"`
	ScheduledPublishAt *time.Time `gorm:"column:scheduled_publish_at" json:"scheduled_publish_at"`
	CreatedAt          time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt          time.Time  `gorm:"column:updated_at" json:"updated_at"`
	// CreateKey 是建章请求的幂等键（客户端 Idempotency-Key 落库）。
	// 同一本书内唯一，用来把「重复提交」收敛到同一章。
	CreateKey string `gorm:"column:create_key" json:"-"`
	// Replayed 只在本进程内有效：为真表示这次 SaveChapter 没有新建章节，
	// 而是命中了同键的既有章节。它不落库、也不进章节 JSON，由处理器单独
	// 放进建章响应里告诉调用方「这一笔是重放」。
	Replayed bool `gorm:"-" json:"-"`
}

func (NovelChapter) TableName() string { return "novel_chapters" }

// Paragraphs 返回解析后的段落数组。
func (c *NovelChapter) Paragraphs() []Paragraph { return UnmarshalParagraphs(c.ParagraphsJSON) }

// NovelVolume 对应 novel_volumes 表。
type NovelVolume struct {
	ID        int64     `gorm:"column:id;primaryKey" json:"id"`
	BookID    int64     `gorm:"column:book_id" json:"book_id"`
	Title     string    `gorm:"column:title" json:"title"`
	SortOrder int       `gorm:"column:sort_order" json:"sort_order"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

func (NovelVolume) TableName() string { return "novel_volumes" }

// NovelBookshelf 对应 novel_bookshelves 表（深度书架 + 自动订阅开关）。
type NovelBookshelf struct {
	ID               int64  `gorm:"column:id;primaryKey" json:"id"`
	UserID           int64  `gorm:"column:user_id" json:"user_id"`
	BookID           int64  `gorm:"column:book_id" json:"book_id"`
	GroupName        string `gorm:"column:group_name" json:"group_name"`
	IsPinned         bool   `gorm:"column:is_pinned" json:"is_pinned"`
	AutoSubscribe    bool   `gorm:"column:auto_subscribe" json:"auto_subscribe"`
	LastChapterID    int64  `gorm:"column:last_chapter_id" json:"last_chapter_id"`
	LastChapterNo    int    `gorm:"column:last_chapter_no" json:"last_chapter_no"`
	LastParaHash     string `gorm:"column:last_para_hash" json:"last_para_hash"`
	HasUnreadUpdate  bool   `gorm:"column:has_unread_update" json:"has_unread_update"`
	TotalReadSeconds int    `gorm:"column:total_read_seconds" json:"total_read_seconds"`
	FanExpPoints     int64  `gorm:"column:fan_exp_points" json:"fan_exp_points"`
	// Bookmarked 区分「主动收藏」与「只是读过一章」：打开章节会自动建行，
	// 只有详情页的「加入书架」才把这一位置真。
	Bookmarked   bool       `gorm:"column:bookmarked" json:"bookmarked"`
	BookmarkedAt *time.Time `gorm:"column:bookmarked_at" json:"bookmarked_at"`
	LastReadAt   time.Time  `gorm:"column:last_read_at" json:"last_read_at"`
	CreatedAt    time.Time  `gorm:"column:created_at" json:"created_at"`
}

func (NovelBookshelf) TableName() string { return "novel_bookshelves" }

// 章节状态取值（与 基线迁移的列注释一致）。审核状态复用上面的 AuditApproved /
// AuditPending / AuditRejected —— 作品与章节共享同一套审计语义。
const (
	ChapterDraft     = "draft"
	ChapterScheduled = "scheduled"
	ChapterPublished = "published"
)

// ValidChapterStatus / ValidAuditStatus 供入参校验使用。
func ValidChapterStatus(v string) bool {
	switch v {
	case ChapterDraft, ChapterScheduled, ChapterPublished:
		return true
	}
	return false
}

func ValidChapterAccess(v string) bool {
	switch v {
	case "free", "vip", "paid":
		return true
	}
	return false
}

// ---------- 阶段 6：段评、催更、书评、阅读记录 ----------

// ParagraphComment 对应 novel_paragraph_comments 表。
//
// ParaHash 为空表示整章章评；非空时锚定到具体段落，作者改文增删段落后
// 由 para_hash 自动重新对齐（见 paragraphs.go 的归一化规则）。
type ParagraphComment struct {
	ID            int64     `gorm:"column:id;primaryKey" json:"id"`
	BookID        int64     `gorm:"column:book_id" json:"book_id"`
	ChapterID     int64     `gorm:"column:chapter_id" json:"chapter_id"`
	ParaHash      string    `gorm:"column:para_hash" json:"para_hash"`
	ParaSnippet   string    `gorm:"column:para_snippet" json:"para_snippet"`
	UserID        int64     `gorm:"column:user_id" json:"user_id"`
	ParentID      int64     `gorm:"column:parent_id" json:"parent_id"`
	Content       string    `gorm:"column:content" json:"content"`
	ImageURL      string    `gorm:"column:image_url" json:"image_url"`
	Visibility    string    `gorm:"column:visibility_mode" json:"visibility_mode"`
	LikeCount     int       `gorm:"column:like_count" json:"like_count"`
	ReplyCount    int       `gorm:"column:reply_count" json:"reply_count"`
	IsAuthorLiked bool      `gorm:"column:is_author_liked" json:"is_author_liked"`
	IsPinned      bool      `gorm:"column:is_pinned" json:"is_pinned"`
	CreatedAt     time.Time `gorm:"column:created_at" json:"created_at"`
}

func (ParagraphComment) TableName() string { return "novel_paragraph_comments" }

// ParagraphCommentLike 对应 novel_paragraph_comment_likes 表（复合主键，无自增 id）。
type ParagraphCommentLike struct {
	CommentID int64     `gorm:"column:comment_id;primaryKey" json:"comment_id"`
	UserID    int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

func (ParagraphCommentLike) TableName() string { return "novel_paragraph_comment_likes" }

// ParagraphStat 对应 novel_paragraph_stats 表（chapter_id + para_hash 复合主键）。
type ParagraphStat struct {
	ChapterID    int64  `gorm:"column:chapter_id;primaryKey" json:"chapter_id"`
	ParaHash     string `gorm:"column:para_hash;primaryKey" json:"para_hash"`
	CommentCount int    `gorm:"column:comment_count" json:"comment_count"`
}

func (ParagraphStat) TableName() string { return "novel_paragraph_stats" }

// 段评可见性。
const (
	CommentPublic       = "public"
	CommentShadowHidden = "shadow_hidden"
	CommentBlocked      = "blocked"
)

// NovelCircle 对应 novel_circles 表（每本书 1:1）。
type NovelCircle struct {
	ID          int64  `gorm:"column:id;primaryKey" json:"id"`
	BookID      int64  `gorm:"column:book_id" json:"book_id"`
	Name        string `gorm:"column:name" json:"name"`
	AvatarURL   string `gorm:"column:avatar_url" json:"avatar_url"`
	PostCount   int    `gorm:"column:post_count" json:"post_count"`
	MemberCount int    `gorm:"column:member_count" json:"member_count"`
	IsLocked    bool   `gorm:"column:is_locked" json:"is_locked"`
	// PlateID 是绑定到的论坛版块（0 = 尚未创建）。
	PlateID   int64     `gorm:"column:plate_id" json:"plate_id"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

func (NovelCircle) TableName() string { return "novel_circles" }

// 催更悬赏状态。active → settling → fulfilled / refunded。
const (
	StakeActive    = "active"
	StakeSettling  = "settling"
	StakeFulfilled = "fulfilled"
	StakeRefunded  = "refunded"
)

// 单笔贡献状态。
const (
	ContributionHeld     = "held"
	ContributionSettled  = "settled"
	ContributionRefunded = "refunded"
)

// UrgeStake 对应 novel_urge_stakes 表。金额一律 int64（书币最小单位）。
type UrgeStake struct {
	ID            int64      `gorm:"column:id;primaryKey" json:"id"`
	BookID        int64      `gorm:"column:book_id" json:"book_id"`
	TargetWords   int64      `gorm:"column:target_words" json:"target_words"`
	BaselineWords int64      `gorm:"column:baseline_words" json:"baseline_words"`
	TotalPool     int64      `gorm:"column:total_pool_coins" json:"total_pool_coins"`
	BackersCount  int        `gorm:"column:backers_count" json:"backers_count"`
	DeadlineAt    time.Time  `gorm:"column:deadline_at" json:"deadline_at"`
	Status        string     `gorm:"column:status" json:"status"`
	Version       int        `gorm:"column:version" json:"version"`
	SettledAt     *time.Time `gorm:"column:settled_at" json:"settled_at,omitempty"`
	CreatedAt     time.Time  `gorm:"column:created_at" json:"created_at"`
}

func (UrgeStake) TableName() string { return "novel_urge_stakes" }

// UrgeContribution 对应 novel_urge_contributions 表（仅真金书币可参与）。
type UrgeContribution struct {
	ID          int64     `gorm:"column:id;primaryKey" json:"id"`
	StakeID     int64     `gorm:"column:stake_id" json:"stake_id"`
	UserID      int64     `gorm:"column:user_id" json:"user_id"`
	Coins       int64     `gorm:"column:coins_contributed" json:"coins_contributed"`
	LedgerOpKey string    `gorm:"column:ledger_op_key" json:"ledger_op_key"`
	Status      string    `gorm:"column:status" json:"status"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
}

func (UrgeContribution) TableName() string { return "novel_urge_contributions" }

// NovelReview 对应 novel_reviews 表（阅读凭证硬绑定的加权书评）。
//
// WeightScore 是 NUMERIC(4,2)，用 string 承载避免浮点误差（铁律 1）。
type NovelReview struct {
	ID               int64  `gorm:"column:id;primaryKey" json:"id"`
	BookID           int64  `gorm:"column:book_id" json:"book_id"`
	UserID           int64  `gorm:"column:user_id" json:"user_id"`
	Rating           int    `gorm:"column:rating" json:"rating"`
	Attitude         string `gorm:"column:attitude" json:"attitude"`
	Tags             []byte `gorm:"column:tags;type:jsonb" json:"-"`
	Title            string `gorm:"column:title" json:"title"`
	Content          string `gorm:"column:content" json:"content"`
	ReadChaptersSnap int    `gorm:"column:read_chapters_snap" json:"read_chapters_snap"`
	ReadSecondsSnap  int    `gorm:"column:read_seconds_snap" json:"read_seconds_snap"`
	IsFullSubscriber bool   `gorm:"column:is_full_subscriber" json:"is_full_subscriber"`
	WeightScore      string `gorm:"column:weight_score" json:"weight_score"`
	LikeCount        int    `gorm:"column:like_count" json:"like_count"`
	ReplyCount       int    `gorm:"column:reply_count" json:"reply_count"`
	SyncedTopicID    int64  `gorm:"column:synced_topic_id" json:"synced_topic_id"`
	// Status 是审核状态：pending | approved | rejected。
	// 只有 approved 计入贝叶斯评分、书评列表与口碑榜（阶段 9 补齐）。
	Status    string    `gorm:"column:status" json:"status"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at" json:"updated_at"`
}

func (NovelReview) TableName() string { return "novel_reviews" }

// ChapterRead 对应 novel_chapter_reads 表（精确阅读记录的权威来源）。
type ChapterRead struct {
	UserID      int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	ChapterID   int64     `gorm:"column:chapter_id;primaryKey" json:"chapter_id"`
	BookID      int64     `gorm:"column:book_id" json:"book_id"`
	ReadSeconds int       `gorm:"column:read_seconds" json:"read_seconds"`
	FirstReadAt time.Time `gorm:"column:first_read_at" json:"first_read_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at" json:"updated_at"`
}

func (ChapterRead) TableName() string { return "novel_chapter_reads" }

// TTS 生成状态，与 novel_chapters.tts_status 对齐。
const (
	TTSNone       = "none"
	TTSGenerating = "generating"
	TTSReady      = "ready"
	TTSFailed     = "failed"
)

// 书评审核状态。
//
// pending 只在「命中敏感词且需要人工/AI 复审」时出现：该状态下书评不进列表、
// 不计入评分，作者本人可见（通过 GetReview 回填表单，避免重复提交）。
const (
	ReviewPending  = "pending"
	ReviewApproved = "approved"
	ReviewRejected = "rejected"
)

// ValidReviewStatus 判断状态是否合法。
func ValidReviewStatus(s string) bool {
	return s == ReviewPending || s == ReviewApproved || s == ReviewRejected
}
