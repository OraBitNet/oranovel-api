package ops

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisStats 是 Redis 的只读健康与容量快照。
type RedisStats struct {
	Available           bool      `json:"available"`
	Reason              string    `json:"reason,omitempty"`
	LatencyMS           float64   `json:"latency_ms"`
	Version             string    `json:"version,omitempty"`
	UsedMemoryMB        float64   `json:"used_memory_mb"`
	PeakMemoryMB        float64   `json:"peak_memory_mb"`
	MaxMemoryMB         float64   `json:"max_memory_mb"`
	ConnectedClients    int64     `json:"connected_clients"`
	BlockedClients      int64     `json:"blocked_clients"`
	TotalCommands       int64     `json:"total_commands_processed"`
	KeyspaceHits        int64     `json:"keyspace_hits"`
	KeyspaceMisses      int64     `json:"keyspace_misses"`
	HitRatePct          float64   `json:"hit_rate_pct"`
	ExpiredKeys         int64     `json:"expired_keys"`
	EvictedKeys         int64     `json:"evicted_keys"`
	RejectedConnections int64     `json:"rejected_connections"`
	UptimeDays          float64   `json:"uptime_days"`
	CollectedAt         time.Time `json:"collected_at"`
}

// CollectRedis 读取 Redis INFO。任何权限/版本问题都降级为 available=false，
// 绝不向上返回错误——Redis 故障时页面其余指标必须照常展示。
func CollectRedis(ctx context.Context, rdb *redis.Client) RedisStats {
	if rdb == nil {
		return RedisStats{Available: false, Reason: "未配置 Redis"}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	start := time.Now()
	info, err := rdb.Info(ctx, "memory", "stats", "clients", "server").Result()
	if err != nil {
		return RedisStats{Available: false, Reason: "INFO 命令失败：" + err.Error()}
	}
	latency := float64(time.Since(start).Microseconds()) / 1000.0

	kv := parseInfo(info)
	st := RedisStats{
		Available:           true,
		LatencyMS:           round2(latency),
		Version:             kv["redis_version"],
		UsedMemoryMB:        round2(atoiF(kv["used_memory"]) / (1 << 20)),
		PeakMemoryMB:        round2(atoiF(kv["used_memory_peak"]) / (1 << 20)),
		MaxMemoryMB:         round2(atoiF(kv["maxmemory"]) / (1 << 20)),
		ConnectedClients:    atoiI(kv["connected_clients"]),
		BlockedClients:      atoiI(kv["blocked_clients"]),
		TotalCommands:       atoiI(kv["total_commands_processed"]),
		KeyspaceHits:        atoiI(kv["keyspace_hits"]),
		KeyspaceMisses:      atoiI(kv["keyspace_misses"]),
		ExpiredKeys:         atoiI(kv["expired_keys"]),
		EvictedKeys:         atoiI(kv["evicted_keys"]),
		RejectedConnections: atoiI(kv["rejected_connections"]),
		UptimeDays:          round2(atoiF(kv["uptime_in_seconds"]) / 86400),
		CollectedAt:         time.Now().UTC(),
	}
	hits, misses := st.KeyspaceHits, st.KeyspaceMisses
	if hits+misses > 0 {
		st.HitRatePct = round2(float64(hits) / float64(hits+misses) * 100)
	}
	return st
}

// parseInfo 把 INFO 文本解析成 key→value。
func parseInfo(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.IndexByte(line, ':')
		if idx <= 0 {
			continue
		}
		out[line[:idx]] = line[idx+1:]
	}
	return out
}

func atoiF(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return v
}

func atoiI(s string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0
	}
	return v
}
