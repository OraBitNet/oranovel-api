// Package search 提供 MeiliSearch 适配。
//
// 设计目标：站内搜索在「未配置 MeiliSearch」时必须照常工作——此时 Indexer 为 nil，
// 调用方回落 PostgreSQL 全文检索。配置后由索引器写入文档，查询走 MeiliSearch。
//
// 模块边界：只认「索引名 + 文档」，不了解 forum 的表结构。
// 文档结构由调用方（modules / handlers）构造，索引器只负责 upsert/delete/query。
package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/meilisearch/meilisearch-go"
)

// 索引名常量。
const (
	IndexForumTopics = "forum_topics"
	IndexServices    = "services" // V4 服务商品目录
)

// Settings 是 MeiliSearch 连接配置。
type Settings struct {
	Enabled bool
	Host    string
	APIKey  string
	// IndexPrefix 允许多站点共用一个 MeiliSearch 实例（例如 site1_forum_topics）。
	IndexPrefix string
}

// Configured 判断配置是否可用。
func (s Settings) Configured() bool {
	return s.Enabled && strings.TrimSpace(s.Host) != ""
}

// Document 是被索引的一条记录。ID 必须是稳定字符串。
type Document map[string]any

// Service 索引服务。未配置时所有方法安全降级（Available 返回 false）。
type Service struct {
	log      *slog.Logger
	settings func(ctx context.Context) Settings

	mu     sync.Mutex
	client meilisearch.ServiceManager
	sig    string // 当前客户端对应的 host|key|prefix，配置变化时重建
}

// New 构造索引服务。settings 每次调用读取，后台改配置后生效。
func New(log *slog.Logger, settings func(ctx context.Context) Settings) *Service {
	if log == nil {
		log = slog.Default()
	}
	if settings == nil {
		settings = func(context.Context) Settings { return Settings{} }
	}
	return &Service{log: log, settings: settings}
}

// Available 报告当前是否可访问 MeiliSearch。
func (s *Service) Available(ctx context.Context) bool {
	return s != nil && s.manager(ctx) != nil
}

// Enabled 报告是否配置了 MeiliSearch（不发起网络请求）。
//
// 与 Available 的区别：Enabled 回答「本应使用 MeiliSearch 吗」，
// 由后台组件状态据此区分「未配置」与「配置了但连不上」。
func (s *Service) Enabled(ctx context.Context) bool {
	return s != nil && s.settings(ctx).Configured()
}

// Endpoint 返回配置的 MeiliSearch 地址与索引前缀，供后台展示目标。
// 不含 API Key。
func (s *Service) Endpoint(ctx context.Context) (host, prefix string) {
	if s == nil {
		return "", ""
	}
	st := s.settings(ctx)
	return strings.TrimRight(strings.TrimSpace(st.Host), "/"), st.IndexPrefix
}

// Status 做一次主动健康探测。未配置时 returned Configured=false，调用方应
// 提示搜索走 PostgreSQL 回落，而不是报错。
//
// latency 是 /health 的往返耗时；err 非空表示配置了但探测失败。
func (s *Service) Status(ctx context.Context) (configured bool, latency time.Duration, err error) {
	if s == nil {
		return false, 0, nil
	}
	mgr := s.manager(ctx)
	if mgr == nil {
		return false, 0, nil
	}
	start := time.Now()
	health, err := mgr.Health(ctx)
	latency = time.Since(start)
	if err != nil {
		return true, latency, fmt.Errorf("search: MeiliSearch 健康检查失败: %w", err)
	}
	if health == nil || health.Status != "available" {
		return true, latency, fmt.Errorf("search: MeiliSearch 报告状态 %q", healthStatus(health))
	}
	return true, latency, nil
}

func healthStatus(h *meilisearch.Health) string {
	if h == nil {
		return ""
	}
	return h.Status
}

// manager 返回与当前配置匹配的客户端；配置变化时重建。
func (s *Service) manager(ctx context.Context) meilisearch.ServiceManager {
	if s == nil {
		return nil
	}
	st := s.settings(ctx)
	if !st.Configured() {
		return nil
	}
	sig := st.Host + "|" + st.APIKey + "|" + st.IndexPrefix
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil && s.sig == sig {
		return s.client
	}
	s.client = meilisearch.New(st.Host, meilisearch.WithAPIKey(st.APIKey))
	s.sig = sig
	return s.client
}

// indexName 拼接索引前缀。
func (s *Service) indexName(ctx context.Context, name string) string {
	st := s.settings(ctx)
	if st.IndexPrefix == "" {
		return name
	}
	return st.IndexPrefix + "_" + name
}

// EnsureIndexes 创建索引并配置可搜索/可过滤字段。幂等。
//
// 在 worker 启动或后台保存搜索设置后调用。
func (s *Service) EnsureIndexes(ctx context.Context) error {
	mgr := s.manager(ctx)
	if mgr == nil {
		return nil
	}
	indexes := []struct {
		name       string
		searchable []string
		filterable []string
		sortable   []string
	}{
		{
			name:       IndexForumTopics,
			searchable: []string{"title", "excerpt", "content", "author_name", "plate_name", "tags"},
			filterable: []string{"plate_id", "type", "status", "user_id"},
			sortable:   []string{"created_at_ts", "last_reply_ts", "reply_count", "view_count"},
		},
		{
			name:       IndexServices,
			searchable: []string{"title", "summary", "description", "provider_name", "category_name"},
			filterable: []string{"status", "category_id", "provider_id", "pricing_mode"},
			sortable:   []string{"created_at_ts", "order_count", "rating"},
		},
	}
	for _, ix := range indexes {
		name := s.indexName(ctx, ix.name)
		if _, err := mgr.GetIndex(ctx, name); err != nil {
			if _, err := mgr.CreateIndex(ctx, &meilisearch.IndexConfig{Uid: name, PrimaryKey: "id"}); err != nil {
				return fmt.Errorf("search: 创建索引 %s 失败: %w", name, err)
			}
		}
		idx := mgr.Index(name)
		if _, err := idx.UpdateSettings(ctx, &meilisearch.Settings{
			SearchableAttributes: ix.searchable,
			FilterableAttributes: ix.filterable,
			SortableAttributes:   ix.sortable,
		}); err != nil {
			return fmt.Errorf("search: 配置索引 %s 失败: %w", name, err)
		}
	}
	s.log.Info("MeiliSearch 索引已就绪")
	return nil
}

// Upsert 写入或更新文档。未配置时静默跳过。
func (s *Service) Upsert(ctx context.Context, index string, docs ...Document) error {
	mgr := s.manager(ctx)
	if mgr == nil || len(docs) == 0 {
		return nil
	}
	task, err := mgr.Index(s.indexName(ctx, index)).AddDocuments(ctx, docs, nil)
	if err != nil {
		return fmt.Errorf("search: 写入 %s 失败: %w", index, err)
	}
	// AddDocuments 是异步任务；这里不阻塞业务，只在超时前尽力等待。
	s.waitTask(ctx, task)
	return nil
}

// Delete 删除文档。未配置时静默跳过。
func (s *Service) Delete(ctx context.Context, index string, ids ...string) error {
	mgr := s.manager(ctx)
	if mgr == nil || len(ids) == 0 {
		return nil
	}
	task, err := mgr.Index(s.indexName(ctx, index)).DeleteDocuments(ctx, ids, nil)
	if err != nil {
		return fmt.Errorf("search: 删除 %s 文档失败: %w", index, err)
	}
	s.waitTask(ctx, task)
	return nil
}

// Clear 清空索引（重建索引前调用）。
func (s *Service) Clear(ctx context.Context, index string) error {
	mgr := s.manager(ctx)
	if mgr == nil {
		return nil
	}
	task, err := mgr.Index(s.indexName(ctx, index)).DeleteAllDocuments(ctx, nil)
	if err != nil {
		return fmt.Errorf("search: 清空 %s 失败: %w", index, err)
	}
	s.waitTask(ctx, task)
	return nil
}

// Result 一次查询结果。
type Result struct {
	IDs       []int64
	Total     int64
	Available bool // false 表示未配置，调用方需回落 SQL 搜索
}

// Query 执行一次搜索。filter 是 MeiliSearch 过滤表达式（例如 "status = published"）。
func (s *Service) Query(ctx context.Context, index, keyword string, filter string, sort []string, offset, limit int) (*Result, error) {
	mgr := s.manager(ctx)
	if mgr == nil {
		return &Result{Available: false}, nil
	}
	req := &meilisearch.SearchRequest{
		Offset: int64(offset),
		Limit:  int64(limit),
	}
	if filter != "" {
		req.Filter = filter
	}
	if len(sort) > 0 {
		req.Sort = sort
	}
	resp, err := mgr.Index(s.indexName(ctx, index)).Search(ctx, keyword, req)
	if err != nil {
		return nil, fmt.Errorf("search: 查询 %s 失败: %w", index, err)
	}
	out := &Result{Available: true}
	for _, hit := range resp.Hits {
		// meilisearch.Hit 的 value 是 json.RawMessage，需要先解码。
		raw, ok := hit["id"]
		if !ok {
			continue
		}
		var id any
		if err := json.Unmarshal(raw, &id); err != nil {
			continue
		}
		if v, ok := toInt64(id); ok && v > 0 {
			out.IDs = append(out.IDs, v)
		}
	}
	out.Total = resp.EstimatedTotalHits
	if out.Total == 0 && len(out.IDs) > 0 {
		out.Total = int64(len(out.IDs))
	}
	return out, nil
}

// waitTask 尽力等待异步任务完成，超时不报错（索引最终一致即可）。
func (s *Service) waitTask(ctx context.Context, task *meilisearch.TaskInfo) {
	if task == nil {
		return
	}
	mgr := s.manager(ctx)
	if mgr == nil {
		return
	}
	// 允许调用方取消；单次任务最多等 5 秒。
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := mgr.WaitForTask(waitCtx, task.TaskUID, 100*time.Millisecond)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		s.log.Debug("等待索引任务失败（忽略，最终一致）", "uid", task.TaskUID, "err", err)
	}
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	case string:
		var out int64
		if _, err := fmt.Sscan(n, &out); err == nil {
			return out, true
		}
	}
	return 0, false
}

// PlainText 去标签并压缩空白，供索引文档的正文字段使用。
//
// 索引只需要可检索的纯文本，不需要保留 HTML。
func PlainText(htmlText string) string {
	var b strings.Builder
	inTag := false
	lastSpace := true
	for _, r := range htmlText {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		case inTag:
			// 跳过标签内部
		case r == ' ' || r == '\n' || r == '\t' || r == '\r':
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		default:
			b.WriteRune(r)
			lastSpace = false
		}
	}
	return strings.TrimSpace(b.String())
}
