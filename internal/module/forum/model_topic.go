package forum

import "time"

// Topic 是论坛主题。
type Topic struct {
	ID              int64      `gorm:"column:id;primaryKey" json:"id"`
	PlateID         int64      `gorm:"column:plate_id" json:"plate_id"`
	UserID          int64      `gorm:"column:user_id" json:"user_id"`
	Type            string     `gorm:"column:type" json:"type"`
	Title           string     `gorm:"column:title" json:"title"`
	Excerpt         string     `gorm:"column:excerpt" json:"excerpt"`
	Content         string     `gorm:"column:content" json:"content"`
	CoverAttachment int64      `gorm:"column:cover_attachment" json:"cover_attachment"`
	Status          string     `gorm:"column:status" json:"status"`
	IsPinned        bool       `gorm:"column:is_pinned" json:"is_pinned"`
	IsEssence       bool       `gorm:"column:is_essence" json:"is_essence"`
	IsHot           bool       `gorm:"column:is_hot" json:"is_hot"`
	IsLocked        bool       `gorm:"column:is_locked" json:"is_locked"`
	ViewCount       int64      `gorm:"column:view_count" json:"view_count"`
	ReplyCount      int64      `gorm:"column:reply_count" json:"reply_count"`
	Score           int64      `gorm:"column:score" json:"score"`
	UpCount         int64      `gorm:"column:up_count" json:"up_count"`
	DownCount       int64      `gorm:"column:down_count" json:"down_count"`
	FavoriteCount   int64      `gorm:"column:favorite_count" json:"favorite_count"`
	LastReplyAt     *time.Time `gorm:"column:last_reply_at" json:"last_reply_at,omitempty"`
	LastReplyUserID int64      `gorm:"column:last_reply_user_id" json:"last_reply_user_id"`
	AdoptedReplyID  int64      `gorm:"column:adopted_reply_id" json:"adopted_reply_id"`
	VoteQuestion    string     `gorm:"column:vote_question" json:"vote_question"`
	VoteType        string     `gorm:"column:vote_type" json:"vote_type"`
	VoteOptions     StringList `gorm:"column:vote_options;type:jsonb" json:"vote_options"`
	VoteEndsAt      *time.Time `gorm:"column:vote_ends_at" json:"vote_ends_at,omitempty"`
	VoteTotal       int        `gorm:"column:vote_total" json:"vote_total"`
	VoteCounts      JSONMap    `gorm:"column:vote_counts;type:jsonb" json:"vote_counts"`
	ViewPolicy      string     `gorm:"column:view_policy" json:"view_policy"`
	ViewMinVIP      int16      `gorm:"column:view_min_vip" json:"view_min_vip"`
	ViewMinLevel    int16      `gorm:"column:view_min_level" json:"view_min_level"`
	ViewPlanID      int64      `gorm:"column:view_plan_id" json:"view_plan_id"`
	PriceMinor      int64      `gorm:"column:price_minor" json:"price_minor"`
	PricePoints     int64      `gorm:"column:price_points" json:"price_points"`
	VIP1PriceMinor  int64      `gorm:"column:vip1_price_minor" json:"vip1_price_minor"`
	VIP2PriceMinor  int64      `gorm:"column:vip2_price_minor" json:"vip2_price_minor"`
	FreePreview     string     `gorm:"column:free_preview" json:"free_preview"`
	HiddenBlocks    JSONList   `gorm:"column:hidden_blocks;type:jsonb" json:"hidden_blocks"`
	// CircleID 指向 novel_circles（0 = 普通论坛主题）。书友圈复用论坛主题流，
	// 由 site 层在发帖时写入；forum 不 import novel，只当作一个不透明的外键。
	CircleID  int64      `gorm:"column:circle_id" json:"circle_id"`
	CreatedAt time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt time.Time  `gorm:"column:updated_at" json:"updated_at"`
	DeletedAt *time.Time `gorm:"column:deleted_at" json:"-"`

	// 展示字段（不落库）。
	PlateName     string     `gorm:"-" json:"plate_name,omitempty"`
	PlateSlug     string     `gorm:"-" json:"plate_slug,omitempty"`
	AuthorName    string     `gorm:"-" json:"author_name,omitempty"`
	LastReplyName string     `gorm:"-" json:"last_reply_name,omitempty"`
	IsFavorited   bool       `gorm:"-" json:"is_favorited,omitempty"`
	MyVote        int16      `gorm:"-" json:"my_vote,omitempty"` // -1/0/1
	MyVoteOption  StringList `gorm:"-" json:"my_vote_option,omitempty"`
}

// TableName 固定表名。
func (Topic) TableName() string { return "forum_topics" }

// Tag 是话题/标签。
type Tag struct {
	ID        int64     `gorm:"column:id;primaryKey" json:"id"`
	Name      string    `gorm:"column:name" json:"name"`
	Slug      string    `gorm:"column:slug" json:"slug"`
	Kind      string    `gorm:"column:kind" json:"kind"` // topic | tag
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
	// TopicCount 展示用。
	TopicCount int64 `gorm:"-" json:"topic_count,omitempty"`
}

// TableName 固定表名。
func (Tag) TableName() string { return "forum_tags" }

// TopicTag 主题与标签关联。
type TopicTag struct {
	TopicID int64 `gorm:"column:topic_id;primaryKey" json:"topic_id"`
	TagID   int64 `gorm:"column:tag_id;primaryKey" json:"tag_id"`
}

// TableName 固定表名。
func (TopicTag) TableName() string { return "forum_topic_tags" }

// Ballot 投票记录。
type Ballot struct {
	TopicID     int64     `gorm:"column:topic_id;primaryKey" json:"topic_id"`
	UserID      int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	OptionIndex int       `gorm:"column:option_index;primaryKey" json:"option_index"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Ballot) TableName() string { return "forum_topic_ballots" }

// Favorite 主题收藏。
type Favorite struct {
	TopicID   int64     `gorm:"column:topic_id;primaryKey" json:"topic_id"`
	UserID    int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Favorite) TableName() string { return "forum_topic_favorites" }

// TopicScore 用户对主题的评分（-1/1）。
type TopicScore struct {
	TopicID   int64     `gorm:"column:topic_id;primaryKey" json:"topic_id"`
	UserID    int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	Value     int16     `gorm:"column:value" json:"value"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (TopicScore) TableName() string { return "forum_topic_votes" }

// TopicSubscription 主题订阅（新回复提醒）。
type TopicSubscription struct {
	TopicID   int64     `gorm:"column:topic_id;primaryKey" json:"topic_id"`
	UserID    int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (TopicSubscription) TableName() string { return "forum_topic_subscriptions" }

// TopicEntitlement 付费主题解锁权益。
type TopicEntitlement struct {
	TopicID     int64      `gorm:"column:topic_id;primaryKey" json:"topic_id"`
	UserID      int64      `gorm:"column:user_id;primaryKey" json:"user_id"`
	OrderNumber string     `gorm:"column:order_number" json:"order_number"`
	GrantedAt   time.Time  `gorm:"column:granted_at" json:"granted_at"`
	RevokedAt   *time.Time `gorm:"column:revoked_at" json:"revoked_at,omitempty"`
}

// TableName 固定表名。
func (TopicEntitlement) TableName() string { return "forum_topic_entitlements" }

// Reply 是楼层回复。
type Reply struct {
	ID           int64      `gorm:"column:id;primaryKey" json:"id"`
	TopicID      int64      `gorm:"column:topic_id" json:"topic_id"`
	UserID       int64      `gorm:"column:user_id" json:"user_id"`
	ParentID     int64      `gorm:"column:parent_id" json:"parent_id"`
	FloorNo      int        `gorm:"column:floor_no" json:"floor_no"`
	Content      string     `gorm:"column:content" json:"content"`
	QuoteReplyID int64      `gorm:"column:quote_reply_id" json:"quote_reply_id"`
	Status       string     `gorm:"column:status" json:"status"`
	IsHot        bool       `gorm:"column:is_hot" json:"is_hot"`
	LikeCount    int64      `gorm:"column:like_count" json:"like_count"`
	CreatedAt    time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt    time.Time  `gorm:"column:updated_at" json:"updated_at"`
	DeletedAt    *time.Time `gorm:"column:deleted_at" json:"-"`

	// 展示字段。
	AuthorName  string `gorm:"-" json:"author_name,omitempty"`
	QuoteAuthor string `gorm:"-" json:"quote_author,omitempty"`
	QuoteBody   string `gorm:"-" json:"quote_body,omitempty"`
	IsLiked     bool   `gorm:"-" json:"is_liked,omitempty"`
	IsAdopted   bool   `gorm:"-" json:"is_adopted,omitempty"`
}

// TableName 固定表名。
func (Reply) TableName() string { return "forum_replies" }

// ReplyLike 回复点赞。
type ReplyLike struct {
	ReplyID   int64     `gorm:"column:reply_id;primaryKey" json:"reply_id"`
	UserID    int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (ReplyLike) TableName() string { return "forum_reply_likes" }
