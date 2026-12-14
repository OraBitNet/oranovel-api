// Package ops 提供系统运维中心的可观测性核心：进程日志环形缓冲、
// HTTP/数据库/Redis/队列指标采集、日志查询与清理。
//
// 依赖方向：本包只依赖标准库与基础设施客户端（gin/redis/asynq/gorm），
// 绝不 import 任何业务域包（novel、ledger、payment…），避免循环依赖。
package ops

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// RingEntry 是内存环中的一条进程日志。
type RingEntry struct {
	// Seq 是进程内单调递增序号，用于稳定排序与详情定位。
	Seq       int64          `json:"seq"`
	Time      time.Time      `json:"time"`
	Level     string         `json:"level"`
	Message   string         `json:"message"`
	RequestID string         `json:"request_id,omitempty"`
	Attrs     map[string]any `json:"attrs,omitempty"`
}

// MaxRingCapacity 是内存环的容量上限，避免误配把进程内存吃光。
const MaxRingCapacity = 200_000

// Ring 是固定容量的进程日志缓冲。
//
// 它实现 slog.Handler：包装一个真实 handler（通常是 stdout JSON），
// 在把记录交给下游之前先复制一份到内存环。这样 stdout 日志格式完全不变，
// 后台页面也能读到最近的进程日志。
//
// 并发模型：写来自任意 goroutine，读来自 HTTP handler；用 RWMutex 保护。
// 容量满时覆盖最旧记录（环形语义），而不是丢弃新记录。
type Ring struct {
	mu     sync.RWMutex
	items  []RingEntry
	size   int  // 容量
	next   int  // 下一个写入位置
	full   bool // 是否已绕回（决定迭代起点）
	seq    atomic.Int64
	minLvl *slog.LevelVar
}

// NewRing 构造容量为 size 的内存环。size <= 0 时取默认 5000。
func NewRing(size int) *Ring {
	if size <= 0 {
		size = 5000
	}
	if size > MaxRingCapacity {
		size = MaxRingCapacity
	}
	r := &Ring{items: make([]RingEntry, size), size: size}
	r.minLvl = new(slog.LevelVar)
	r.minLvl.Set(slog.LevelInfo)
	return r
}

// Capacity 返回环容量。
func (r *Ring) Capacity() int {
	if r == nil {
		return 0
	}
	return r.size
}

// SetLevel 调整记录阈值。默认 Info。
func (r *Ring) SetLevel(l slog.Level) {
	if r == nil {
		return
	}
	r.minLvl.Set(l)
}

// Level 返回当前记录阈值。
func (r *Ring) Level() slog.Level {
	if r == nil {
		return slog.LevelInfo
	}
	return r.minLvl.Level()
}

// Enabled 实现 slog.Handler。
func (r *Ring) Enabled(_ context.Context, l slog.Level) bool {
	if r == nil {
		return false
	}
	return l >= r.minLvl.Level()
}

// Handle 实现 slog.Handler：复制记录属性并写入环形缓冲。
func (r *Ring) Handle(_ context.Context, rec slog.Record) error {
	if r == nil {
		return nil
	}
	attrs := map[string]any{}
	requestID := ""
	rec.Attrs(func(a slog.Attr) bool {
		v := a.Value.Resolve()
		key := a.Key
		if key == "request_id" {
			requestID = v.String()
			return true
		}
		attrs[key] = attrValue(v)
		return true
	})

	entry := RingEntry{
		Seq:       r.seq.Add(1),
		Time:      rec.Time,
		Level:     levelString(rec.Level),
		Message:   rec.Message,
		RequestID: requestID,
		Attrs:     attrs,
	}
	if len(attrs) == 0 {
		entry.Attrs = nil
	}

	r.mu.Lock()
	r.items[r.next] = entry
	r.next++
	if r.next >= r.size {
		r.next = 0
		r.full = true
	}
	r.mu.Unlock()
	return nil
}

// WithAttrs 实现 slog.Handler。环本身不保留 logger 派生的属性，
// 返回带前缀包装器，保证子 logger 的预置属性也会落到记录里。
func (r *Ring) WithAttrs(attrs []slog.Attr) slog.Handler {
	if r == nil || len(attrs) == 0 {
		return r
	}
	return &ringWithAttrs{ring: r, attrs: attrs}
}

// WithGroup 实现 slog.Handler。
func (r *Ring) WithGroup(name string) slog.Handler {
	if r == nil || name == "" {
		return r
	}
	return &ringWithGroup{ring: r, group: name}
}

type ringWithAttrs struct {
	ring  *Ring
	attrs []slog.Attr
}

func (h *ringWithAttrs) Enabled(ctx context.Context, l slog.Level) bool {
	return h.ring.Enabled(ctx, l)
}

func (h *ringWithAttrs) Handle(ctx context.Context, rec slog.Record) error {
	// 把预置属性追加到记录的尾部，再统一交给环处理。
	merged := slog.NewRecord(rec.Time, rec.Level, rec.Message, rec.PC)
	merged.AddAttrs(h.attrs...)
	rec.Attrs(func(a slog.Attr) bool {
		merged.AddAttrs(a)
		return true
	})
	return h.ring.Handle(ctx, merged)
}

func (h *ringWithAttrs) WithAttrs(attrs []slog.Attr) slog.Handler {
	all := make([]slog.Attr, 0, len(h.attrs)+len(attrs))
	all = append(all, h.attrs...)
	all = append(all, attrs...)
	return &ringWithAttrs{ring: h.ring, attrs: all}
}

func (h *ringWithAttrs) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &ringWithGroup{ring: h.ring, group: name, attrs: h.attrs}
}

type ringWithGroup struct {
	ring  *Ring
	group string
	attrs []slog.Attr
}

func (h *ringWithGroup) Enabled(ctx context.Context, l slog.Level) bool {
	return h.ring.Enabled(ctx, l)
}

func (h *ringWithGroup) Handle(ctx context.Context, rec slog.Record) error {
	// 分组语义对扁平展示没有意义，这里降级为「保留属性、忽略分组名」，
	// 避免在页面详情里出现不必要的嵌套层级。
	return h.ring.Handle(ctx, rec)
}

func (h *ringWithGroup) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &ringWithAttrs{ring: h.ring, attrs: append(append([]slog.Attr{}, h.attrs...), attrs...)}
}

func (h *ringWithGroup) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return h
}

// MultiHandler 把一个 slog 记录同时交给多个 handler（stdout + ring）。
type MultiHandler struct {
	handlers []slog.Handler
}

// NewMultiHandler 组合多个 handler。nil 项会被忽略。
func NewMultiHandler(handlers ...slog.Handler) slog.Handler {
	out := make([]slog.Handler, 0, len(handlers))
	for _, h := range handlers {
		if h != nil {
			out = append(out, h)
		}
	}
	return &MultiHandler{handlers: out}
}

func (m *MultiHandler) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range m.handlers {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (m *MultiHandler) Handle(ctx context.Context, rec slog.Record) error {
	var firstErr error
	for _, h := range m.handlers {
		if !h.Enabled(ctx, rec.Level) {
			continue
		}
		if err := h.Handle(ctx, rec.Clone()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (m *MultiHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := make([]slog.Handler, 0, len(m.handlers))
	for _, h := range m.handlers {
		next = append(next, h.WithAttrs(attrs))
	}
	return &MultiHandler{handlers: next}
}

func (m *MultiHandler) WithGroup(name string) slog.Handler {
	next := make([]slog.Handler, 0, len(m.handlers))
	for _, h := range m.handlers {
		next = append(next, h.WithGroup(name))
	}
	return &MultiHandler{handlers: next}
}

// RingQuery 是内存环的查询条件。
type RingQuery struct {
	Level     string
	Keyword   string
	RequestID string
	From      time.Time
	To        time.Time
	Offset    int
	Limit     int
}

// Query 返回符合条件的记录（时间倒序）与匹配总数。
func (r *Ring) Query(q RingQuery) ([]RingEntry, int) {
	if r == nil {
		return nil, 0
	}
	r.mu.RLock()
	snapshot := make([]RingEntry, 0, r.countLocked())
	// 从最旧到最新遍历，再逆序返回，保证同毫秒记录的相对顺序稳定。
	start := 0
	if r.full {
		start = r.next
	}
	n := r.countLocked()
	for i := 0; i < n; i++ {
		idx := (start + i) % r.size
		snapshot = append(snapshot, r.items[idx])
	}
	r.mu.RUnlock()

	minLevel := parseLevel(q.Level)
	matched := make([]RingEntry, 0, len(snapshot))
	for _, e := range snapshot {
		if q.Level != "" && parseLevel(e.Level) < minLevel {
			continue
		}
		if q.RequestID != "" && e.RequestID != q.RequestID {
			continue
		}
		if !q.From.IsZero() && e.Time.Before(q.From) {
			continue
		}
		if !q.To.IsZero() && e.Time.After(q.To) {
			continue
		}
		if q.Keyword != "" && !ringEntryContains(e, q.Keyword) {
			continue
		}
		matched = append(matched, e)
	}

	total := len(matched)
	// 逆序：新记录在前。
	for i, j := 0, total-1; i < j; i, j = i+1, j-1 {
		matched[i], matched[j] = matched[j], matched[i]
	}

	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	if offset >= len(matched) {
		return []RingEntry{}, total
	}
	matched = matched[offset:]
	if q.Limit > 0 && len(matched) > q.Limit {
		matched = matched[:q.Limit]
	}
	return matched, total
}

// Get 按 seq 读取单条记录。
func (r *Ring) Get(seq int64) (RingEntry, bool) {
	if r == nil {
		return RingEntry{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := r.countLocked()
	start := 0
	if r.full {
		start = r.next
	}
	for i := 0; i < n; i++ {
		e := r.items[(start+i)%r.size]
		if e.Seq == seq {
			return e, true
		}
	}
	return RingEntry{}, false
}

// LevelCounts 返回各等级计数（用于统计卡）。
func (r *Ring) LevelCounts() map[string]int {
	out := map[string]int{"debug": 0, "info": 0, "warn": 0, "error": 0}
	if r == nil {
		return out
	}
	r.mu.RLock()
	n := r.countLocked()
	start := 0
	if r.full {
		start = r.next
	}
	for i := 0; i < n; i++ {
		e := r.items[(start+i)%r.size]
		out[e.Level]++
	}
	r.mu.RUnlock()
	return out
}

// Len 返回当前已写入的记录数（不超过容量）。
func (r *Ring) Len() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.countLocked()
}

func (r *Ring) countLocked() int {
	if r.full {
		return r.size
	}
	return r.next
}

func ringEntryContains(e RingEntry, kw string) bool {
	if containsFold(e.Message, kw) || containsFold(e.Level, kw) || containsFold(e.RequestID, kw) {
		return true
	}
	for k, v := range e.Attrs {
		if containsFold(k, kw) {
			return true
		}
		if s, ok := v.(string); ok && containsFold(s, kw) {
			return true
		}
	}
	return false
}

func containsFold(haystack, needle string) bool {
	if needle == "" {
		return true
	}
	return len(haystack) >= len(needle) && indexFold(haystack, needle) >= 0
}

// indexFold 是不依赖 strings.ToLower 分配的最简大小写不敏感子串查找。
func indexFold(s, sub string) int {
	n, m := len(s), len(sub)
	if m == 0 {
		return 0
	}
	if m > n {
		return -1
	}
	for i := 0; i+m <= n; i++ {
		ok := true
		for j := 0; j < m; j++ {
			if lowerASCII(s[i+j]) != lowerASCII(sub[j]) {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func levelString(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "error"
	case l >= slog.LevelWarn:
		return "warn"
	case l >= slog.LevelInfo:
		return "info"
	default:
		return "debug"
	}
}

func parseLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// attrValue 把 slog.Value 归一成可 JSON 序列化的基础类型。
func attrValue(v slog.Value) any {
	switch v.Kind() {
	case slog.KindString:
		return v.String()
	case slog.KindInt64:
		return v.Int64()
	case slog.KindUint64:
		u := v.Uint64()
		if u > 1<<62 {
			return strconv.FormatUint(u, 10)
		}
		return int64(u)
	case slog.KindFloat64:
		return v.Float64()
	case slog.KindBool:
		return v.Bool()
	case slog.KindDuration:
		return v.Duration().String()
	case slog.KindTime:
		return v.Time().Format(time.RFC3339Nano)
	case slog.KindGroup:
		group := map[string]any{}
		for _, a := range v.Group() {
			group[a.Key] = attrValue(a.Value.Resolve())
		}
		return group
	default:
		return v.String()
	}
}
