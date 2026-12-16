package campaign

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// 进度热计数的 Redis 键约定。
//
// 每个 (campaign_id, user_id, cycle_key) 一个 Hash，field 是 metric_key，
// value 是尚未落库的增量（HINCRBY）。48 小时 TTL 兜底：即使 worker 长期
// 停摆，热计数也不会永久滞留 Redis；对账读取时再与已落库进度相加。
const (
	progressHotPrefix = "campaign:progress:hot:"
	progressHotTTL    = 48 * time.Hour
)

// DBProgressStore 是 ProgressStore 的 GORM + Redis 实现。
//
// 持久层以 (campaign_id, user_id, metric_key, cycle_key) 唯一存储累计值；
// event_key 冲突即幂等忽略，保证同一业务事件只计一次。阅读心跳等高频增量
// 先写 Redis Hash 热计数，由 worker 定期 FlushHot 批量落库，读取（Snapshot）
// 时把 DB 历史值与尚未落库的热计数相加——DB 是历史，热计数是增量，相加即
// 不重复计、也不丢增量。
type DBProgressStore struct {
	db  *gorm.DB
	rdb *redis.Client
	loc *time.Location
	log *slog.Logger
}

// NewDBProgressStore 构造进度存储。
//
// DB 为 nil 时也允许构造：调用方在使用持久化方法前自行判空。
func NewDBProgressStore(db *gorm.DB, rdb *redis.Client, loc *time.Location, log *slog.Logger) *DBProgressStore {
	if log == nil {
		log = slog.Default()
	}
	if loc == nil {
		loc = time.Local
	}
	return &DBProgressStore{db: db, rdb: rdb, loc: loc, log: log}
}

// conn 返回本次写入使用的连接：优先传入的事务，否则用基础连接。
func (s *DBProgressStore) conn(tx *gorm.DB) *gorm.DB {
	if tx != nil {
		return tx
	}
	return s.db
}

// Add 累加某指标的进度。
//
// 先写事件账本（eventKey 非空时），event_key 冲突代表同一事件重复投递，
// 直接返回 nil 不再累加；随后 UPSERT 进度行（value = 已有值 + 本次增量）。
func (s *DBProgressStore) Add(ctx context.Context, tx *gorm.DB, campaignID, userID int64, metricKey, cycleKey string, delta int64, eventKey string, occurredAt time.Time) error {
	db := s.conn(tx)
	if db == nil {
		return errors.New("campaign: 进度存储未装配数据库")
	}
	if eventKey != "" {
		res := db.WithContext(ctx).Exec(`
			INSERT INTO campaign_event_ledger
				(event_key, campaign_id, user_id, metric_key, delta, occurred_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (event_key) DO NOTHING`,
			eventKey, campaignID, userID, metricKey, delta, occurredAt)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil // 重复事件，已计过，直接忽略
		}
	}
	return db.WithContext(ctx).Exec(`
		INSERT INTO user_campaign_progress
			(campaign_id, user_id, metric_key, cycle_key, value, last_event_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, now())
		ON CONFLICT (campaign_id, user_id, metric_key, cycle_key)
		DO UPDATE SET value = user_campaign_progress.value + EXCLUDED.value,
		              last_event_at = EXCLUDED.last_event_at,
		              updated_at = now()`,
		campaignID, userID, metricKey, cycleKey, delta, happenedAt(occurredAt)).Error
}

// Set 把某指标的进度设为指定值（幂等语义同 Add：event_key 冲突直接忽略）。
//
// 用于「取最大值」「完读位置」这类需要覆盖而非累加的指标。
func (s *DBProgressStore) Set(ctx context.Context, tx *gorm.DB, campaignID, userID int64, metricKey, cycleKey string, value int64, eventKey string, occurredAt time.Time) error {
	db := s.conn(tx)
	if db == nil {
		return errors.New("campaign: 进度存储未装配数据库")
	}
	if eventKey != "" {
		res := db.WithContext(ctx).Exec(`
			INSERT INTO campaign_event_ledger
				(event_key, campaign_id, user_id, metric_key, delta, occurred_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (event_key) DO NOTHING`,
			eventKey, campaignID, userID, metricKey, value, occurredAt)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
	}
	return db.WithContext(ctx).Exec(`
		INSERT INTO user_campaign_progress
			(campaign_id, user_id, metric_key, cycle_key, value, last_event_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, now())
		ON CONFLICT (campaign_id, user_id, metric_key, cycle_key)
		DO UPDATE SET value = EXCLUDED.value,
		              last_event_at = EXCLUDED.last_event_at,
		              updated_at = now()`,
		campaignID, userID, metricKey, cycleKey, value, happenedAt(occurredAt)).Error
}

// Get 读取某指标已落库的进度值；无记录返回 0。
func (s *DBProgressStore) Get(ctx context.Context, campaignID, userID int64, metricKey, cycleKey string) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	var row struct {
		Value int64 `gorm:"column:value"`
	}
	res := s.db.WithContext(ctx).Raw(`
		SELECT value FROM user_campaign_progress
		WHERE campaign_id = ? AND user_id = ? AND metric_key = ? AND cycle_key = ?`,
		campaignID, userID, metricKey, cycleKey).Scan(&row)
	if res.Error != nil {
		return 0, res.Error
	}
	return row.Value, nil
}

// Snapshot 返回某活动某用户某周期全部指标的进度快照。
//
// 数据来源 = 已落库的 DB 值 + 尚未落库的 Redis 热计数增量（相加）。
func (s *DBProgressStore) Snapshot(ctx context.Context, campaignID, userID int64, cycleKey string) (map[string]int64, error) {
	persisted := map[string]int64{}
	if s != nil && s.db != nil {
		var rows []struct {
			MetricKey string `gorm:"column:metric_key"`
			Value     int64  `gorm:"column:value"`
		}
		if err := s.db.WithContext(ctx).Raw(`
			SELECT metric_key, value FROM user_campaign_progress
			WHERE campaign_id = ? AND user_id = ? AND cycle_key = ?`,
			campaignID, userID, cycleKey).Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			persisted[r.MetricKey] = r.Value
		}
	}
	hot, err := s.HotSnapshot(ctx, campaignID, userID, cycleKey)
	if err != nil {
		// 热计数读取失败不拖垮快照：退化为只返回已落库值。
		if s != nil && s.log != nil {
			s.log.Warn("读取进度热计数失败", "campaign_id", campaignID, "user_id", userID, "err", err)
		}
		return persisted, nil
	}
	return mergeProgress(persisted, hot), nil
}

// mergeProgress 把已落库进度与热计数增量合并：同一指标相加。
//
// DB 里的是历史累计、热计数是尚未落库的增量，两者相加才是不重复计的正确值。
func mergeProgress(persisted, hot map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(persisted)+len(hot))
	for k, v := range persisted {
		out[k] = v
	}
	for k, v := range hot {
		out[k] += v
	}
	return out
}

// happenedAt 把零值时间转为 nil，避免把 0001-01-01 写进 last_event_at。
func happenedAt(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// ---------------------------------------------------------------------------
// Redis 热计数
// ---------------------------------------------------------------------------

// progressHotKey 构造热计数 Hash 键：
// campaign:progress:hot:{campaignID}:{userID}:{cycleKey}
func progressHotKey(campaignID, userID int64, cycleKey string) string {
	return progressHotPrefix + strconv.FormatInt(campaignID, 10) + ":" +
		strconv.FormatInt(userID, 10) + ":" + cycleKey
}

// parseProgressHotKey 从热计数键解析出 campaignID、userID、cycleKey。
//
// 纯函数，不依赖 Redis/DB，便于单测。cycleKey 用 SplitN 保留可能出现的冒号。
func parseProgressHotKey(key string) (campaignID, userID int64, cycleKey string, err error) {
	if !strings.HasPrefix(key, progressHotPrefix) {
		return 0, 0, "", fmt.Errorf("非进度热计数键: %q", key)
	}
	rest := strings.TrimPrefix(key, progressHotPrefix)
	parts := strings.SplitN(rest, ":", 3)
	if len(parts) != 3 {
		return 0, 0, "", fmt.Errorf("进度热计数键格式非法: %q", key)
	}
	campaignID, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, "", fmt.Errorf("进度热计数键 campaignID 非法: %w", err)
	}
	userID, err = strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, 0, "", fmt.Errorf("进度热计数键 userID 非法: %w", err)
	}
	cycleKey = parts[2]
	if cycleKey == "" {
		return 0, 0, "", fmt.Errorf("进度热计数键缺少 cycleKey: %q", key)
	}
	return campaignID, userID, cycleKey, nil
}

// AddHot 累加 Redis 热计数增量（HINCRBY + EXPIRE 48h）。
func (s *DBProgressStore) AddHot(ctx context.Context, campaignID, userID int64, metricKey, cycleKey string, delta int64) error {
	if s == nil || s.rdb == nil {
		return errors.New("campaign: 进度热计数未装配 Redis")
	}
	if delta == 0 {
		return nil
	}
	key := progressHotKey(campaignID, userID, cycleKey)
	pipe := s.rdb.TxPipeline()
	pipe.HIncrBy(ctx, key, metricKey, delta)
	pipe.Expire(ctx, key, progressHotTTL)
	_, err := pipe.Exec(ctx)
	return err
}

// HotSnapshot 返回某活动某用户某周期尚未落库的热计数增量。
func (s *DBProgressStore) HotSnapshot(ctx context.Context, campaignID, userID int64, cycleKey string) (map[string]int64, error) {
	out := map[string]int64{}
	if s == nil || s.rdb == nil {
		return out, nil
	}
	key := progressHotKey(campaignID, userID, cycleKey)
	fields, err := s.rdb.HGetAll(ctx, key).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return out, nil
		}
		return out, err
	}
	for f, raw := range fields {
		v, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil {
			continue
		}
		out[f] = v
	}
	return out, nil
}

// FlushHot 把热计数批量落库，返回落库的 metric 行数。
//
// 用 SCAN 找 campaign:progress:hot:*；每个键先 RENAME 到 key:flushing:{uuid}
// 做快照，避免与并发 AddHot 竞争（本次落库期间的新增量写进被重建的原键），
// HGETALL 后 DEL 临时键，再在事务内对每个 metric 执行不带 eventKey 的 Add。
// 解析键失败只记 warn 并继续——脏键不该让整轮 flush 卡死。
func (s *DBProgressStore) FlushHot(ctx context.Context, limit int) (int, error) {
	if s == nil || s.rdb == nil || s.db == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = 500
	}
	keys, err := s.scanHotKeys(ctx, limit)
	if err != nil {
		return 0, err
	}
	flushed := 0
	var firstErr error
	for _, key := range keys {
		n, ferr := s.flushHotKey(ctx, key)
		flushed += n
		if ferr != nil {
			if firstErr == nil {
				firstErr = ferr
			}
			s.log.Warn("刷新进度热计数失败", "key", key, "err", ferr)
		}
	}
	return flushed, firstErr
}

// scanHotKeys 用 SCAN 分批读取热计数键，避免 KEYS 在大库上阻塞 Redis。
func (s *DBProgressStore) scanHotKeys(ctx context.Context, limit int) ([]string, error) {
	out := make([]string, 0, limit)
	var cursor uint64
	for {
		vals, next, err := s.rdb.Scan(ctx, cursor, progressHotPrefix+"*", 200).Result()
		if err != nil {
			if errors.Is(err, redis.Nil) {
				return out, nil
			}
			return out, err
		}
		for _, v := range vals {
			out = append(out, v)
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

// flushHotKey 落库单个热计数键，返回落库的 metric 行数。
func (s *DBProgressStore) flushHotKey(ctx context.Context, key string) (int, error) {
	tmp := key + ":flushing:" + randomToken()
	// RENAME 原子地把快照移走：本次落库期间新到的增量会写进被重建的原键，
	// 不会混进正在处理的快照。
	if err := s.rdb.Rename(ctx, key, tmp).Err(); err != nil {
		if errors.Is(err, redis.Nil) {
			return 0, nil // 键已过期或被其它 worker 处理
		}
		return 0, err
	}
	fields, err := s.rdb.HGetAll(ctx, tmp).Result()
	if err != nil {
		// 读快照失败：移回原键，留给下一轮重试。
		_ = s.rdb.Rename(ctx, tmp, key).Err()
		return 0, err
	}
	if err := s.rdb.Del(ctx, tmp).Err(); err != nil {
		s.log.Warn("删除进度热计数快照失败", "key", tmp, "err", err)
	}

	campaignID, userID, cycleKey, err := parseProgressHotKey(key)
	if err != nil {
		s.log.Warn("解析进度热计数键失败，已跳过", "key", key, "err", err)
		return 0, nil
	}

	names := make([]string, 0, len(fields))
	for f := range fields {
		names = append(names, f)
	}
	sort.Strings(names) // 稳定顺序，便于日志与测试断言

	now := time.Now().UTC()
	n := 0
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, metricKey := range names {
			delta, perr := strconv.ParseInt(fields[metricKey], 10, 64)
			if perr != nil {
				s.log.Warn("进度热计数值非法，已跳过",
					"key", key, "field", metricKey, "err", perr)
				continue
			}
			if delta == 0 {
				continue
			}
			if aerr := s.Add(ctx, tx, campaignID, userID, metricKey, cycleKey, delta, "", now); aerr != nil {
				return aerr
			}
			n++
		}
		return nil
	})
	return n, err
}

// randomToken 生成 16 字节随机十六进制串，用作临时键后缀。
//
// 用 crypto/rand 而不是引入 uuid 依赖；rand 失败时退化为纳秒时间戳，保证唯一性。
func randomToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b[:])
}
