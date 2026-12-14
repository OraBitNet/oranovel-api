package novel

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// 曝光 / 点击 / 来源的采集（铁律 6：高频写先落 Redis）。
//
// 列表页每次渲染都会刷出一屏书卡，若每次渲染都写库，热门位上的同一本书
// 一秒内会产生上千次行锁竞争。因此这里：
//   - 用 SET 做「访客/天/书/渠道」去重，只有第一次出现才计数；
//   - 计数只写 Redis 缓冲，由 Asynq 每分钟批量 UPSERT 进 novel_book_traffic_daily；
//   - 冲刷用「比较后删除」的 Lua，落库期间的新曝光不会被吞掉。
//
// 去重口径是「人次」而不是「次」：同一个人同一天在同一渠道反复刷到同一本书
// 只算一次，否则 CTR 会变成「谁刷得多」，而不是「封面吸不吸引人」。

const (
	trafficSeenPrefix = "novel:traffic:seen:"
	trafficBufPrefix  = "novel:traffic:buf:"
	trafficTTL        = 48 * time.Hour
)

// 渠道取值。与 studios / 列表页的 data-track-channel 一一对应。
const (
	TrafficHome        = "home"
	TrafficLibrary     = "library"
	TrafficSearch      = "search"
	TrafficLeaderboard = "leaderboard"
	TrafficShelf       = "shelf"
	TrafficCircle      = "circle"
	TrafficExternal    = "external"
	TrafficDirect      = "direct"
)

// NormalizeTrafficChannel 把外部传入的渠道收敛到白名单，未知值按 direct。
func NormalizeTrafficChannel(v string) string {
	switch v {
	case TrafficHome, TrafficLibrary, TrafficSearch, TrafficLeaderboard,
		TrafficShelf, TrafficCircle, TrafficExternal:
		return v
	}
	return TrafficDirect
}

// trafficFlushLua 与 recommend/impressions.go 是同一套语义：
// 数据库写成功后，只在快照值未变时删除字段。
var trafficFlushLua = redis.NewScript(`
local key = KEYS[1]
for i = 1, #ARGV, 2 do
  if redis.call('HGET', key, ARGV[i]) == ARGV[i+1] then
    redis.call('HDEL', key, ARGV[i])
  end
end
return 1
`)

// ViewRecordInput 是一次曝光或点击。
type ViewRecordInput struct {
	BookID  int64
	Channel string
	Click   bool
}

// RecordTraffic 记录曝光/点击。visitor 是去重标识（登录用户 "u:<id>" 或访客 id）。
//
// Redis 不可用时静默返回：统计缺失可以接受，列表页渲染失败不可以接受。
func (s *Service) RecordTraffic(ctx context.Context, visitor string, items []ViewRecordInput) {
	if s == nil || s.rdb == nil || visitor == "" || len(items) == 0 {
		return
	}
	day := time.Now().UTC().Format("2006-01-02")
	seenKey := trafficSeenPrefix + day
	bufKey := trafficBufPrefix + day

	// 先做去重：SADD 返回 1 表示第一次见到这个组合。
	type candidate struct {
		member string
		field  string
	}
	cands := make([]candidate, 0, len(items))
	pipe := s.rdb.Pipeline()
	sadds := make([]*redis.IntCmd, 0, len(items))
	for _, it := range items {
		if it.BookID <= 0 {
			continue
		}
		kind := "imp"
		if it.Click {
			kind = "clk"
		}
		ch := NormalizeTrafficChannel(it.Channel)
		book := strconv.FormatInt(it.BookID, 10)
		member := visitor + "|" + book + "|" + ch + "|" + kind
		cands = append(cands, candidate{member: member, field: book + ":" + ch + ":" + kind})
		sadds = append(sadds, pipe.SAdd(ctx, seenKey, member))
	}
	if len(cands) == 0 {
		return
	}
	pipe.Expire(ctx, seenKey, trafficTTL)
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		s.log.Warn("写曝光去重集合失败", "err", err)
		return
	}

	// 计数写入单独一条管道：去重判定失败时不会把半成品计数落库。
	incr := s.rdb.TxPipeline()
	wrote := false
	for i, cmd := range sadds {
		if cmd.Val() == 0 {
			continue
		}
		incr.HIncrBy(ctx, bufKey, cands[i].field, 1)
		wrote = true
	}
	if !wrote {
		return
	}
	incr.Expire(ctx, bufKey, trafficTTL)
	if _, err := incr.Exec(ctx); err != nil {
		s.log.Warn("写曝光计数缓冲失败（下一轮去重会重新计数）", "err", err)
	}
}

// splitLast 按分隔符从右往左切出最多 n 段。
func splitLast(s string, sep byte, n int) []string {
	idx := len(s)
	out := make([]string, 0, n)
	for i := len(s) - 1; i >= 0 && len(out) < n-1; i-- {
		if s[i] == sep {
			out = append(out, s[i+1:idx])
			idx = i
		}
	}
	out = append(out, s[:idx])
	// 反转成从左到右。
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// FlushTraffic 把当天缓冲批量写入 novel_book_traffic_daily，返回处理的条数。
func (s *Service) FlushTraffic(ctx context.Context, limit int) (int, error) {
	if s == nil || s.rdb == nil || s.db == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = 1000
	}
	day := time.Now().UTC().Format("2006-01-02")
	bufKey := trafficBufPrefix + day
	vals, err := s.rdb.HGetAll(ctx, bufKey).Result()
	if err != nil || len(vals) == 0 {
		return 0, err
	}

	type pending struct {
		field string
		raw   string
		book  int64
		ch    string
		kind  string
		delta int64
	}
	items := make([]pending, 0, len(vals))
	for field, raw := range vals {
		book, ch, kind, ok := parseTrafficField(field)
		if !ok {
			continue
		}
		delta, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil || delta <= 0 {
			continue
		}
		items = append(items, pending{field: field, raw: raw, book: book, ch: ch, kind: kind, delta: delta})
		if len(items) >= limit {
			break
		}
	}
	if len(items) == 0 {
		return 0, nil
	}

	flushed := make([]pending, 0, len(items))
	for _, it := range items {
		col := "impressions"
		if it.kind == "clk" {
			col = "clicks"
		}
		res := s.db.WithContext(ctx).Exec(`
			INSERT INTO novel_book_traffic_daily (book_id, day, channel, `+col+`)
			VALUES (?, ?, ?, ?)
			ON CONFLICT (book_id, day, channel) DO UPDATE
				SET `+col+` = novel_book_traffic_daily.`+col+` + EXCLUDED.`+col,
			it.book, day, it.ch, it.delta)
		if res.Error != nil {
			s.log.Warn("写曝光计数失败", "field", it.field, "err", res.Error)
			continue
		}
		flushed = append(flushed, it)
	}
	if len(flushed) == 0 {
		return 0, nil
	}
	args := make([]any, 0, len(flushed)*2)
	for _, it := range flushed {
		args = append(args, it.field, it.raw)
	}
	if err := trafficFlushLua.Run(ctx, s.rdb, []string{bufKey}, args...).Err(); err != nil {
		s.log.Warn("清理曝光计数缓冲失败", "err", err)
	}
	return len(flushed), nil
}

// parseTrafficField 拆解 <book>:<channel>:<imp|clk>。
func parseTrafficField(field string) (bookID int64, channel, kind string, ok bool) {
	parts := splitLast(field, ':', 3)
	if len(parts) != 3 {
		return 0, "", "", false
	}
	bookID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || bookID <= 0 {
		return 0, "", "", false
	}
	if parts[2] != "imp" && parts[2] != "clk" {
		return 0, "", "", false
	}
	return bookID, NormalizeTrafficChannel(parts[1]), parts[2], true
}

// TrafficChannelOf 按 Referer 推断站内来源。
//
// 首页/书库/搜索/榜单/书架/圈子各有稳定的路径前缀；其它站外来源一律 external，
// 没有 Referer 记为 direct。?src= 显式携带时优先用 src（列表页卡片都带）。
func TrafficChannelOf(src, referer, siteURL string) string {
	if src != "" {
		return NormalizeTrafficChannel(src)
	}
	if referer == "" {
		return TrafficDirect
	}
	path := referer
	internal := false
	if siteURL != "" && len(referer) >= len(siteURL) && referer[:len(siteURL)] == siteURL {
		path = referer[len(siteURL):]
		internal = true
	} else if strings.HasPrefix(referer, "https://") || strings.HasPrefix(referer, "http://") {
		// 站外 Referer。
		return TrafficExternal
	} else {
		// 没有站点地址可比对时，只有以 / 开头的相对地址才当站内。
		internal = strings.HasPrefix(referer, "/")
	}
	if !internal {
		return TrafficExternal
	}
	switch {
	case path == "/" || path == "":
		return TrafficHome
	case strings.HasPrefix(path, "/books"):
		return TrafficLibrary
	case strings.HasPrefix(path, "/search"):
		return TrafficSearch
	case strings.HasPrefix(path, "/leaderboard"):
		return TrafficLeaderboard
	case strings.HasPrefix(path, "/me/bookmarks"):
		return TrafficShelf
	case strings.HasPrefix(path, "/forum"):
		return TrafficCircle
	}
	return TrafficExternal
}
