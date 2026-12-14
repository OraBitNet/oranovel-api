package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// nodeKeyPrefix 是节点心跳键前缀。
//
// 单实例部署下页面只展示本节点；多实例时通过 SCAN 前缀发现其他 serve 进程，
// 只做「谁在线」的展示，不参与选主或任务调度（那是 advisory lock 的职责）。
const nodeKeyPrefix = "ops:node:"

// nodeHeartbeatTTL 是心跳有效期。两次 beat 间隔超过它就视为离线。
const nodeHeartbeatTTL = 45 * time.Second

// NodeInfo 是一个实例的运行信息。
//
// Resources 随心跳一起写进 Redis，所以多实例部署时页面能并排看到每个节点
// 自己的占用；单实例下它就是本机的快照。采集失败的平台（非 Linux）如实
// 标记不可用，前端按「未采集」呈现，不填 0。
type NodeInfo struct {
	ID        string       `json:"id"`
	Role      string       `json:"role"` // serve | worker
	Version   string       `json:"version"`
	Hostname  string       `json:"hostname"`
	PID       int          `json:"pid"`
	StartedAt time.Time    `json:"started_at"`
	LastSeen  time.Time    `json:"last_seen"`
	Status    string       `json:"status"` // online | stale
	Self      bool         `json:"self"`
	NodeType  string       `json:"node_type"` // master | slave
	Resources NodeResource `json:"resources"`
}

// NodeResource 是节点的心跳资源摘要。
//
// 刻意只带百分比与容量，不带 /proc 的原始明细：心跳每 15 秒写一次 Redis，
// 字段越少、消息越小；需要更细的曲线时看性能监控页。
type NodeResource struct {
	Available   bool    `json:"available"`
	Reason      string  `json:"reason,omitempty"`
	CPUPercent  float64 `json:"cpu_percent"`
	MemUsedPct  float64 `json:"mem_used_pct"`
	MemTotalMB  float64 `json:"mem_total_mb"`
	DiskUsedPct float64 `json:"disk_used_pct"`
	DiskTotalGB float64 `json:"disk_total_gb"`
	Goroutines  int64   `json:"goroutines"`
	NumCPU      int     `json:"num_cpu"`
}

// NodeRegistry 用 Redis 维护节点心跳。
type NodeRegistry struct {
	rdb      *redis.Client
	self     NodeInfo
	interval time.Duration
}

// NewNodeRegistry 构造节点注册表。id 建议用 hostname+pid+启动时间派生。
func NewNodeRegistry(rdb *redis.Client, self NodeInfo) *NodeRegistry {
	return &NodeRegistry{rdb: rdb, self: self, interval: 15 * time.Second}
}

// Start 周期写心跳，直到 ctx 取消。
func (n *NodeRegistry) Start(ctx context.Context) {
	if n == nil || n.rdb == nil {
		return
	}
	n.beat(ctx)
	ticker := time.NewTicker(n.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// 主动下线：移除自身的键，避免页面残留。
			delCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = n.rdb.Del(delCtx, nodeKeyPrefix+n.self.ID).Err()
			cancel()
			return
		case <-ticker.C:
			n.beat(ctx)
		}
	}
}

func (n *NodeRegistry) beat(ctx context.Context) {
	// 心跳里带上资源摘要：单实例下页面显示本机，多实例下每个节点各自上报。
	// 采集失败（非 Linux）也要如实带 available=false，而不是沿用上一次的值。
	n.self.Resources = collectNodeResource()
	n.self.LastSeen = time.Now().UTC()
	b, err := json.Marshal(n.self)
	if err != nil {
		return
	}
	c, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = n.rdb.Set(c, nodeKeyPrefix+n.self.ID, b, nodeHeartbeatTTL).Err()
}

// collectNodeResource 采集一次心跳用的资源摘要。
//
// CollectHost 在 Linux 上读取 /proc 与 cgroup（含 150ms 的 CPU 采样窗口），
// 每 15 秒一次可以接受；其他平台直接返回不可用。
func collectNodeResource() NodeResource {
	host := CollectHost()
	rt := CollectRuntime()
	return NodeResource{
		Available:   host.Available,
		Reason:      host.Reason,
		CPUPercent:  host.CPUPercent,
		MemUsedPct:  host.MemUsedPct,
		MemTotalMB:  host.MemTotalMB,
		DiskUsedPct: host.DiskUsedPct,
		DiskTotalGB: host.DiskTotalGB,
		Goroutines:  rt.Goroutines,
		NumCPU:      host.NumCPU,
	}
}

// DeleteStale 删除心跳过期的节点记录，返回删除数量。
//
// 只删 expired 的键：在线节点即使被点到也不会消失，等它下一次心跳自然续上。
// Redis 不可用时返回 0 与 nil（页面显示「没有可清理的」比报错更有用）。
func (n *NodeRegistry) DeleteStale(ctx context.Context) (int, error) {
	if n == nil || n.rdb == nil {
		return 0, nil
	}
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	var deleted int
	var cursor uint64
	for {
		keys, next, err := n.rdb.Scan(c, cursor, nodeKeyPrefix+"*", 200).Result()
		if err != nil {
			return deleted, err
		}
		for _, key := range keys {
			raw, err := n.rdb.Get(c, key).Result()
			if err != nil {
				continue
			}
			var info NodeInfo
			if json.Unmarshal([]byte(raw), &info) != nil {
				continue
			}
			if time.Since(info.LastSeen) <= nodeHeartbeatTTL {
				continue
			}
			if n.rdb.Del(c, key).Err() == nil {
				deleted++
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return deleted, nil
}

// List 返回当前在线的节点（含本节点）。Redis 不可用时只返回本节点。
func (n *NodeRegistry) List(ctx context.Context) []NodeInfo {
	if n == nil {
		return nil
	}
	if n.rdb == nil {
		self := n.self
		self.Status = "online"
		self.Self = true
		return []NodeInfo{self}
	}

	c, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var out []NodeInfo
	var cursor uint64
	for {
		keys, next, err := n.rdb.Scan(c, cursor, nodeKeyPrefix+"*", 200).Result()
		if err != nil {
			break
		}
		for _, key := range keys {
			raw, err := n.rdb.Get(c, key).Result()
			if err != nil {
				continue
			}
			var info NodeInfo
			if json.Unmarshal([]byte(raw), &info) != nil {
				continue
			}
			info.Self = info.ID == n.self.ID
			if time.Since(info.LastSeen) > nodeHeartbeatTTL {
				info.Status = "stale"
			} else {
				info.Status = "online"
			}
			out = append(out, info)
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}

	// 本节点即使 Redis 写入失败也应出现在列表里。
	found := false
	for _, item := range out {
		if item.Self {
			found = true
			break
		}
	}
	if !found {
		self := n.self
		self.Status = "online"
		self.Self = true
		out = append(out, self)
	}
	return out
}

// Self 返回本节点信息。
func (n *NodeRegistry) Self() NodeInfo {
	if n == nil {
		return NodeInfo{}
	}
	self := n.self
	self.Self = true
	self.Status = "online"
	return self
}

// DeriveNodeID 生成稳定的节点标识：hostname-pid-startedAt。
func DeriveNodeID(hostname string, pid int, startedAt time.Time) string {
	return fmt.Sprintf("%s-%d-%s", hostname, pid, strconv.FormatInt(startedAt.Unix(), 36))
}
