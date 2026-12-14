package novel

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 阅读心跳与批量落库（铁律 6）。
//
// 阅读器前端每 N 秒上报一次心跳。每次请求都直接 UPDATE PostgreSQL 会在
// 热门书上打出成百上千的写热点，因此：
//   - 心跳只写 Redis（HINCRBY 累加秒数 + 脏用户集合）；
//   - Asynq 每 30 秒把累计值批量 UPSERT 进 novel_chapter_reads；
//   - 清理缓冲用 Lua「比较后删除」，避免把冲刷期间的新写入一起抹掉。
//
// Redis 不可用时不丢数据：降级为单条 UPSERT（写压力回到 PG，但行为正确）。

const (
	readBufKeyPrefix = "novel:reads:buf:"
	readDirtyUsers   = "novel:reads:dirty"
	readBufTTL       = 24 * time.Hour
	// 单次心跳最多计入 60 秒：防止客户端伪造巨大值把「累计阅读 30 分钟」刷出来。
	maxHeartbeatSeconds = 60
)

// readFlushLua 只在「缓冲值仍等于我们落库时的快照」时删除该字段。
//
// 若冲刷期间读者又产生了新的心跳，字段值已经变大，脚本会保留它，
// 下一轮再落库。这与 engagement 的历史足迹缓冲是同一套语义。
var readFlushLua = redis.NewScript(`
local key = KEYS[1]
local dirty = KEYS[2]
local uid = ARGV[1]
for i = 2, #ARGV, 2 do
  local f = ARGV[i]
  local v = ARGV[i+1]
  if redis.call('HGET', key, f) == v then
    redis.call('HDEL', key, f)
  end
end
if redis.call('HLEN', key) == 0 then
  redis.call('SREM', dirty, uid)
end
return 1
`)

// readProgressLua 在缓冲里维护「本章读到过的最远位置」。
//
// 用 max 而不是累加：进度是状态，不是计数，同一个读者反复上报 80% 不应该
// 叠成 240%。同样用「比较后删除」清理，落库期间的新进度不会被吞掉。
var readProgressLua = redis.NewScript(`
local key = KEYS[1]
local field = ARGV[1]
local value = tonumber(ARGV[2])
local cur = tonumber(redis.call('HGET', key, field) or '0')
if value > cur then
  redis.call('HSET', key, field, value)
  return 1
end
return 0
`)

// completeProgressBP 是「读完本章」的阈值：读到最后一段的读者通常直接点下一章，
// 不会在页底继续滚动，卡 100% 会把完读率系统性算低。
const completeProgressBP = 9000

// clampHeartbeatSeconds 把上报时长夹到 [1, 60]。
func clampHeartbeatSeconds(v int) int {
	if v < 1 {
		return 1
	}
	if v > maxHeartbeatSeconds {
		return maxHeartbeatSeconds
	}
	return v
}

// clampProgressBP 把上报的阅读位置夹到 [0, 10000]。
func clampProgressBP(v int) int {
	if v < 0 {
		return 0
	}
	if v > 10000 {
		return 10000
	}
	return v
}

// RecordReadHeartbeat 记录一次阅读心跳。
//
// progressBP 是本周期内看到的最大正文位置（万分位）。旧客户端不发这个字段时为 0，
// 此时只累计时长，不影响完读判定。
func (s *Service) RecordReadHeartbeat(ctx context.Context, userID, bookID, chapterID int64, seconds, progressBP int) error {
	if userID <= 0 {
		return httpx.Unauthorized("请先登录")
	}
	if bookID <= 0 || chapterID <= 0 {
		return httpx.BadRequest("invalid_chapter", "章节无效")
	}
	seconds = clampHeartbeatSeconds(seconds)
	progressBP = clampProgressBP(progressBP)

	if s.rdb == nil {
		// 无 Redis：直接落库（正确但更重，仅在降级部署出现）。
		return s.upsertReadTx(s.db.WithContext(ctx), userID, bookID, chapterID, int64(seconds), int64(progressBP))
	}

	key := readBufKeyPrefix + strconv.FormatInt(userID, 10)
	field := strconv.FormatInt(chapterID, 10)
	pipe := s.rdb.TxPipeline()
	pipe.HIncrBy(ctx, key, field, int64(seconds))
	// book_id 记在单独的字段里，冲刷时按 (user, chapter) 定位书籍。
	pipe.HSet(ctx, key, "book:"+field, strconv.FormatInt(bookID, 10))
	pipe.SAdd(ctx, readDirtyUsers, strconv.FormatInt(userID, 10))
	pipe.Expire(ctx, key, readBufTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		s.log.Warn("写阅读心跳缓冲失败，降级直写数据库", "user_id", userID, "err", err)
		return s.upsertReadTx(s.db.WithContext(ctx), userID, bookID, chapterID, int64(seconds), int64(progressBP))
	}
	if progressBP > 0 {
		// 进度单独走 max 脚本：管道里的 HSet 是覆盖写，并发心跳可能把值改小。
		if err := readProgressLua.Run(ctx, s.rdb, []string{key}, "p:"+field, progressBP).Err(); err != nil {
			// 进度是次要数据：写失败只影响完读率，不影响时长与登录。
			s.log.Warn("写阅读进度缓冲失败", "user_id", userID, "err", err)
		}
	}
	return nil
}

// upsertReadTx 把增量合并进阅读记录、书架累计时长与每日时长。
func (s *Service) upsertReadTx(tx *gorm.DB, userID, bookID, chapterID, delta, progressBP int64) error {
	if delta <= 0 && progressBP <= 0 {
		return nil
	}
	if delta < 0 {
		delta = 0
	}
	if err := tx.Exec(`
		INSERT INTO novel_chapter_reads
			(user_id, book_id, chapter_id, read_seconds, first_read_at, updated_at, max_progress_bp, completed_at)
		VALUES (?, ?, ?, ?, now(), now(), ?::int, CASE WHEN ?::int >= ?::int THEN now() END)
		ON CONFLICT (user_id, chapter_id) DO UPDATE
			SET read_seconds = novel_chapter_reads.read_seconds + EXCLUDED.read_seconds,
			    max_progress_bp = GREATEST(novel_chapter_reads.max_progress_bp, EXCLUDED.max_progress_bp),
			    completed_at = CASE
			        WHEN novel_chapter_reads.completed_at IS NULL AND EXCLUDED.max_progress_bp >= ?::int THEN now()
			        ELSE novel_chapter_reads.completed_at
			    END,
			    updated_at = now()`,
		userID, bookID, chapterID, delta, progressBP, progressBP, completeProgressBP, completeProgressBP).Error; err != nil {
		return err
	}
	if delta > 0 {
		// 心跳可能跨午夜缓冲；这里统一按站点时区归入落库时的自然日。
		day := time.Now().In(s.loc).Format("2006-01-02")
		if err := tx.Exec(`
			INSERT INTO novel_bookshelves (user_id, book_id, total_read_seconds)
			VALUES (?, ?, ?)
			ON CONFLICT (user_id, book_id) DO UPDATE
				SET total_read_seconds = novel_bookshelves.total_read_seconds + EXCLUDED.total_read_seconds`,
			userID, bookID, delta).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO novel_read_daily (chapter_id, day, book_id, seconds)
			VALUES (?, ?, ?, ?)
			ON CONFLICT (chapter_id, day) DO UPDATE
				SET seconds = novel_read_daily.seconds + EXCLUDED.seconds`,
			chapterID, day, bookID, delta).Error; err != nil {
			return err
		}
		// 个人中心热力图的数据源。放在同一事务里，保证总时长与日曲线
		// 不会在心跳落库时出现一旧一新。
		if err := tx.Exec(`
			INSERT INTO novel_read_user_daily (user_id, day, chapter_id, seconds)
			VALUES (?, ?, ?, ?)
			ON CONFLICT (user_id, day, chapter_id) DO UPDATE
				SET seconds = novel_read_user_daily.seconds + EXCLUDED.seconds`,
			userID, day, chapterID, delta).Error; err != nil {
			return err
		}
	}
	return nil
}

// bufferedRead 是缓冲里的一条待落库记录。
type bufferedRead struct {
	ChapterID  int64
	BookID     int64
	Seconds    int64
	ProgressBP int64
	Raw        string // 原始字段值，用于 Lua 比较后删除
}

// FlushReads 把 Redis 缓冲批量刷入 PostgreSQL，返回落库的章节数。
//
// 写库失败时不删除任何缓冲字段：下一轮整批重试，宁可重复也不丢。
func (s *Service) FlushReads(ctx context.Context, limit int) (int, error) {
	n, _, err := s.FlushReadsWithUsers(ctx, limit)
	return n, err
}

// FlushReadsWithUsers 与 FlushReads 相同，另外返回本轮涉及的用户 id。
//
// 调用方（worker 的阅读落库任务）用它顺带触发勋章检查：勋章指标里有
// 「已读章节」「连续阅读天数」，只阅读不发言的读者不会经过论坛的奖励路径。
func (s *Service) FlushReadsWithUsers(ctx context.Context, limit int) (int, []int64, error) {
	if s.rdb == nil {
		return 0, nil, nil
	}
	if limit <= 0 {
		limit = 200
	}
	users, err := s.scanDirtyReaders(ctx, limit)
	if err != nil {
		return 0, nil, err
	}
	var flushed int
	var firstErr error
	for _, uid := range users {
		n, err := s.flushReader(ctx, uid)
		flushed += n
		if err != nil && firstErr == nil {
			firstErr = err
			s.log.Warn("刷新阅读缓冲失败", "user_id", uid, "err", err)
		}
	}
	return flushed, users, firstErr
}

func (s *Service) scanDirtyReaders(ctx context.Context, limit int) ([]int64, error) {
	out := make([]int64, 0, limit)
	var cursor uint64
	for {
		vals, next, err := s.rdb.SScan(ctx, readDirtyUsers, cursor, "", 200).Result()
		if err != nil {
			if errors.Is(err, redis.Nil) {
				return out, nil
			}
			return out, err
		}
		for _, v := range vals {
			uid, perr := strconv.ParseInt(v, 10, 64)
			if perr != nil || uid <= 0 {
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

func (s *Service) flushReader(ctx context.Context, uid int64) (int, error) {
	key := readBufKeyPrefix + strconv.FormatInt(uid, 10)
	fields, err := s.rdb.HGetAll(ctx, key).Result()
	if err != nil {
		return 0, err
	}
	if len(fields) == 0 {
		// 哈希已过期但脏集合还留着 uid：直接摘除，避免空转。
		return 0, s.rdb.SRem(ctx, readDirtyUsers, uid).Err()
	}

	// 先收集 chapter -> seconds，再按 book: / p: 字段补 book_id 与阅读进度。
	rows := make([]bufferedRead, 0, len(fields))
	books := map[string]int64{}
	progress := map[string]string{}
	for f, v := range fields {
		switch {
		case len(f) > 5 && f[:5] == "book:":
			if bid, perr := strconv.ParseInt(v, 10, 64); perr == nil {
				books[f[5:]] = bid
			}
		case len(f) > 2 && f[:2] == "p:":
			progress[f[2:]] = v
		}
	}
	for f, v := range fields {
		if (len(f) > 5 && f[:5] == "book:") || (len(f) > 2 && f[:2] == "p:") {
			continue
		}
		cid, perr := strconv.ParseInt(f, 10, 64)
		if perr != nil || cid <= 0 {
			continue
		}
		secs, perr := strconv.ParseInt(v, 10, 64)
		if perr != nil || secs <= 0 {
			continue
		}
		pbp, perr := strconv.ParseInt(progress[f], 10, 64)
		if perr != nil || pbp < 0 {
			pbp = 0
		}
		rows = append(rows, bufferedRead{
			ChapterID: cid, BookID: books[f], Seconds: secs, ProgressBP: pbp, Raw: v,
		})
	}
	// 稳定顺序，便于日志与测试断言。
	sort.Slice(rows, func(i, j int) bool { return rows[i].ChapterID < rows[j].ChapterID })

	if len(rows) > 0 {
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			for _, r := range rows {
				bookID := r.BookID
				if bookID <= 0 {
					// 缓冲里缺 book_id（旧格式或写失败）：从章节表补，仍然失败则跳过该条，
					// 让 Lua 清理掉它，避免永久卡住该用户的所有缓冲。
					if err := tx.Raw(`SELECT book_id FROM novel_chapters WHERE id = ?`,
						r.ChapterID).Scan(&bookID).Error; err != nil {
						return err
					}
					if bookID <= 0 {
						continue
					}
				}
				if err := s.upsertReadTx(tx, uid, bookID, r.ChapterID, r.Seconds, r.ProgressBP); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			// 关键：写库失败时一个字段都不删，下一轮整批重试。
			return 0, err
		}
	}

	args := make([]any, 0, 1+len(rows)*2+len(books)*2)
	args = append(args, uid)
	for _, r := range rows {
		args = append(args, strconv.FormatInt(r.ChapterID, 10), r.Raw)
	}
	// book: 与 p: 字段同样在落库后删除（值未变才删）。
	keys := make([]string, 0, len(books)+len(progress))
	for k := range books {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "book:"+k, fields["book:"+k])
	}
	pkeys := make([]string, 0, len(progress))
	for k := range progress {
		pkeys = append(pkeys, k)
	}
	sort.Strings(pkeys)
	for _, k := range pkeys {
		args = append(args, "p:"+k, fields["p:"+k])
	}
	if err := readFlushLua.Run(ctx, s.rdb, []string{key, readDirtyUsers}, args...).Err(); err != nil {
		return len(rows), fmt.Errorf("清理阅读缓冲失败: %w", err)
	}
	return len(rows), nil
}

// ReadStats 返回读者在某书的已读章节数与累计阅读秒数（书评门槛数据源）。
func (s *Service) ReadStats(ctx context.Context, userID, bookID int64) (chapters int, seconds int, err error) {
	if userID <= 0 || bookID <= 0 {
		return 0, 0, nil
	}
	var row struct {
		Chapters int `gorm:"column:chapters"`
		Seconds  int `gorm:"column:seconds"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FILTER (WHERE read_seconds > 0) AS chapters,
		       COALESCE(SUM(read_seconds), 0) AS seconds
		FROM novel_chapter_reads WHERE user_id = ? AND book_id = ?`,
		userID, bookID).Scan(&row).Error; err != nil {
		return 0, 0, err
	}
	return row.Chapters, row.Seconds, nil
}
