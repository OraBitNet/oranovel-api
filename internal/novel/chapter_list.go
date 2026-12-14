package novel

import (
	"context"
	"strings"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 章节列表的分页查询。
//
// 为什么需要专门的列表类型：novel_chapters 有三个大文本列（content_text、
// paragraphs_json、pending_content_text），单章可达数十 KB。后台一次列 5000 章，
// 若沿用 SELECT * 会把上百 MB 正文读进堆再丢掉 99%。这里的投影只取列表真正
// 渲染需要的列，正文永远单章读取。

// ChapterListRow 是章节列表的一行（不含正文）。
type ChapterListRow struct {
	ID               int64  `gorm:"column:id" json:"id"`
	BookID           int64  `gorm:"column:book_id" json:"book_id"`
	VolumeID         int64  `gorm:"column:volume_id" json:"volume_id"`
	ChapterNo        int    `gorm:"column:chapter_no" json:"chapter_no"`
	Title            string `gorm:"column:title" json:"title"`
	WordCount        int    `gorm:"column:word_count" json:"word_count"`
	AccessType       string `gorm:"column:access_type" json:"access_type"`
	PriceCoins       int64  `gorm:"column:price_coins" json:"price_coins"`
	IsAccessOverride bool   `gorm:"column:is_access_override" json:"is_access_override"`
	Status           string `gorm:"column:status" json:"status"`
	AuditStatus      string `gorm:"column:audit_status" json:"audit_status"`
	// HasPending 表示存在未过审的修文副本（不返回副本正文本身）。
	HasPending         bool       `gorm:"column:has_pending" json:"has_pending"`
	PublishedAt        *time.Time `gorm:"column:published_at" json:"published_at"`
	ScheduledPublishAt *time.Time `gorm:"column:scheduled_publish_at" json:"scheduled_publish_at"`
	CreatedAt          time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt          time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

// chapterListColumns 是列表投影。三个大文本列刻意不在其中。
//
// has_pending 用 audit_status 判断，而不是判空 pending_content_text：
// 后者会触碰 TOAST（大文本被外存到独立表），实测同一查询的 buffer 读取
// 从 4 涨到 89（20 倍）；audit_status 是同一语义的权威列，体积可忽略。
// 任何变更都必须同时更新 ChapterListRow。
const chapterListColumns = `id, book_id, volume_id, chapter_no, title, word_count,
	access_type, price_coins, is_access_override, status, audit_status,
	(audit_status = 'pending_audit') AS has_pending,
	published_at, scheduled_publish_at, created_at, updated_at`

// ChapterQuery 是章节列表的查询条件。零值表示「不限」。
type ChapterQuery struct {
	BookID int64
	// Status 过滤章节状态：draft / scheduled / published；空=全部。
	Status string
	// AuditStatus 过滤审核状态：approved / pending_audit / rejected；空=全部。
	AuditStatus string
	// Keyword 按标题模糊匹配（ILIKE，已参数化）。
	Keyword string
	// Desc 为 true 时按章节号倒序，false（零值）时正序。
	// 零值刻意是正序：与目录/创作台的自然阅读顺序一致；后台的「最新在前」
	// 由 HTTP 层显式设置，避免服务层默认值随调用方变来变去。
	Desc     bool
	Page     int
	PageSize int
	// CursorNo 是 keyset 游标：上一页最后一行的 chapter_no。
	// 非零时忽略 Page：Desc 取 chapter_no < CursorNo，Asc 取 chapter_no > CursorNo。
	// 用于深翻与「加载更多」——OFFSET 在深页线性变慢，游标分页是恒定代价。
	// 后台表格仍走 Page，两种模式互斥。
	CursorNo int
}

// 列表分页边界。上限 200 是后台表格的合理上限：再多就该用筛选而不是翻页。
const (
	chapterListDefaultSize = 30
	chapterListMaxSize     = 200
	// chapterKeywordMaxRunes 是标题搜索词的长度上限（按字符而非字节）。
	chapterKeywordMaxRunes = 32
)

// normalize 把查询条件收敛到白名单并夹取分页。
func (q *ChapterQuery) normalize() {
	if q.Status != "" && !ValidChapterStatus(q.Status) {
		q.Status = ""
	}
	switch q.AuditStatus {
	case AuditApproved, AuditPending, AuditRejected:
	default:
		q.AuditStatus = ""
	}
	q.Keyword = strings.TrimSpace(q.Keyword)
	// 按 rune 截断而不是按字节：中文关键词按字节切会把一个汉字劈成两半，
	// 产生非法 UTF-8，PostgreSQL 直接报错而不是「查不到」。
	if r := []rune(q.Keyword); len(r) > chapterKeywordMaxRunes {
		q.Keyword = string(r[:chapterKeywordMaxRunes])
	}
	if q.Page < 1 {
		q.Page = 1
	}
	if q.PageSize <= 0 {
		q.PageSize = chapterListDefaultSize
	}
	if q.PageSize > chapterListMaxSize {
		q.PageSize = chapterListMaxSize
	}
	if q.CursorNo < 0 {
		q.CursorNo = 0
	}
}

// ListChaptersPage 返回分页后的章节列表与总数。
//
// 两种翻页模式互斥：
//   - 页码模式（CursorNo == 0）：COUNT(*) + LIMIT/OFFSET，供后台表格跳页；
//   - 游标模式（CursorNo != 0）：跳过 COUNT，按 chapter_no 游标取 LIMIT，
//     深翻与「加载更多」用它，代价与页码无关。
//
// 两种模式都只扫索引与轻量列：排序靠 B-tree 的有序性（UNIQUE(book_id, chapter_no)
// 已存在，Postgres 可直接 Backward Scan，无需额外 DESC 索引），不回表读正文。
func (s *Service) ListChaptersPage(ctx context.Context, q ChapterQuery) ([]ChapterListRow, int64, error) {
	if q.BookID <= 0 {
		return nil, 0, httpx.BadRequest("invalid_book", "作品无效")
	}
	q.normalize()

	where := "book_id = ?"
	args := []any{q.BookID}
	if q.Status != "" {
		where += " AND status = ?"
		args = append(args, q.Status)
	}
	if q.AuditStatus != "" {
		where += " AND audit_status = ?"
		args = append(args, q.AuditStatus)
	}
	if q.Keyword != "" {
		where += " AND title ILIKE ?"
		args = append(args, "%"+q.Keyword+"%")
	}

	order := "ASC"
	if q.Desc {
		order = "DESC"
	}

	// 游标模式：沿着排序方向继续取，序号在 Desc 时递减、Asc 时递增。
	cursor := q.CursorNo > 0
	if cursor {
		if q.Desc {
			where += " AND chapter_no < ?"
		} else {
			where += " AND chapter_no > ?"
		}
		args = append(args, q.CursorNo)
	}

	// 页码模式才需要总数。游标模式的调用方按「返回条数 < page_size」判断到底。
	//
	// 注意：total 必须在追加游标条件**之前**算，且游标模式要显式返回 0——
	// 否则 GORM 的 Scan 目标会保留上一层查询写入的值，游标模式会漏出旧总数。
	var total int64
	if !cursor {
		if err := s.db.WithContext(ctx).Raw(
			`SELECT COUNT(*) FROM novel_chapters WHERE `+where, args...).Scan(&total).Error; err != nil {
			return nil, 0, err
		}
	}

	listArgs := append([]any{}, args...)
	listArgs = append(listArgs, q.PageSize)
	sql := `SELECT ` + chapterListColumns + ` FROM novel_chapters WHERE ` + where +
		` ORDER BY chapter_no ` + order + ` LIMIT ?`
	if !cursor {
		// OFFSET 只接受常量表达式位置推入，仍用参数绑定。
		sql += ` OFFSET ?`
		listArgs = append(listArgs, (q.Page-1)*q.PageSize)
	}

	var rows []ChapterListRow
	if err := s.db.WithContext(ctx).Raw(sql, listArgs...).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}
