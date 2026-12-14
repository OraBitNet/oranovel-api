package engagement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// Redis 键约定（阶段 4 计划书指定）。
const (
	historyBufPrefix  = "engagement:history:buf:"
	historyDirtyUsers = "engagement:history:dirty_users"
	historyBufTTL     = 7 * 24 * time.Hour
)

// historyFlushLua 在 PG 写入成功后清理缓冲：
//
//	ARGV[1]     = uid
//	ARGV[2..]   = field, value 交替（冲刷时的快照）
//
// 只有当当前值仍等于快照值时才 HDEL —— 冲刷期间新上报的记录会被保留，
// 不会被本轮误删。全部删空后再把 uid 从脏集合里摘掉。
//
// 不用 RENAME 快照键：RENAME 之后 PG 写入失败会丢数据；多 worker 并发时
// 固定快照键会互相覆盖；键不存在时 RENAME 直接报 redis.Nil。
var historyFlushLua = redis.NewScript(`
local key = KEYS[1]
local dirty = KEYS[2]
local uid = ARGV[1]
for i = 2, #ARGV, 2 do
  local f = ARGV[i]
  if redis.call('HGET', key, f) == ARGV[i+1] then
    redis.call('HDEL', key, f)
  end
end
if redis.call('HLEN', key) == 0 then
  redis.call('SREM', dirty, uid)
end
return 1
`)

// HistoryInput 是历史足迹上报入参。
type HistoryInput struct {
	TargetType      string
	TargetID        int64
	SubTargetID     int64
	ProgressLabel   string
	ProgressPercent int16
	Metadata        HistoryMetadata
	// ReachedLatest 为 true 表示用户已读到最新章/集，需要同步熄灭追更红点。
	ReachedLatest bool
}

// RecordHistory implements sdk.EngagementService's compact write path.
func (s *Service) RecordHistory(ctx context.Context, userID int64, targetType string, targetID, subTargetID int64, label string, percent int) error {
	return s.ReportHistory(ctx, userID, HistoryInput{
		TargetType: targetType, TargetID: targetID, SubTargetID: subTargetID,
		ProgressLabel: label, ProgressPercent: int16(percent),
	})
}

// ReportHistory 记录一次浏览/阅读。高并发路径只写 Redis，由 Worker 批量落库。
func (s *Service) ReportHistory(ctx context.Context, userID int64, in HistoryInput) error {
	if userID <= 0 {
		return httpx.Unauthorized("请先登录")
	}
	if !ValidTargetType(in.TargetType) {
		return httpx.BadRequest("invalid_target_type", "不支持的足迹类型")
	}
	if in.TargetID <= 0 {
		return httpx.BadRequest("invalid_target_id", "目标 id 无效")
	}
	pct := in.ProgressPercent
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	meta, err := json.Marshal(in.Metadata)
	if err != nil {
		return httpx.BadRequest("invalid_metadata", "元数据格式错误")
	}
	// 服务端时间戳：客户端时钟偏移（尤其是未来时间）会让条目永久霸占
	// 「继续阅读」首位，因此一律以服务端为准。
	row := UserHistory{
		UserID:          userID,
		TargetType:      in.TargetType,
		TargetID:        in.TargetID,
		SubTargetID:     in.SubTargetID,
		ProgressLabel:   in.ProgressLabel,
		ProgressPercent: pct,
		Metadata:        meta,
		LastViewedAt:    time.Now(),
	}

	if err := s.bufferHistory(ctx, row); err != nil {
		return err
	}
	// 读到最新章时熄灭红点（稳态是空操作：WHERE has_update = TRUE）。
	if in.ReachedLatest && s.bookmarks != nil {
		if err := s.bookmarks.ResetUpdate(ctx, userID, in.TargetType, in.TargetID, in.SubTargetID); err != nil {
			s.log.Warn("复位追更红点失败", "user_id", userID, "target", in.TargetType, "err", err)
		}
	}
	return nil
}

// bufferHistory 先写 Redis Hash，由定时任务批量落库。
func (s *Service) bufferHistory(ctx context.Context, row UserHistory) error {
	if s.history == nil {
		return httpx.Internal("历史足迹存储不可用")
	}
	if s.redis == nil {
		return httpx.Internal("历史足迹 Redis 缓冲不可用")
	}
	key := historyBufPrefix + strconv.FormatInt(row.UserID, 10)
	field := row.TargetType + ":" + strconv.FormatInt(row.TargetID, 10)
	payload, err := json.Marshal(bufferedHistory{
		TargetType:      row.TargetType,
		TargetID:        row.TargetID,
		SubTargetID:     row.SubTargetID,
		ProgressLabel:   row.ProgressLabel,
		ProgressPercent: row.ProgressPercent,
		Metadata:        row.Metadata,
		LastViewedAt:    row.LastViewedAt.UTC(),
	})
	if err != nil {
		return err
	}
	// TxPipeline 保证 HSET + SADD + EXPIRE 要么都生效要么都不生效：
	// 漏掉 SADD 会让这个哈希永远不被 Worker 发现，数据静默滞留。
	pipe := s.redis.TxPipeline()
	pipe.HSet(ctx, key, field, payload)
	pipe.SAdd(ctx, historyDirtyUsers, row.UserID)
	pipe.Expire(ctx, key, historyBufTTL)
	_, err = pipe.Exec(ctx)
	return err
}

// bufferedHistory 是 Redis 哈希里保存的紧凑载荷。
type bufferedHistory struct {
	TargetType      string          `json:"t"`
	TargetID        int64           `json:"id"`
	SubTargetID     int64           `json:"sid"`
	ProgressLabel   string          `json:"pl"`
	ProgressPercent int16           `json:"pp"`
	Metadata        json.RawMessage `json:"m"`
	LastViewedAt    time.Time       `json:"at"`
}

// Flush 把 Redis 缓冲批量刷入 PostgreSQL。供 Asynq 每 30 秒调用。
//
// 语义是 at-least-once：PG 写失败时保留缓冲原样、返回错误让下一轮重试；
// 成功后再用 Lua 比较后删除。最坏情况（进程在两次 Redis 调用之间崩溃）
// 只是重复 upsert 同一行，被 ON CONFLICT 吸收。
func (s *Service) Flush(ctx context.Context, limit int) (int, error) {
	if s.redis == nil || s.history == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = 500
	}
	uids, err := s.scanDirtyUsers(ctx, limit)
	if err != nil {
		return 0, err
	}
	flushed := 0
	var firstErr error
	for _, uid := range uids {
		n, err := s.flushUser(ctx, uid)
		flushed += n
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			s.log.Warn("刷新历史足迹缓冲失败", "user_id", uid, "err", err)
		}
	}
	return flushed, firstErr
}

// scanDirtyUsers 用 SSCAN 分批读取脏用户，避免 SMEMBERS 在大集合上阻塞 Redis。
func (s *Service) scanDirtyUsers(ctx context.Context, limit int) ([]int64, error) {
	out := make([]int64, 0, limit)
	var cursor uint64
	for {
		vals, next, err := s.redis.SScan(ctx, historyDirtyUsers, cursor, "", 200).Result()
		if err != nil {
			if errors.Is(err, redis.Nil) {
				return out, nil
			}
			return out, err
		}
		for _, v := range vals {
			uid, err := strconv.ParseInt(v, 10, 64)
			if err != nil || uid <= 0 {
				continue
			}
			out = append(out, uid)
			if len(out) >= limit {
				return out, nil
			}
		}
		cursor = next
		if cursor == 0 {
			return out, nil
		}
	}
}

// flushUser 刷新单个用户：HGETALL → upsert → Lua 比较后清理。
func (s *Service) flushUser(ctx context.Context, uid int64) (int, error) {
	key := historyBufPrefix + strconv.FormatInt(uid, 10)
	fields, err := s.redis.HGetAll(ctx, key).Result()
	if err != nil {
		return 0, err
	}
	if len(fields) == 0 {
		// 哈希已过期但脏集合还留着 uid：直接摘除，避免每 30 秒空转。
		return 0, s.redis.SRem(ctx, historyDirtyUsers, uid).Err()
	}

	names := make([]string, 0, len(fields))
	for f := range fields {
		names = append(names, f)
	}
	sort.Strings(names) // 稳定顺序，便于日志与测试断言

	rows := make([]UserHistory, 0, len(names))
	luaArgs := make([]any, 0, 1+len(names)*2)
	luaArgs = append(luaArgs, uid)
	for _, f := range names {
		var b bufferedHistory
		if err := json.Unmarshal([]byte(fields[f]), &b); err != nil {
			// 脏数据：记录后丢弃这一条，否则它会永久卡住该用户的所有缓冲。
			s.log.Warn("历史足迹缓冲载荷损坏，已丢弃", "user_id", uid, "field", f, "err", err)
			luaArgs = append(luaArgs, f, fields[f])
			continue
		}
		rows = append(rows, UserHistory{
			UserID:          uid,
			TargetType:      b.TargetType,
			TargetID:        b.TargetID,
			SubTargetID:     b.SubTargetID,
			ProgressLabel:   b.ProgressLabel,
			ProgressPercent: b.ProgressPercent,
			Metadata:        []byte(b.Metadata),
			LastViewedAt:    b.LastViewedAt,
		})
		luaArgs = append(luaArgs, f, fields[f])
	}
	if len(rows) > 0 {
		if err := s.history.UpsertHistory(ctx, rows); err != nil {
			// 关键：写库失败时不删除任何缓冲，下一轮整批重试。
			return 0, err
		}
	}
	if err := historyFlushLua.Run(ctx, s.redis, []string{key, historyDirtyUsers}, luaArgs...).Err(); err != nil {
		return len(rows), fmt.Errorf("清理历史足迹缓冲失败: %w", err)
	}
	return len(rows), nil
}

// ListHistory 返回用户最近的足迹（PG + 仍在缓冲中的条目合并）。
func (s *Service) ListHistory(ctx context.Context, userID int64, limit int) ([]UserHistory, error) {
	if userID <= 0 {
		return nil, httpx.Unauthorized("请先登录")
	}
	if limit <= 0 {
		limit = 20
	}
	persisted, err := s.history.ListHistory(ctx, userID, limit)
	if err != nil {
		return nil, err
	}
	buffered, err := s.bufferedRows(ctx, userID)
	if err != nil {
		// 缓冲读取失败不应让页面整体失败：退化为只展示已落库数据。
		s.log.Warn("读取历史足迹缓冲失败", "user_id", userID, "err", err)
		return persisted, nil
	}
	return mergeHistory(persisted, buffered, limit), nil
}

// bufferedRows 读取该用户 Redis 缓冲中的全部条目。
func (s *Service) bufferedRows(ctx context.Context, userID int64) ([]UserHistory, error) {
	if s.redis == nil {
		return nil, nil
	}
	key := historyBufPrefix + strconv.FormatInt(userID, 10)
	fields, err := s.redis.HGetAll(ctx, key).Result()
	if err != nil {
		return nil, err
	}
	out := make([]UserHistory, 0, len(fields))
	for _, raw := range fields {
		var b bufferedHistory
		if err := json.Unmarshal([]byte(raw), &b); err != nil {
			continue
		}
		out = append(out, UserHistory{
			UserID:          userID,
			TargetType:      b.TargetType,
			TargetID:        b.TargetID,
			SubTargetID:     b.SubTargetID,
			ProgressLabel:   b.ProgressLabel,
			ProgressPercent: b.ProgressPercent,
			Metadata:        []byte(b.Metadata),
			LastViewedAt:    b.LastViewedAt,
		})
	}
	return out, nil
}

// ContinueReading 返回「继续阅读/观看」横条数据（跨设备，按最近浏览倒序）。
func (s *Service) ContinueReading(ctx context.Context, userID int64, limit int) ([]UserHistory, error) {
	return s.ListHistory(ctx, userID, limit)
}

// mergeHistory 把缓冲条目合并进已落库结果：
// 同一 (target_type,target_id) 以缓冲为准（它更新），最后按时间倒序截断。
func mergeHistory(persisted, buffered []UserHistory, limit int) []UserHistory {
	index := map[string]int{}
	merged := make([]UserHistory, 0, len(persisted)+len(buffered))
	for _, r := range persisted {
		index[r.TargetType+":"+strconv.FormatInt(r.TargetID, 10)] = len(merged)
		merged = append(merged, r)
	}
	for _, r := range buffered {
		k := r.TargetType + ":" + strconv.FormatInt(r.TargetID, 10)
		if i, ok := index[k]; ok {
			merged[i] = r
			continue
		}
		index[k] = len(merged)
		merged = append(merged, r)
	}
	sort.SliceStable(merged, func(i, j int) bool {
		return merged[i].LastViewedAt.After(merged[j].LastViewedAt)
	})
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}

// NewService 构造互动服务。
func NewService(o Options) *Service {
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	loc := o.Loc
	if loc == nil {
		loc = time.Local
	}
	s := &Service{
		redis:       o.Redis,
		events:      o.Events,
		log:         log,
		loc:         loc,
		history:     o.HistoryStore,
		bookmarks:   o.BookmarkStore,
		lists:       o.ListStore,
		leaderboard: o.Leaderboard,
		actions:     o.Actions,
	}
	if o.DB != nil {
		if s.history == nil {
			s.history = &gormHistoryStore{db: o.DB}
		}
		if s.bookmarks == nil {
			s.bookmarks = &gormBookmarkStore{db: o.DB}
		}
		if s.lists == nil {
			s.lists = &gormListStore{db: o.DB}
		}
	}
	// 追更红点：订阅小说章节发布事件。
	// 载荷放在 contract 包，小说模块与 engagement 都不必互相 import。
	if s.events != nil {
		s.events.Subscribe(event.TopicContentEpisodePublished, s.onEpisodePublished)
	}
	return s
}

// Options 是 Service 的构造参数。*Store 为空时使用 GORM 实现（测试可注入假实现）。
type Options struct {
	DB     *gorm.DB
	Redis  *redis.Client
	Events *event.Bus
	Log    *slog.Logger
	Loc    *time.Location

	HistoryStore  historyStore
	BookmarkStore bookmarkStore
	ListStore     listStore
	Leaderboard   LeaderboardRecorder
	Actions       ActionPublisher
}

type ActionPublisher interface {
	PublishAction(context.Context, string, any) error
}
