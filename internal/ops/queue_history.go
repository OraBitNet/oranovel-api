package ops

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"time"
)

// QueueHistoryPoint 是单个队列在某一分钟的历史快照。
//
// 只保留趋势图需要的字段：pending/active/retry 反映负载，archived 反映
// 失败累积，latency 反映排队延迟。processed/failed 是当日累计计数，
// 画成曲线只会产生一条单调上升的线，没有诊断价值，不存。
type QueueHistoryPoint struct {
	TS        int64   `json:"ts"`
	Pending   int     `json:"pending"`
	Active    int     `json:"active"`
	Retry     int     `json:"retry"`
	Archived  int     `json:"archived"`
	LatencyMS float64 `json:"latency_ms"`
}

// 队列历史有界 + 过期双保险：每分钟一个点，最多留 24 小时，
// 键再挂 26 小时的 TTL。Redis 不会因为它膨胀，重启也不丢。
const (
	queueHistoryMaxPoints = 1440
	queueHistoryTTL       = 26 * time.Hour
)

// queueHistoryLockTTL 是分钟槽位锁的存活时间：比一个槽位（60s）长，
// 保证同一分钟内其它进程一定抢不到；比采样间隔长得多，避免锁残留。
const queueHistoryLockTTL = 90 * time.Second

func queueHistoryKey(queue string) string {
	return "ops:queue:history:" + queue
}

func queueHistorySlotKey(slot int64) string {
	return "ops:queue:history:slot:" + strconv.FormatInt(slot, 10)
}

// pushQueueHistory 把最近一次队列采样压入 Redis 历史。
//
// serve 与 worker 进程都会跑采样循环，多实例下更是每台都在采：
// 用 SETNX 抢分钟槽位，每分钟只有一个进程落盘，趋势图不会出现重复点。
// 抢不到说明别的进程在写，静默跳过——这是分工而不是失败。
func (s *Service) pushQueueHistory(ctx context.Context) {
	if s == nil || s.redis == nil || s.asynqOpt == nil {
		return
	}
	slot := time.Now().Unix() / 60
	won, err := s.redis.SetNX(ctx, queueHistorySlotKey(slot), strconv.Itoa(os.Getpid()), queueHistoryLockTTL).Result()
	if err != nil {
		if s.log != nil {
			s.log.Warn("队列历史槽位锁失败，本轮跳过", "err", err)
		}
		return
	}
	if !won {
		return
	}

	s.lastMu.RLock()
	snap := s.lastQueue
	s.lastMu.RUnlock()
	if !snap.Available {
		return
	}
	for _, q := range snap.Queues {
		point, err := json.Marshal(QueueHistoryPoint{
			TS:        time.Now().Unix(),
			Pending:   q.Pending,
			Active:    q.Active,
			Retry:     q.Retry,
			Archived:  q.Archived,
			LatencyMS: q.LatencyMS,
		})
		if err != nil {
			continue
		}
		pipe := s.redis.Pipeline()
		pipe.LPush(ctx, queueHistoryKey(q.Queue), point)
		pipe.LTrim(ctx, queueHistoryKey(q.Queue), 0, queueHistoryMaxPoints-1)
		pipe.Expire(ctx, queueHistoryKey(q.Queue), queueHistoryTTL)
		if _, err := pipe.Exec(ctx); err != nil && s.log != nil {
			s.log.Warn("写入队列历史失败", "queue", q.Queue, "err", err)
		}
	}
}

// QueueHistory 读取单个队列的历史点，按时间升序返回。
//
// LPUSH + LTRIM 存的是「最新在前」，这里反转一次让调用方拿到的时间轴
// 与直觉一致；个别点解析失败只跳过该点，不整体报错。
func (s *Service) QueueHistory(ctx context.Context, queue string, limit int) ([]QueueHistoryPoint, error) {
	if s == nil || s.redis == nil {
		return []QueueHistoryPoint{}, nil
	}
	if limit <= 0 || limit > queueHistoryMaxPoints {
		limit = queueHistoryMaxPoints
	}
	vals, err := s.redis.LRange(ctx, queueHistoryKey(queue), 0, int64(limit-1)).Result()
	if err != nil {
		return nil, err
	}
	points := make([]QueueHistoryPoint, 0, len(vals))
	for i := len(vals) - 1; i >= 0; i-- {
		var p QueueHistoryPoint
		if json.Unmarshal([]byte(vals[i]), &p) == nil {
			points = append(points, p)
		}
	}
	return points, nil
}
