package novel

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
)

// Service 是小说作品查询与元数据管理服务。
type Service struct {
	db       *gorm.DB
	events   *event.Bus
	loc      *time.Location
	resolver *paywall.Resolver
	// 阶段 6 依赖：全部可空。缺席时对应能力降级（不报错），
	// 这样单元测试与「未配置 Redis/账本」的部署仍然可用。
	led *ledger.Service
	rdb *redis.Client
	tts contract.TTSDriver
	// ttsFn 在听书设置变更后提供当前驱动；非 nil 时优先于 tts。
	ttsFn func() contract.TTSDriver
	stg   contract.StorageDriver
	// stgFn 在存储配置变更后提供当前驱动；非 nil 时优先于 stg。
	stgFn func() contract.StorageDriver
	log   *slog.Logger

	// platformUID 是托管账户的惰性缓存（0 表示尚未解析）。
	platformUID int64
	actions     interface {
		PublishAction(context.Context, string, any) error
	}
}

func (s *Service) SetActionPublisher(pub interface {
	PublishAction(context.Context, string, any) error
}) {
	if s != nil {
		s.actions = pub
	}
}

// Options 是 Service 的构造参数。
type Options struct {
	DB     *gorm.DB
	Events *event.Bus
	Loc    *time.Location
	// Resolver 是四级付费墙判定器。nil 时退化为「无限免、无折扣」的裸判定，
	// 阅读器仍可用，但 L1 限免不会生效——装配层必须传真实的实例。
	Resolver *paywall.Resolver
	// 阶段 6：催更悬赏（Ledger）、粉丝榜与阅读缓冲（Redis）、听书（TTS/Storage）。
	Ledger  *ledger.Service
	Redis   *redis.Client
	TTS     contract.TTSDriver
	Storage contract.StorageDriver
	// TTSFn 返回当前听书驱动；后台改「听书合成」设置后由解析器提供新实例。
	TTSFn func() contract.TTSDriver
	// StorageFn 返回当前私有驱动；后台改存储设置后由解析器提供新实例。
	// 设置后每个需要存储的操作都调用它，而不是读一次就固定下来。
	StorageFn func() contract.StorageDriver
	Log       *slog.Logger
}

// NewService 构造小说服务。
func NewService(o Options) *Service {
	loc := o.Loc
	if loc == nil {
		loc = time.Local
	}
	resolver := o.Resolver
	if resolver == nil {
		resolver = paywall.NewResolver(nil)
	}
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		db: o.DB, events: o.Events, loc: loc, resolver: resolver,
		led: o.Ledger, rdb: o.Redis, tts: o.TTS, ttsFn: o.TTSFn,
		stg: o.Storage, stgFn: o.StorageFn, log: log,
	}
}

// BookFilter 是找书频道的联合筛选条件。
type BookFilter struct {
	Channel    string // male | female | publish（空=不限）
	CategoryID int64  // 命中该分类及其全部子分类
	TagID      int64
	// AuthorID > 0 时只返回该作者的作品（公开个人主页用）。
	// 前台仍然强制已过审 + 公开可见；作者自己看全部作品走 StudioBooks。
	AuthorID  int64
	Status    string // serializing | completed | paused
	WordRange string // under_30w | 30w_100w | over_100w
	Keyword   string
	Sort      string // horse | latest | words | rating
	// IncludeUnapproved 后台列表用；前台必须为 false，否则待审作品会泄漏。
	IncludeUnapproved bool
	Page              int
	PageSize          int
}

// Book is the row shape returned by the catalog query (Reused for cards and admin lists).
type Book struct {
	ID          int64  `gorm:"column:id" json:"id"`
	AuthorID    int64  `gorm:"column:author_id" json:"author_id"`
	CategoryID  int64  `gorm:"column:category_id" json:"category_id"`
	Channel     string `gorm:"column:channel" json:"channel"`
	Title       string `gorm:"column:title" json:"title"`
	Synopsis    string `gorm:"column:synopsis" json:"synopsis"`
	CoverURL    string `gorm:"column:cover_url" json:"cover_url"`
	Status      string `gorm:"column:status" json:"status"`
	AuditStatus string `gorm:"column:audit_status" json:"audit_status"`
	// Visibility 供后台列表区分「已隐藏 / 已下架」；前台查询恒为 public。
	Visibility      string     `gorm:"column:visibility" json:"visibility"`
	TotalWords      int64      `gorm:"column:total_words" json:"total_words"`
	TotalChapters   int        `gorm:"column:total_chapters" json:"total_chapters"`
	LatestChapterNo int        `gorm:"column:latest_chapter_no" json:"latest_chapter_no"`
	LatestPublishAt *time.Time `gorm:"column:latest_published_at" json:"latest_published_at"`
	BookmarkCount   int        `gorm:"column:bookmark_count" json:"bookmark_count"`
	// BayesianRating 以字符串承载 NUMERIC(4,2)，避免 float 精度问题。
	BayesianRating string    `gorm:"column:bayesian_rating" json:"bayesian_rating"`
	RatingCount    int       `gorm:"column:rating_count" json:"rating_count"`
	CreatedAt      time.Time `gorm:"column:created_at" json:"created_at"`
}

const (
	defaultPageSize = 12
	maxPageSize     = 60
)

// normalize 把筛选条件收敛到白名单并夹取分页。
func (f *BookFilter) normalize() {
	f.Sort = NormalizeSort(f.Sort)
	if !ValidChannel(f.Channel) {
		f.Channel = ""
	}
	if !ValidStatus(f.Status) {
		f.Status = ""
	}
	switch f.WordRange {
	case WordRangeUnder30W, WordRange30WTo100W, WordRangeOver100W:
	default:
		f.WordRange = ""
	}
	if f.Page < 1 {
		f.Page = 1
	}
	if f.PageSize <= 0 {
		f.PageSize = defaultPageSize
	}
	if f.PageSize > maxPageSize {
		f.PageSize = maxPageSize
	}
	if f.CategoryID < 0 {
		f.CategoryID = 0
	}
	if f.TagID < 0 {
		f.TagID = 0
	}
	if f.AuthorID < 0 {
		f.AuthorID = 0
	}
}

// applyFilter 把筛选条件套到查询上。m 是每次全新的 Model 查询，
// 不能复用带 JOIN 的语句（GORM 的 Count 会污染共享 Statement）。
func (s *Service) applyFilter(q *gorm.DB, f BookFilter) *gorm.DB {
	q = q.Where("novel_books.deleted_at IS NULL")
	if !f.IncludeUnapproved {
		// 前台只暴露已过审作品。pending_audit/rejected 一律不可见。
		q = q.Where("novel_books.audit_status = ?", AuditApproved)
		// 生命周期：隐藏、下架与申请删除的作品不出现在任何读者列表里。
		q = q.Where("novel_books.visibility = ? AND novel_books.delete_requested_at IS NULL",
			VisibilityPublic)
	}
	if f.Channel != "" {
		q = q.Where("novel_books.channel = ?", f.Channel)
	}
	if f.Status != "" {
		q = q.Where("novel_books.status = ?", f.Status)
	}
	if f.CategoryID > 0 {
		// 物化路径：选中父分类时把全部子分类一起纳入。
		q = q.Where(`novel_books.category_id IN (
			SELECT id FROM content_categories WHERE content_type = 'novel' AND path LIKE (
				SELECT path FROM content_categories WHERE id = ?
			) || '%')`, f.CategoryID)
	}
	if f.TagID > 0 {
		q = q.Where(`EXISTS (
			SELECT 1 FROM content_tag_relations r
			WHERE r.content_type = 'novel' AND r.target_id = novel_books.id AND r.tag_id = ?)`, f.TagID)
	}
	if f.AuthorID > 0 {
		// 公开个人主页：只出这个作者的作品，可见性仍由上面的统一条件兜底。
		q = q.Where("novel_books.author_id = ?", f.AuthorID)
	}
	switch f.WordRange {
	case WordRangeUnder30W:
		q = q.Where("novel_books.total_words < ?", 300_000)
	case WordRange30WTo100W:
		q = q.Where("novel_books.total_words >= ? AND novel_books.total_words < ?", 300_000, 1_000_000)
	case WordRangeOver100W:
		q = q.Where("novel_books.total_words >= ?", 1_000_000)
	}
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("novel_books.title ILIKE ? OR novel_books.synopsis ILIKE ?", like, like)
	}
	return q
}

// orderClause 返回排序 SQL（全部为常量，不含用户输入拼接）。
//
// 每个排序都以 id DESC 兜底：没有唯一键的 ORDER BY 在 offset 分页下
// 会因行序不稳定而重复或漏行。
func orderClause(sort string) string {
	switch sort {
	case SortLatest:
		return "novel_books.latest_published_at DESC NULLS LAST, novel_books.id DESC"
	case SortWords:
		return "novel_books.total_words DESC, novel_books.id DESC"
	case SortRating:
		return "novel_books.bayesian_rating DESC, novel_books.rating_count DESC, novel_books.id DESC"
	default: // SortHorse
		// COALESCE 必须有：LEFT JOIN 未命中时 pool_level/horse_score 为 NULL，
		// 而 Postgres 中 DESC 排序会把 NULL 排在最前面（未入池作品霸屏）。
		return "COALESCE(p.pool_level, 0) DESC, COALESCE(p.horse_score, 0) DESC, novel_books.id DESC"
	}
}

// List 返回分页后的作品列表与总数。
func (s *Service) List(ctx context.Context, f BookFilter) ([]Book, int64, error) {
	f.normalize()

	var total int64
	countQ := s.applyFilter(s.db.WithContext(ctx).Table("novel_books"), f)
	if err := countQ.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	q := s.applyFilter(s.db.WithContext(ctx).Table("novel_books"), f).
		Select("novel_books.id, novel_books.author_id, novel_books.category_id, novel_books.channel," +
			" novel_books.title, novel_books.synopsis, novel_books.cover_url, novel_books.status," +
			" novel_books.audit_status, novel_books.visibility, novel_books.total_words, novel_books.total_chapters," +
			" novel_books.latest_chapter_no, novel_books.latest_published_at, novel_books.bookmark_count," +
			" novel_books.bayesian_rating::text AS bayesian_rating, novel_books.rating_count, novel_books.created_at")
	if f.Sort == SortHorse {
		q = q.Joins("LEFT JOIN content_recommend_pools p ON p.content_type = 'novel' AND p.target_id = novel_books.id")
	}
	var items []Book
	err := q.Order(orderClause(f.Sort)).
		Offset((f.Page - 1) * f.PageSize).Limit(f.PageSize).Scan(&items).Error
	return items, total, err
}

// BookInput 是作品创建入参。更新走 BookPatch：创建时零值就是默认值，
// 更新时必须能区分「不改」与「改成空」。
type BookInput struct {
	AuthorID         int64  `json:"author_id"`
	CategoryID       int64  `json:"category_id"`
	Channel          string `json:"channel"`
	Title            string `json:"title"`
	Synopsis         string `json:"synopsis"`
	CoverURL         string `json:"cover_url"`
	Status           string `json:"status"`
	AuditStatus      string `json:"audit_status"`
	PaywallMode      string `json:"paywall_mode"`
	FreeChapterCount *int   `json:"free_chapter_count"`
	PricePerThousand *int64 `json:"price_per_thousand"`
	VIPDiscountBP    *int64 `json:"vip_discount_bp"`
	BuyoutPriceCoins *int64 `json:"buyout_price_coins"`
}

// GetBook 按 id 读取作品（含已软删的返回 not found）。
func (s *Service) GetBook(ctx context.Context, id int64) (*NovelBook, error) {
	var b NovelBook
	res := s.db.WithContext(ctx).Raw(`
		SELECT id, author_id, category_id, channel, title, synopsis, cover_url, status, audit_status,
		       is_vip_contract, paywall_mode, free_chapter_count, price_per_thousand,
		       vip_discount_bp, buyout_price_coins, batch_discount_json,
		       total_words, total_chapters, latest_chapter_id, latest_chapter_no, latest_published_at,
		       total_views, bookmark_count, bayesian_rating::text AS bayesian_rating, rating_count,
		       urge_pool_coins, created_at, updated_at, deleted_at,
		       visibility, delete_requested_at, delete_locked_at, delete_reason,
		       delete_review_state, deleted_by
		FROM novel_books WHERE id = ? AND deleted_at IS NULL`, id).Scan(&b)
	if res.Error != nil {
		return nil, res.Error
	}
	if b.ID == 0 {
		return nil, httpx.NotFound("作品不存在")
	}
	return &b, nil
}

// GetVisibleBook 是读者路径专用的作品读取：隐藏、下架、申请删除的作品
// 对读者一律按不存在处理。作者本人与管理员例外（可见，但不能阅读正文——
// 阅读路径另有判定），后台与其他内部流程继续使用 GetBook。
func (s *Service) GetVisibleBook(ctx context.Context, id, viewerID int64, isAdmin bool) (*NovelBook, error) {
	book, err := s.GetBook(ctx, id)
	if err != nil {
		return nil, err
	}
	if isAdmin || (viewerID > 0 && book.AuthorID == viewerID) {
		return book, nil
	}
	if !book.State().ReaderVisible() || book.AuditStatus != AuditApproved {
		return nil, httpx.NotFound("作品不存在")
	}
	return book, nil
}

// CreateBook 新建作品。字段默认值与 00001_baseline.sql 对齐。
func (s *Service) CreateBook(ctx context.Context, in BookInput) (*NovelBook, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, httpx.BadRequest("invalid_title", "作品标题不能为空")
	}
	channel := strings.TrimSpace(in.Channel)
	if channel == "" {
		channel = ChannelMale
	}
	if !ValidChannel(channel) {
		return nil, httpx.BadRequest("invalid_channel", "频道取值无效")
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = StatusSerializing
	}
	if !ValidStatus(status) || status == "" {
		return nil, httpx.BadRequest("invalid_status", "连载状态取值无效")
	}
	audit := strings.TrimSpace(in.AuditStatus)
	if audit == "" {
		audit = AuditApproved
	}
	if in.CategoryID <= 0 {
		return nil, httpx.BadRequest("invalid_category", "必须选择分类")
	}
	var catCount int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT COUNT(*) FROM content_categories WHERE id = ? AND content_type = 'novel'`,
		in.CategoryID).Scan(&catCount).Error; err != nil {
		return nil, err
	}
	if catCount == 0 {
		return nil, httpx.BadRequest("invalid_category", "分类不存在")
	}

	paywall := strings.TrimSpace(in.PaywallMode)
	if paywall == "" {
		paywall = "free_n_then_paid"
	}
	freeCount := 20
	if in.FreeChapterCount != nil {
		freeCount = *in.FreeChapterCount
	}
	pricePerThousand := int64(5)
	if in.PricePerThousand != nil {
		pricePerThousand = *in.PricePerThousand
	}
	vipBP := int64(8000)
	if in.VIPDiscountBP != nil {
		vipBP = *in.VIPDiscountBP
	}
	buyout := int64(0)
	if in.BuyoutPriceCoins != nil {
		buyout = *in.BuyoutPriceCoins
	}

	var out NovelBook
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO novel_books
				(author_id, category_id, channel, title, synopsis, cover_url, status, audit_status,
				 paywall_mode, free_chapter_count, price_per_thousand,
				 vip_discount_bp, buyout_price_coins)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			in.AuthorID, in.CategoryID, channel, title, in.Synopsis, in.CoverURL, status, audit,
			paywall, freeCount, pricePerThousand, vipBP, buyout).Error; err != nil {
			return err
		}
		var id int64
		if err := tx.Raw(`
			SELECT id FROM novel_books
			WHERE title = ? AND author_id = ? ORDER BY id DESC LIMIT 1`,
			title, in.AuthorID).Scan(&id).Error; err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE content_categories SET item_count = item_count + 1 WHERE id = ?`,
			in.CategoryID).Error; err != nil {
			return err
		}
		// 每本书自动初始化 1:1 书友圈（幂等）。放在同一事务里：
		// 先建成作品、后建圈会在两步之间留下「没有圈的书」。
		if err := s.EnsureCircleTx(tx, id, title+" · 书友圈"); err != nil {
			return err
		}
		return tx.Raw(`SELECT * FROM novel_books WHERE id = ?`, id).Scan(&out).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// BookPatch 是作品更新入参：nil 表示「不修改这一列」。
//
// 与创建用的 BookInput 刻意分开。更新必须能区分「不动这一列」与「改成空值」，
// 例如清空简介、移除封面；用零值表示跳过会让这两个操作永远做不到。
type BookPatch struct {
	AuthorID         *int64  `json:"author_id"`
	CategoryID       *int64  `json:"category_id"`
	Channel          *string `json:"channel"`
	Title            *string `json:"title"`
	Synopsis         *string `json:"synopsis"`
	CoverURL         *string `json:"cover_url"`
	Status           *string `json:"status"`
	AuditStatus      *string `json:"audit_status"`
	PaywallMode      *string `json:"paywall_mode"`
	FreeChapterCount *int    `json:"free_chapter_count"`
	PricePerThousand *int64  `json:"price_per_thousand"`
	VIPDiscountBP    *int64  `json:"vip_discount_bp"`
	BuyoutPriceCoins *int64  `json:"buyout_price_coins"`
	Visibility       *string `json:"visibility"`

	// VisibilityNote 只写进状态变更事件，不从 JSON 读：它描述的是「为什么改」，
	// 由调用方按场景补（运营下架、作者隐藏）。
	VisibilityNote string `json:"-"`
}

// PatchBook 更新作品元数据。
//
// 刻意用「列名 + 值」的显式列表而不是结构体：novel_books 有 trg_novel_books_updated
// 触发器维护 updated_at，结构体零值会覆盖掉不该动的列。
// actorID 用于状态变更事件的归属，0 表示系统动作。
func (s *Service) PatchBook(ctx context.Context, id, actorID int64, in BookPatch) (*NovelBook, error) {
	u := newUpdate()
	if in.Title != nil {
		v := strings.TrimSpace(*in.Title)
		if v == "" {
			return nil, httpx.BadRequest("invalid_title", "作品标题不能为空")
		}
		u.set("title", v)
	}
	if in.AuthorID != nil {
		if *in.AuthorID <= 0 {
			return nil, httpx.BadRequest("invalid_author", "作者无效")
		}
		var exists int64
		if err := s.db.WithContext(ctx).Raw(
			`SELECT COUNT(*) FROM users WHERE id = ? AND deleted_at IS NULL`, *in.AuthorID).
			Scan(&exists).Error; err != nil {
			return nil, err
		}
		if exists == 0 {
			return nil, httpx.BadRequest("invalid_author", "作者不存在")
		}
		u.set("author_id", *in.AuthorID)
	}
	if in.Channel != nil {
		v := strings.TrimSpace(*in.Channel)
		if !ValidChannel(v) || v == "" {
			return nil, httpx.BadRequest("invalid_channel", "频道取值无效")
		}
		u.set("channel", v)
	}
	if in.Status != nil {
		v := strings.TrimSpace(*in.Status)
		if !ValidStatus(v) || v == "" {
			return nil, httpx.BadRequest("invalid_status", "连载状态取值无效")
		}
		u.set("status", v)
	}
	if in.AuditStatus != nil {
		v := strings.TrimSpace(*in.AuditStatus)
		if !ValidAuditStatus(v) || v == "" {
			return nil, httpx.BadRequest("invalid_audit_status", "审核状态取值无效")
		}
		u.set("audit_status", v)
	}
	if in.PaywallMode != nil {
		v := strings.TrimSpace(*in.PaywallMode)
		if !paywall.ValidMode(paywall.Mode(v)) {
			return nil, httpx.BadRequest("invalid_paywall_mode", "收费模式无效")
		}
		u.set("paywall_mode", v)
	}
	var visibility string
	if in.Visibility != nil {
		v := strings.TrimSpace(*in.Visibility)
		if !ValidVisibility(v) {
			return nil, httpx.BadRequest("invalid_visibility", "作品状态取值无效")
		}
		visibility = v
		u.set("visibility", v)
	}
	if in.CoverURL != nil {
		u.set("cover_url", strings.TrimSpace(*in.CoverURL))
	}
	if in.Synopsis != nil {
		u.set("synopsis", strings.TrimSpace(*in.Synopsis))
	}
	if in.CategoryID != nil && *in.CategoryID > 0 {
		u.set("category_id", *in.CategoryID)
	}
	if in.FreeChapterCount != nil {
		u.set("free_chapter_count", *in.FreeChapterCount)
	}
	if in.PricePerThousand != nil {
		u.set("price_per_thousand", *in.PricePerThousand)
	}
	if in.VIPDiscountBP != nil {
		u.set("vip_discount_bp", *in.VIPDiscountBP)
	}
	if in.BuyoutPriceCoins != nil {
		u.set("buyout_price_coins", *in.BuyoutPriceCoins)
	}
	if u.empty() {
		return s.GetBook(ctx, id)
	}

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var prev struct {
			ID                int64      `gorm:"column:id"`
			CategoryID        int64      `gorm:"column:category_id"`
			Visibility        string     `gorm:"column:visibility"`
			DeleteRequestedAt *time.Time `gorm:"column:delete_requested_at"`
		}
		if err := tx.Raw(`
			SELECT id, category_id, visibility, delete_requested_at
			FROM novel_books WHERE id = ? AND deleted_at IS NULL FOR UPDATE`, id).
			Scan(&prev).Error; err != nil {
			return err
		}
		if prev.ID == 0 {
			return httpx.NotFound("作品不存在")
		}
		// 与 SetVisibility 同口径：删除冷却中的作品不接受状态切换，避免
		// 「删除中又被改回公开」。其它字段照常可改（运营需要能修错别字）。
		if visibility != "" && visibility != prev.Visibility && prev.DeleteRequestedAt != nil {
			return httpx.Conflict("delete_pending", "作品正在删除冷却中，请先撤销删除申请")
		}

		sql, args := u.build()
		args = append(args, id)
		res := tx.Exec(`UPDATE novel_books SET `+sql+` WHERE id = ? AND deleted_at IS NULL`, args...)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return httpx.NotFound("作品不存在")
		}
		if in.CategoryID != nil && *in.CategoryID > 0 && *in.CategoryID != prev.CategoryID {
			// 分类迁移要同步 item_count，否则分类树的计数会漂移。
			if err := tx.Exec(`UPDATE content_categories SET item_count = GREATEST(item_count - 1, 0) WHERE id = ?`,
				prev.CategoryID).Error; err != nil {
				return err
			}
			if err := tx.Exec(`UPDATE content_categories SET item_count = item_count + 1 WHERE id = ?`,
				*in.CategoryID).Error; err != nil {
				return err
			}
		}
		if visibility != "" && visibility != prev.Visibility {
			return recordBookEvent(tx, id, actorID, EventVisibilityChanged,
				visibilityTransitionNote(prev.Visibility, visibility, in.VisibilityNote))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetBook(ctx, id)
}

// AuthorNames 批量解析作者的展示名，供后台列表显示「作者」列。
//
// 列表页一次几十行，逐个查库会把一次请求放大成几十次，因此永远走这一条
// IN 查询；取不到的作者（已注销/被硬删）不返回键，调用方回落到 id。
func (s *Service) AuthorNames(ctx context.Context, ids []int64) (map[int64]string, error) {
	out := make(map[int64]string, len(ids))
	want := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			want = append(want, id)
		}
	}
	if len(want) == 0 {
		return out, nil
	}
	var rows []struct {
		ID          int64  `gorm:"column:id"`
		Username    string `gorm:"column:username"`
		DisplayName string `gorm:"column:display_name"`
	}
	if err := s.db.WithContext(ctx).Raw(
		`SELECT id, username, display_name FROM users WHERE id IN ? AND deleted_at IS NULL`, want).
		Scan(&rows).Error; err != nil {
		return out, err
	}
	for _, row := range rows {
		name := strings.TrimSpace(row.DisplayName)
		if name == "" {
			name = row.Username
		}
		out[row.ID] = name
	}
	return out, nil
}

// update 累积 SET 子句。列名只由本文件的字面量提供，不拼接用户输入。
type update struct {
	cols []string
	args []any
}

func newUpdate() *update { return &update{} }

func (u *update) set(col string, v any) {
	u.cols = append(u.cols, col)
	u.args = append(u.args, v)
}

func (u *update) empty() bool { return len(u.cols) == 0 }

func (u *update) build() (string, []any) {
	parts := make([]string, len(u.cols))
	for i, c := range u.cols {
		parts[i] = c + " = ?"
	}
	return strings.Join(parts, ", "), u.args
}

// SoftDeleteBook 软删除作品：保留购买凭证与账本可追溯性（物理删除会级联清空
// media_episode_purchases），同时归还标签使用计数与分类计数。
func (s *Service) SoftDeleteBook(ctx context.Context, id int64) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var book struct {
			ID         int64 `gorm:"column:id"`
			CategoryID int64 `gorm:"column:category_id"`
		}
		res := tx.Raw(`SELECT id, category_id FROM novel_books WHERE id = ? AND deleted_at IS NULL FOR UPDATE`, id).
			Scan(&book)
		if res.Error != nil {
			return res.Error
		}
		if book.ID == 0 {
			return httpx.NotFound("作品不存在")
		}
		return softDeleteTx(tx, book.ID, book.CategoryID)
	})
}

// PublishChapterNotice 发布「作品更新」事件，驱动收藏者的追更红点。
// 阶段 5 的章节发布流程直接调用本方法；本阶段供测试与后台手工触发。
func (s *Service) PublishChapterNotice(ctx context.Context, bookID, chapterID int64, chapterNo int) {
	if s.events == nil {
		return
	}
	s.events.Publish(ctx, event.TopicContentEpisodePublished, contract.EpisodePublished{
		ContentType: "novel",
		SeriesID:    bookID,
		EpisodeID:   chapterID,
		EpisodeNo:   chapterNo,
		PublishedAt: time.Now(),
	})
}

// setClause 与 values 生成显式的 SET 子句，列名全部来自代码常量集合。
func setClause(fields map[string]any) string {
	keys := sortedKeys(fields)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+" = ?")
	}
	return strings.Join(parts, ", ")
}

func values(fields map[string]any) []any {
	keys := sortedKeys(fields)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, fields[k])
	}
	return out
}

func sortedKeys(fields map[string]any) []string {
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	// 排序只为让 SQL 与参数顺序稳定，便于日志排查。
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// ResolveTargets 批量解析作品展示信息（标题/封面/链接），供前台历史足迹、
// 收藏列表、书单条目补全。返回 map[bookID]Book。
//
// 说明：engagement 是核心包，不能 import 本模块；由 site 层调用本方法补数据。
func (s *Service) ResolveTargets(ctx context.Context, ids []int64) (map[int64]Book, error) {
	out := map[int64]Book{}
	if len(ids) == 0 {
		return out, nil
	}
	var items []Book
	err := s.db.WithContext(ctx).Raw(`
		SELECT id, author_id, category_id, channel, title, synopsis, cover_url, status, audit_status,
		       total_words, total_chapters, latest_chapter_no, latest_published_at,
		       bookmark_count, bayesian_rating::text AS bayesian_rating, rating_count, created_at
		FROM novel_books WHERE id IN ? AND deleted_at IS NULL`, ids).Scan(&items).Error
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		out[it.ID] = it
	}
	return out, nil
}

// WordRangeLabel 把字数区间代码转为中文标签（模板展示用）。
func WordRangeLabel(code string) string {
	switch code {
	case WordRangeUnder30W:
		return "30万字以下"
	case WordRange30WTo100W:
		return "30-100万字"
	case WordRangeOver100W:
		return "100万字以上"
	}
	return "全部字数"
}

// BookHref 返回作品详情链接。详情页属阶段 5，这里先统一成一个入口便于替换。
func BookHref(id int64) string { return fmt.Sprintf("/books/%d", id) }

// ChapterHref 返回章节阅读器链接。chapterID<=0 时退化为目录页。
func ChapterHref(bookID, chapterID int64) string {
	if chapterID <= 0 {
		return BookHref(bookID) + "#toc"
	}
	return fmt.Sprintf("/books/%d/chapters/%d", bookID, chapterID)
}

// itoa64 是模块内的 int64 → string（避免为了格式化而引入 strconv 依赖链）。
func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// storage 返回当前私有驱动：优先取 StorageFn（配置变更后即时生效），
// 其次回落构造时传入的实例。
func (s *Service) storage() contract.StorageDriver {
	if s != nil && s.stgFn != nil {
		if drv := s.stgFn(); drv != nil {
			return drv
		}
	}
	if s == nil {
		return nil
	}
	return s.stg
}

// SetStorageFn 让服务在配置变更后取到新的私有驱动。
func (s *Service) SetStorageFn(fn func() contract.StorageDriver) {
	if s != nil {
		s.stgFn = fn
	}
}

// ttsDriver 返回当前听书驱动：优先取 TTSFn（设置变更后即时生效），
// 其次回落构造时传入的实例。
func (s *Service) ttsDriver() contract.TTSDriver {
	if s != nil && s.ttsFn != nil {
		if drv := s.ttsFn(); drv != nil {
			return drv
		}
	}
	if s == nil {
		return nil
	}
	return s.tts
}

// SetTTSFn 让服务在设置变更后取到新的听书驱动。
func (s *Service) SetTTSFn(fn func() contract.TTSDriver) {
	if s != nil {
		s.ttsFn = fn
	}
}
