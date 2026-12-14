package leaderboard

import (
	"fmt"
	"strconv"
	"time"
)

// Redis 键约定。
//
//	lb:{board}:{media}:{period}:{bucket}          榜单 ZSET，member = seriesID / authorID / userID
//	lb:rt:readers:{period}:{media}:{series}:{ep}  追读读者集合（SADD 去重）
//	lb:{...}:tmp:{n}                              离线重算临时键，写完后 RENAME 替换
//
// 周期用 bucket 承载，而不是 TTL 衰减：
//   - daily  20261114
//   - weekly 2026W46（ISO 周，跨年按 ISO 规则归入上一年最后一周）
//   - monthly 202611
//   - total  all
//
// 这样跨周期天然是「新键从 0 开始」，不需要任何定时清零任务。
const (
	keyPrefix        = "lb:"
	readersKeyPrefix = "lb:rt:readers:"
	tmpSuffix        = ":tmp:"
)

// bucket 返回周期对应的分桶标识。
//
// 时间一律先换算到站点时区再取年月日：UTC 下 11-14 16:30 在 Asia/Shanghai
// 已经是 11-15，日榜必须按站点日期切分，否则读者会在「半夜 8 点」看到榜单重置。
func bucket(p Period, now time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	t := now.In(loc)
	switch p {
	case PeriodDaily:
		return t.Format("20060102")
	case PeriodWeekly:
		y, w := t.ISOWeek()
		return fmt.Sprintf("%04dW%02d", y, w)
	case PeriodMonthly:
		return t.Format("200601")
	}
	return "all"
}

// seriesKey 是书/作者榜的键。media=all 仅用于全站粉丝应援榜。
func seriesKey(b Board, m Media, p Period, now time.Time, loc *time.Location) string {
	return keyPrefix + string(b) + ":" + string(m) + ":" + string(p) + ":" + bucket(p, now, loc)
}

// fanSeriesKey 是单书粉丝应援榜的键（按作品隔离）。
func fanSeriesKey(m Media, seriesID int64, p Period, now time.Time, loc *time.Location) string {
	return keyPrefix + string(BoardFan) + ":series:" + string(m) + ":" +
		strconv.FormatInt(seriesID, 10) + ":" + string(p) + ":" + bucket(p, now, loc)
}

// readersKey 是追读读者去重集合的键（每个作品 + 章节独立）。
func readersKey(m Media, seriesID, episodeID int64, p Period, now time.Time, loc *time.Location) string {
	return readersKeyPrefix + string(p) + ":" + string(m) + ":" +
		strconv.FormatInt(seriesID, 10) + ":" + strconv.FormatInt(episodeID, 10) +
		":" + bucket(p, now, loc)
}

// tmpKey 是离线重算的临时键。runID 由调用方保证唯一（时间戳 + 榜单名）。
func tmpKey(base, runID string) string { return base + tmpSuffix + runID }

// allSeriesKeys 返回某榜单在四周期上的正式键（品类固定）。
func allSeriesKeys(b Board, m Media, now time.Time, loc *time.Location) []string {
	out := make([]string, 0, len(Periods))
	for _, p := range Periods {
		out = append(out, seriesKey(b, m, p, now, loc))
	}
	return out
}

// memberText 把成员 id 编码成 ZSET member 字符串。
func memberText(id int64) string { return strconv.FormatInt(id, 10) }
