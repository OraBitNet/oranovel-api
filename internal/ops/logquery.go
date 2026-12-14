package ops

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

// 日志分类。
const (
	CategoryOperation = "operation"
	CategorySecurity  = "security"
	CategorySystem    = "system"
	CategoryTask      = "task"
	CategoryFinancial = "financial"
)

// ValidCategory 判断分类是否合法。
func ValidCategory(c string) bool {
	switch c {
	case CategoryOperation, CategorySecurity, CategorySystem, CategoryTask, CategoryFinancial:
		return true
	}
	return false
}

// LogFilter 是统一日志查询条件。
type LogFilter struct {
	Category   string
	Severity   string
	Action     string
	ActorID    int64
	UserID     int64
	RequestID  string
	BusinessID string
	Keyword    string
	From       time.Time
	To         time.Time
	Page       int
	PageSize   int
}

// LogItem 是统一展示的一条日志。
type LogItem struct {
	ID         string         `json:"id"`
	Time       time.Time      `json:"time"`
	Category   string         `json:"category"`
	Severity   string         `json:"severity"`
	ActorID    int64          `json:"actor_id,omitempty"`
	UserID     int64          `json:"user_id,omitempty"`
	Action     string         `json:"action"`
	TargetType string         `json:"target_type,omitempty"`
	TargetID   string         `json:"target_id,omitempty"`
	RequestID  string         `json:"request_id,omitempty"`
	Result     string         `json:"result,omitempty"`
	Summary    string         `json:"summary"`
	Source     string         `json:"source"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

// LogPage 是分页结果。
type LogPage struct {
	Items    []LogItem `json:"items"`
	Total    int64     `json:"total"`
	Page     int       `json:"page"`
	PageSize int       `json:"page_size"`
}

// maxLogRange 是单次查询允许的最大时间跨度。
const maxLogRange = 31 * 24 * time.Hour

// LogQuerier 负责跨数据源读取日志。
//
// operation/security 来自 audit_logs（持久、可清理）；
// system 来自进程内存环；task 来自 Redis 任务日志；
// financial 来自资金事实表（只读，永不清理）。
type LogQuerier struct {
	db    *gorm.DB
	ring  *Ring
	tasks *TaskLog
}

// NewLogQuerier 构造查询器。任一依赖为 nil 时对应分类返回空。
func NewLogQuerier(db *gorm.DB, ring *Ring, tasks *TaskLog) *LogQuerier {
	return &LogQuerier{db: db, ring: ring, tasks: tasks}
}

// ErrCategoryRequired 表示必须指定分类（详情接口用）。
var ErrCategoryRequired = errors.New("缺少日志分类")

// Query 按分类分派查询。
func (q *LogQuerier) Query(ctx context.Context, f LogFilter) (LogPage, error) {
	if q == nil {
		return LogPage{Items: []LogItem{}}, nil
	}
	f = normalizeLogFilter(f)

	switch f.Category {
	case CategoryOperation, CategorySecurity:
		return q.queryAudit(ctx, f)
	case CategorySystem:
		return q.queryRing(f), nil
	case CategoryTask:
		return q.queryTasks(ctx, f), nil
	case CategoryFinancial:
		return q.queryFinancial(ctx, f)
	case "":
		// 未指定分类：audit 两类（operation+security）合并查询。
		return q.queryAudit(ctx, f)
	default:
		return LogPage{Items: []LogItem{}}, nil
	}
}

// Get 读取单条日志详情。
func (q *LogQuerier) Get(ctx context.Context, category, id string) (LogItem, bool, error) {
	if q == nil || category == "" {
		return LogItem{}, false, ErrCategoryRequired
	}
	switch category {
	case CategoryOperation, CategorySecurity:
		return q.getAudit(ctx, category, id)
	case CategorySystem:
		seq, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			return LogItem{}, false, nil
		}
		e, ok := q.ring.Get(seq)
		if !ok {
			return LogItem{}, false, nil
		}
		return ringToItem(e), true, nil
	case CategoryTask:
		items, err := q.tasks.Find(ctx, id, 100)
		if err != nil || len(items) == 0 {
			return LogItem{}, false, err
		}
		return taskToItem(items[0]), true, nil
	case CategoryFinancial:
		return q.getFinancial(ctx, id)
	default:
		return LogItem{}, false, nil
	}
}

// Statistics 返回最近窗口内各类别与级别的计数。
func (q *LogQuerier) Statistics(ctx context.Context, since time.Time) (map[string]any, error) {
	out := map[string]any{}
	if q == nil {
		return out, nil
	}
	if q.db != nil {
		var rows []struct {
			Category string
			Severity string
			N        int64
		}
		err := q.db.WithContext(ctx).Raw(`
			SELECT category, severity, COUNT(*) AS n
			FROM audit_logs
			WHERE created_at >= ?
			GROUP BY category, severity`, since).Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		byCat := map[string]int64{}
		bySev := map[string]int64{}
		for _, r := range rows {
			byCat[r.Category] += r.N
			bySev[r.Severity] += r.N
		}
		out["audit"] = byCat
		out["severity"] = bySev
	}

	// 内存环（本进程）
	if q.ring != nil {
		out["system"] = q.ring.LevelCounts()
	}

	// 任务日志（Redis）
	if q.tasks != nil {
		events, err := q.tasks.List(ctx, 1000)
		if err == nil {
			byStatus := map[string]int{}
			for _, e := range events {
				byStatus[e.Status]++
			}
			out["task"] = byStatus
		}
	}

	// 资金审计（只读计数）
	if q.db != nil {
		var n int64
		if err := q.db.WithContext(ctx).Raw(
			`SELECT COUNT(*) FROM financial_flows WHERE created_at >= ?`, since).Scan(&n).Error; err == nil {
			out["financial"] = n
		}
	}
	return out, nil
}

func normalizeLogFilter(f LogFilter) LogFilter {
	if f.Page < 1 {
		f.Page = 1
	}
	if f.PageSize < 1 {
		f.PageSize = 20
	}
	if f.PageSize > 100 {
		f.PageSize = 100
	}
	if !f.From.IsZero() && !f.To.IsZero() && f.To.Sub(f.From) > maxLogRange {
		f.From = f.To.Add(-maxLogRange)
	}
	switch f.Severity {
	case "debug", "info", "warn", "error":
	default:
		f.Severity = ""
	}
	f.Category = strings.TrimSpace(f.Category)
	f.Action = strings.TrimSpace(f.Action)
	f.Keyword = strings.TrimSpace(f.Keyword)
	f.RequestID = strings.TrimSpace(f.RequestID)
	f.BusinessID = strings.TrimSpace(f.BusinessID)
	return f
}
