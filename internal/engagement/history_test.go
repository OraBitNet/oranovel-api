package engagement

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// memHistoryStore 是 historyStore 的内存假实现（照 internal/extension 的
// memStore 先例：接口声明在生产代码，假实现只存在于 _test.go）。
type memHistoryStore struct {
	mu    sync.Mutex
	rows  map[string]UserHistory
	calls int
	failN int // 剩余需要失败的调用次数
}

func newMemHistoryStore() *memHistoryStore {
	return &memHistoryStore{rows: map[string]UserHistory{}}
}

func historyKey(userID int64, targetType string, targetID int64) string {
	return strconv.FormatInt(userID, 10) + "|" + targetType + "|" + strconv.FormatInt(targetID, 10)
}

func (m *memHistoryStore) UpsertHistory(ctx context.Context, rows []UserHistory) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.failN > 0 {
		m.failN--
		return errors.New("模拟写入失败")
	}
	for _, r := range rows {
		k := historyKey(r.UserID, r.TargetType, r.TargetID)
		if old, ok := m.rows[k]; ok && old.LastViewedAt.After(r.LastViewedAt) {
			continue // 与 SQL 的 WHERE last_viewed_at <= EXCLUDED 语义一致
		}
		m.rows[k] = r
	}
	return nil
}

func (m *memHistoryStore) ListHistory(ctx context.Context, userID int64, limit int) ([]UserHistory, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []UserHistory
	for _, r := range m.rows {
		if r.UserID == userID {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastViewedAt.After(out[j].LastViewedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *memHistoryStore) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.rows)
}

func (m *memHistoryStore) get(userID int64, targetType string, targetID int64) (UserHistory, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[historyKey(userID, targetType, targetID)]
	return r, ok
}

// memBookmarkStore 是 bookmarkStore 的内存假实现。
type memBookmarkStore struct {
	mu         sync.Mutex
	rows       map[string]UserBookmark
	markCalls  int
	resetCalls int
}

func newMemBookmarkStore() *memBookmarkStore {
	return &memBookmarkStore{rows: map[string]UserBookmark{}}
}

func bookmarkKey(userID int64, targetType string, targetID int64) string {
	return historyKey(userID, targetType, targetID)
}

func (m *memBookmarkStore) Upsert(ctx context.Context, b UserBookmark) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := bookmarkKey(b.UserID, b.TargetType, b.TargetID)
	if _, ok := m.rows[k]; ok {
		return nil
	}
	m.rows[k] = b
	return nil
}

func (m *memBookmarkStore) MoveFolder(ctx context.Context, userID int64, targetType string, targetID int64, folder string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := bookmarkKey(userID, targetType, targetID)
	b, ok := m.rows[k]
	if !ok {
		return nil
	}
	b.FolderName = folder
	m.rows[k] = b
	return nil
}

func (m *memBookmarkStore) Remove(ctx context.Context, userID int64, targetType string, targetID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, bookmarkKey(userID, targetType, targetID))
	return nil
}

func (m *memBookmarkStore) List(ctx context.Context, userID int64) ([]UserBookmark, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []UserBookmark
	for _, b := range m.rows {
		if b.UserID == userID {
			out = append(out, b)
		}
	}
	return out, nil
}

func (m *memBookmarkStore) Find(ctx context.Context, userID int64, targetType string, targetID int64) (*UserBookmark, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.rows[bookmarkKey(userID, targetType, targetID)]
	if !ok {
		return nil, nil
	}
	return &b, nil
}

func (m *memBookmarkStore) MarkUpdate(ctx context.Context, targetType string, targetID int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.markCalls++
	var n int64
	for k, b := range m.rows {
		if b.TargetType == targetType && b.TargetID == targetID && !b.HasUpdate {
			b.HasUpdate = true
			m.rows[k] = b
			n++
		}
	}
	return n, nil
}

func (m *memBookmarkStore) ResetUpdate(ctx context.Context, userID int64, targetType string, targetID, lastReadSubID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resetCalls++
	k := bookmarkKey(userID, targetType, targetID)
	b, ok := m.rows[k]
	if !ok || !b.HasUpdate {
		return nil
	}
	b.HasUpdate = false
	b.LastReadSubID = lastReadSubID
	m.rows[k] = b
	return nil
}

func (m *memBookmarkStore) get(userID int64, targetType string, targetID int64) (UserBookmark, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.rows[bookmarkKey(userID, targetType, targetID)]
	return b, ok
}

// newTestRedis 启动一个 miniredis 并返回真实 go-redis 客户端。
func newTestRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })
	return mr, rc
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestReportHistoryWritesRedisBufferOnly(t *testing.T) {
	_, rc := newTestRedis(t)
	store := newMemHistoryStore()
	svc := NewService(Options{Redis: rc, Log: testLogger(), HistoryStore: store})

	ctx := context.Background()
	if err := svc.ReportHistory(ctx, 42, HistoryInput{
		TargetType: "novel", TargetID: 1001, SubTargetID: 55,
		ProgressLabel: "第 55 章", ProgressPercent: 61,
		Metadata: HistoryMetadata{Title: "剑来", Href: "/books/1001"},
	}); err != nil {
		t.Fatalf("ReportHistory: %v", err)
	}

	// 只写 Redis：数据库此刻必须为空。
	if n := store.count(); n != 0 {
		t.Fatalf("上报后不应立即落库，实际 %d 行", n)
	}
	bufKey := historyBufPrefix + "42"
	fields, err := rc.HGetAll(ctx, bufKey).Result()
	if err != nil {
		t.Fatalf("HGETALL: %v", err)
	}
	if _, ok := fields["novel:1001"]; !ok {
		t.Fatalf("缓冲哈希缺少 novel:1001，实际 %v", fields)
	}
	if dirty, err := rc.SIsMember(ctx, historyDirtyUsers, "42").Result(); err != nil || !dirty {
		t.Fatalf("脏用户集合应包含 uid 42（err=%v）", err)
	}
	if ttl := rc.TTL(ctx, bufKey).Val(); ttl <= 0 {
		t.Fatalf("缓冲键应带过期时间，实际 %v", ttl)
	}
}

func TestFlushPersistsAndClearsBuffer(t *testing.T) {
	_, rc := newTestRedis(t)
	store := newMemHistoryStore()
	svc := NewService(Options{Redis: rc, Log: testLogger(), HistoryStore: store})
	ctx := context.Background()

	if err := svc.ReportHistory(ctx, 7, HistoryInput{TargetType: "novel", TargetID: 1, ProgressPercent: 10}); err != nil {
		t.Fatalf("ReportHistory: %v", err)
	}
	if err := svc.ReportHistory(ctx, 7, HistoryInput{TargetType: "novel", TargetID: 2, ProgressPercent: 20}); err != nil {
		t.Fatalf("ReportHistory: %v", err)
	}

	n, err := svc.Flush(ctx, 100)
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if n != 2 {
		t.Fatalf("应刷新 2 行，实际 %d", n)
	}
	if store.count() != 2 {
		t.Fatalf("落库应有 2 行，实际 %d", store.count())
	}
	bufKey := historyBufPrefix + "7"
	if left := rc.HLen(ctx, bufKey).Val(); left != 0 {
		t.Fatalf("缓冲应被清空，剩余 %d 个字段", left)
	}
	if dirty, _ := rc.SIsMember(ctx, historyDirtyUsers, "7").Result(); dirty {
		t.Fatal("脏用户集合应移除已刷新的 uid")
	}

	row, ok := store.get(7, "novel", 1)
	if !ok {
		t.Fatal("落库缺少 novel:1")
	}
	if row.ProgressPercent != 10 {
		t.Fatalf("进度百分比应为 10，实际 %d", row.ProgressPercent)
	}
	if row.LastViewedAt.IsZero() {
		t.Fatal("last_viewed_at 应由服务端写入")
	}
}

func TestFlushKeepsBufferWhenPersistFails(t *testing.T) {
	_, rc := newTestRedis(t)
	store := newMemHistoryStore()
	store.failN = 1
	svc := NewService(Options{Redis: rc, Log: testLogger(), HistoryStore: store})
	ctx := context.Background()

	if err := svc.ReportHistory(ctx, 9, HistoryInput{TargetType: "novel", TargetID: 5}); err != nil {
		t.Fatalf("ReportHistory: %v", err)
	}
	if _, err := svc.Flush(ctx, 100); err == nil {
		t.Fatal("写库失败时 Flush 应返回错误")
	}
	bufKey := historyBufPrefix + "9"
	if left := rc.HLen(ctx, bufKey).Val(); left != 1 {
		t.Fatalf("写库失败后缓冲必须原样保留，实际 %d 个字段", left)
	}
	if dirty, _ := rc.SIsMember(ctx, historyDirtyUsers, "9").Result(); !dirty {
		t.Fatal("写库失败后脏用户集合必须保留 uid")
	}

	// 下一轮重试成功。
	if _, err := svc.Flush(ctx, 100); err != nil {
		t.Fatalf("重试 Flush: %v", err)
	}
	if store.count() != 1 {
		t.Fatalf("重试后应落库 1 行，实际 %d", store.count())
	}
	if left := rc.HLen(ctx, bufKey).Val(); left != 0 {
		t.Fatalf("重试成功后缓冲应清空，实际 %d", left)
	}
}

func TestFlushPreservesConcurrentNewerWrites(t *testing.T) {
	_, rc := newTestRedis(t)
	store := newMemHistoryStore()
	svc := NewService(Options{Redis: rc, Log: testLogger(), HistoryStore: store})
	ctx := context.Background()

	bufKey := historyBufPrefix + "3"
	// 第一轮：缓冲里是旧值。
	if err := rc.HSet(ctx, bufKey, "novel:1", `{"t":"novel","id":1,"at":"2020-01-01T00:00:00Z"}`).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rc.SAdd(ctx, historyDirtyUsers, 3).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Flush(ctx, 10); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// 第二轮：冲刷后的新进度（比第一轮更新）。
	newPayload := `{"t":"novel","id":1,"sid":9,"pp":88,"at":"2031-01-01T00:00:00Z"}`
	if err := rc.HSet(ctx, bufKey, "novel:1", newPayload).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rc.SAdd(ctx, historyDirtyUsers, 3).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Flush(ctx, 10); err != nil {
		t.Fatalf("第二次 Flush: %v", err)
	}
	row, ok := store.get(3, "novel", 1)
	if !ok {
		t.Fatal("应有落库行")
	}
	// 更晚的 last_viewed_at 应覆盖旧值（WHERE last_viewed_at <= EXCLUDED 允许前进、禁止回退）。
	if row.ProgressPercent != 88 {
		t.Fatalf("较新的缓冲值应覆盖旧值，实际进度 %d", row.ProgressPercent)
	}
}

// TestFlushLuaKeepsFieldChangedDuringFlush 直接验证清理脚本的核心保证：
// 只有当字段当前值仍等于冲刷快照时才删除；冲刷期间被覆盖的新值必须保留。
func TestFlushLuaKeepsFieldChangedDuringFlush(t *testing.T) {
	_, rc := newTestRedis(t)
	ctx := context.Background()
	bufKey := historyBufPrefix + "99"

	// 模拟「冲刷期间」用户又上报了一次：哈希里同时有未变化的 A 和已变化的 B。
	if err := rc.HSet(ctx, bufKey, "A", "snapshot-a").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rc.HSet(ctx, bufKey, "B", "new-b").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rc.SAdd(ctx, historyDirtyUsers, 99).Err(); err != nil {
		t.Fatal(err)
	}

	// 快照里 B 还是旧值。
	if err := historyFlushLua.Run(ctx, rc, []string{bufKey, historyDirtyUsers},
		"99", "A", "snapshot-a", "B", "old-b").Err(); err != nil {
		t.Fatalf("Lua: %v", err)
	}

	if v, err := rc.HGet(ctx, bufKey, "A").Result(); err == nil && v != "" {
		t.Fatalf("未被覆盖的字段应被删除，实际仍为 %q", v)
	}
	if v, _ := rc.HGet(ctx, bufKey, "B").Result(); v != "new-b" {
		t.Fatalf("冲刷期间被覆盖的新值必须保留，实际 %q", v)
	}
	if dirty, _ := rc.SIsMember(ctx, historyDirtyUsers, "99").Result(); !dirty {
		t.Fatal("仍有残留字段时不能把 uid 从脏集合摘除")
	}
}

func TestFlushSkipsStaleDirtyUIDWithoutBuffer(t *testing.T) {
	_, rc := newTestRedis(t)
	store := newMemHistoryStore()
	svc := NewService(Options{Redis: rc, Log: testLogger(), HistoryStore: store})
	ctx := context.Background()

	// 模拟哈希过期但脏集合残留。
	if err := rc.SAdd(ctx, historyDirtyUsers, 123).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Flush(ctx, 10); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if dirty, _ := rc.SIsMember(ctx, historyDirtyUsers, "123").Result(); dirty {
		t.Fatal("缓冲已过期的 uid 应从脏集合摘除，避免每 30 秒空转")
	}
}

func TestReportHistoryRequiresRedisBuffer(t *testing.T) {
	store := newMemHistoryStore()
	svc := NewService(Options{Log: testLogger(), HistoryStore: store})

	if err := svc.ReportHistory(context.Background(), 11, HistoryInput{
		TargetType: "article", TargetID: 77, ProgressPercent: 33,
	}); err == nil {
		t.Fatal("Redis 不可用时应拒绝写入，避免绕过缓冲路径")
	}
	if store.count() != 0 {
		t.Fatalf("Redis 不可用时不应直写数据库，实际 %d 行", store.count())
	}
	if _, err := svc.Flush(context.Background(), 10); err != nil {
		t.Fatalf("无 Redis 时 Flush 应为空操作: %v", err)
	}
}

func TestReportHistoryResetsRedDotWhenReachedLatest(t *testing.T) {
	_, rc := newTestRedis(t)
	hstore := newMemHistoryStore()
	bstore := newMemBookmarkStore()
	svc := NewService(Options{Redis: rc, Log: testLogger(), HistoryStore: hstore, BookmarkStore: bstore})
	ctx := context.Background()

	if err := svc.AddBookmark(ctx, 5, "novel", 88, ""); err != nil {
		t.Fatalf("AddBookmark: %v", err)
	}
	if _, err := bstore.MarkUpdate(ctx, "novel", 88); err != nil {
		t.Fatalf("MarkUpdate: %v", err)
	}
	if b, _ := bstore.get(5, "novel", 88); !b.HasUpdate {
		t.Fatal("红点应已点亮")
	}

	if err := svc.ReportHistory(ctx, 5, HistoryInput{
		TargetType: "novel", TargetID: 88, SubTargetID: 120, ReachedLatest: true,
	}); err != nil {
		t.Fatalf("ReportHistory: %v", err)
	}
	b, _ := bstore.get(5, "novel", 88)
	if b.HasUpdate {
		t.Fatal("读到最新章后红点应熄灭")
	}
	if b.LastReadSubID != 120 {
		t.Fatalf("应记录已读到的最新章 id，实际 %d", b.LastReadSubID)
	}
	if bstore.resetCalls != 1 {
		t.Fatalf("应只调用一次 ResetUpdate，实际 %d", bstore.resetCalls)
	}
}

func TestListHistoryMergesBufferOverPersisted(t *testing.T) {
	_, rc := newTestRedis(t)
	store := newMemHistoryStore()
	svc := NewService(Options{Redis: rc, Log: testLogger(), HistoryStore: store})
	ctx := context.Background()

	// 已落库的旧进度。
	old := time.Now().Add(-2 * time.Hour)
	if err := store.UpsertHistory(ctx, []UserHistory{{
		UserID: 21, TargetType: "novel", TargetID: 5, ProgressPercent: 10, LastViewedAt: old,
	}}); err != nil {
		t.Fatal(err)
	}
	// 缓冲里的新进度（尚未落库）。
	if err := svc.ReportHistory(ctx, 21, HistoryInput{
		TargetType: "novel", TargetID: 5, SubTargetID: 77, ProgressPercent: 90,
	}); err != nil {
		t.Fatal(err)
	}

	rows, err := svc.ListHistory(ctx, 21, 10)
	if err != nil {
		t.Fatalf("ListHistory: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("同一目标应合并为 1 行，实际 %d", len(rows))
	}
	if rows[0].ProgressPercent != 90 {
		t.Fatalf("应以缓冲中的新值为准，实际进度 %d", rows[0].ProgressPercent)
	}
}

func TestReportHistoryValidation(t *testing.T) {
	svc := NewService(Options{Log: testLogger(), HistoryStore: newMemHistoryStore()})
	ctx := context.Background()
	if err := svc.ReportHistory(ctx, 0, HistoryInput{TargetType: "novel", TargetID: 1}); err == nil {
		t.Fatal("未登录应拒绝")
	}
	if err := svc.ReportHistory(ctx, 1, HistoryInput{TargetType: "unknown", TargetID: 1}); err == nil {
		t.Fatal("非法类型应拒绝")
	}
	if err := svc.ReportHistory(ctx, 1, HistoryInput{TargetType: "novel", TargetID: 0}); err == nil {
		t.Fatal("非法目标 id 应拒绝")
	}
	// 进度越界被夹取到 [0,100]。
	store := newMemHistoryStore()
	_, rc := newTestRedis(t)
	svc2 := NewService(Options{Redis: rc, Log: testLogger(), HistoryStore: store})
	if err := svc2.ReportHistory(ctx, 1, HistoryInput{TargetType: "novel", TargetID: 1, ProgressPercent: 250}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc2.Flush(ctx, 10); err != nil {
		t.Fatal(err)
	}
	row, ok := store.get(1, "novel", 1)
	if !ok || row.ProgressPercent != 100 {
		t.Fatalf("进度应被夹取到 100，实际 %+v", row)
	}
}

// TestConcurrentReportAndFlush 在 -race 下验证并发上报 + 并发冲刷不丢数据。
func TestConcurrentReportAndFlush(t *testing.T) {
	_, rc := newTestRedis(t)
	store := newMemHistoryStore()
	svc := NewService(Options{Redis: rc, Log: testLogger(), HistoryStore: store})
	ctx := context.Background()

	const users = 8
	const perUser = 25
	var wg sync.WaitGroup
	for u := 1; u <= users; u++ {
		uid := int64(u)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 1; i <= perUser; i++ {
				_ = svc.ReportHistory(ctx, uid, HistoryInput{
					TargetType: "novel", TargetID: int64(i), ProgressPercent: 50,
				})
			}
		}()
	}
	// 同时冲刷，模拟 Worker 每 30 秒的批量任务。
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 10; i++ {
			_, _ = svc.Flush(ctx, 1000)
			time.Sleep(time.Millisecond)
		}
	}()
	wg.Wait()
	<-done

	// 最终再冲一次，确保全部落库。
	if _, err := svc.Flush(ctx, 1000); err != nil {
		t.Fatalf("最终 Flush: %v", err)
	}
	if got, want := store.count(), users*perUser; got != want {
		t.Fatalf("并发上报后应落库 %d 行，实际 %d", want, got)
	}
}
