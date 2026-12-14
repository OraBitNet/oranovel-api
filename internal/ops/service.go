package ops

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/config"
)

// Options 是运维服务的装配参数。所有依赖都是可选的：
// 缺数据库时降级为只读内存指标，缺 Redis 时禁用历史与任务日志。
type Options struct {
	Config *config.Config
	Log    *slog.Logger
	DB     *gorm.DB
	Redis  *redis.Client
	Loc    *time.Location
	Ring   *Ring
	// AsynqRedis 是 worker 队列使用的 Redis 连接参数（与业务 Redis 通常是同一个）。
	AsynqRedis asynq.RedisConnOpt
	// NodeRole 标明当前进程是 serve 还是 worker。
	NodeRole string
	// Settings 读取后台设置（ops/performance）。nil 时一律使用默认值。
	Settings SettingReader
}

// SettingReader 读取后台设置；与 novel.PolicyReader 同形，便于装配层直接传入 Facade.Get。
type SettingReader func(ctx context.Context, domain, section, key string, fallback any) any

// Thresholds 是主机资源告警阈值（百分比）。只用于前端呈现，不拦截请求。
type Thresholds struct {
	CPU  int `json:"cpu"`
	Mem  int `json:"mem"`
	Disk int `json:"disk"`
}

// Service 是运维中心的聚合根。
//
// 它持有全部采集器的内存状态，由 app 层调用 Start/Stop 管理生命周期。
// 所有导出方法在依赖缺失时返回零值 + available=false，绝不 panic。
type Service struct {
	cfg *config.Config
	log *slog.Logger
	db  *gorm.DB

	Ring    *Ring
	HTTP    *HTTPMetrics
	DBStats *DBStats
	History *History
	Tasks   *TaskLog
	Nodes   *NodeRegistry

	asynqOpt asynq.RedisConnOpt
	redis    *redis.Client
	settings SettingReader

	startedAt time.Time

	mu      sync.Mutex
	cancel  context.CancelFunc
	stopped bool

	// 采样的最近一次主机与队列结果缓存：Overview 需要同时用到它们，
	// 但各卡片接口又要能独立刷新。
	lastHost  HostStats
	lastQueue QueueSnapshot
	lastMu    sync.RWMutex
}

// New 构造运维服务。
func New(o Options) *Service {
	historyMinutes := 1440
	taskLogSize := 0
	if o.Config != nil {
		historyMinutes = o.Config.Ops.HistoryMinutes
		taskLogSize = o.Config.Ops.TaskLogSize
	}

	s := &Service{
		cfg:       o.Config,
		log:       o.Log,
		db:        o.DB,
		Ring:      o.Ring,
		HTTP:      NewHTTPMetrics(),
		DBStats:   NewDBStats(sqlDBOf(o.DB)),
		History:   NewHistory(historyMinutes),
		Tasks:     NewTaskLog(o.Redis, taskLogSize).WithHistory(NewTaskRunStore(o.DB)),
		redis:     o.Redis,
		asynqOpt:  o.AsynqRedis,
		settings:  o.Settings,
		startedAt: time.Now(),
	}
	if host, err := hostname(); err == nil {
		nodeType := ""
		if o.Config != nil {
			nodeType = o.Config.NodeType
		}
		s.Nodes = NewNodeRegistry(o.Redis, NodeInfo{
			ID:        DeriveNodeID(host, processID(), s.startedAt),
			Role:      o.NodeRole,
			Version:   versionOf(o.Config),
			Hostname:  host,
			PID:       processID(),
			StartedAt: s.startedAt.UTC(),
			NodeType:  nodeType,
			Resources: collectNodeResource(),
		})
	}
	return s
}

// StartedAt 返回服务启动时间。
func (s *Service) StartedAt() time.Time {
	if s == nil {
		return time.Time{}
	}
	return s.startedAt
}

// Start 启动后台采样与节点心跳。可重复调用（幂等）。
func (s *Service) Start(ctx context.Context) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.cancel != nil || s.stopped {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.mu.Unlock()

	if s.Nodes != nil {
		go s.Nodes.Start(ctx)
	}
	interval := s.sampleInterval()
	go s.sampleLoop(ctx, interval)
}

// Stop 停止全部后台协程。
func (s *Service) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.stopped = true
	s.mu.Unlock()
}

func (s *Service) sampleInterval() time.Duration {
	if s.cfg != nil && s.cfg.Ops.SampleInterval > 0 {
		return s.cfg.Ops.SampleInterval
	}
	return 5 * time.Second
}

func (s *Service) sampleLoop(ctx context.Context, interval time.Duration) {
	// 每分钟把「最近一次采样」压入历史；采样本身按 interval 进行。
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	lastHistorySlot := int64(-1)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.safeSample(ctx)
			slot := time.Now().Unix() / 60
			if slot != lastHistorySlot {
				lastHistorySlot = slot
				s.pushHistory()
				// 按队列写 Redis 历史：趋势图按分钟粒度回看 24 小时。
				// 多进程/多实例同时采样，内部用 SETNX 抢分钟槽位去重。
				s.pushQueueHistory(ctx)
			}
		}
	}
}

// safeSample 采集主机与队列状态。任何 panic 都被吞掉并记 Warn——
// 监控组件绝不能拖垮业务进程。
func (s *Service) safeSample(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			if s.log != nil {
				s.log.Warn("运维采样 panic", "panic", r)
			}
		}
	}()
	host := CollectHost()
	var queue QueueSnapshot
	if s.asynqOpt != nil {
		queue = CollectQueues(ctx, s.asynqOpt, s.BacklogThreshold(ctx))
	} else {
		queue = UnavailableQueues("Redis 未配置，队列状态不可用")
	}
	s.lastMu.Lock()
	s.lastHost = host
	s.lastQueue = queue
	s.lastMu.Unlock()
}

func (s *Service) pushHistory() {
	if !s.SamplingEnabled(context.Background()) {
		return
	}
	rt := CollectRuntime()
	var host HostStats
	var queue QueueSnapshot
	s.lastMu.RLock()
	host = s.lastHost
	queue = s.lastQueue
	s.lastMu.RUnlock()
	if !host.Available {
		host = CollectHost()
	}

	p := HistoryPoint{
		TS:           time.Now().Unix(),
		CPU:          host.CPUPercent,
		MemPct:       host.MemUsedPct,
		Goroutines:   rt.Goroutines,
		QPS:          s.HTTP.QPS(),
		P95MS:        s.HTTP.Global().P95MS,
		DBInUse:      s.DBStats.Connections().InUse,
		QueuePending: queue.TotalPending,
	}
	s.History.Add(p)
}

// setting 读取 ops/performance 的一个键；未装配设置或读取失败时返回 fallback。
func (s *Service) setting(ctx context.Context, key string, fallback any) any {
	if s == nil || s.settings == nil {
		return fallback
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if v := s.settings(ctx, "ops", "performance", key, fallback); v != nil {
		return v
	}
	return fallback
}

func (s *Service) settingInt(ctx context.Context, key string, fallback int) int {
	switch v := s.setting(ctx, key, fallback).(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	case string:
		// 设置表里可能是早期写入或手工改过的字符串值；能解析就用，不能才退回默认。
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return fallback
}

// SamplingEnabled 报告是否写入趋势历史（后台「性能监控设置」里的开关）。
func (s *Service) SamplingEnabled(ctx context.Context) bool {
	return Truthy(s.setting(ctx, "sampling_enabled", true))
}

// Thresholds 返回主机资源告警阈值（百分比）。告警只影响前端呈现，不拦截请求。
func (s *Service) Thresholds(ctx context.Context) Thresholds {
	return Thresholds{
		CPU:  s.settingInt(ctx, "cpu_threshold", 90),
		Mem:  s.settingInt(ctx, "mem_threshold", 90),
		Disk: s.settingInt(ctx, "disk_threshold", 95),
	}
}

// Truthy 把设置值（bool / 字符串 / 数字）统一解释成开关。
//
// 设置表以 JSON 存值，bool 之外还可能读到 "true"/1 这类历史写法；
// 无法识别的值一律视为 false，避免监控开关被静默打开。
func Truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "true", "1", "yes", "on":
			return true
		}
	case int:
		return t != 0
	case int64:
		return t != 0
	case float64:
		return t != 0
	}
	return false
}

// Host 返回最近一次主机采样；若采样尚未发生则现场采集一次。
func (s *Service) Host() HostStats {
	if s == nil {
		return HostStats{Available: false, Reason: "运维服务未启用"}
	}
	s.lastMu.RLock()
	h := s.lastHost
	s.lastMu.RUnlock()
	if !h.CollectedAt.IsZero() {
		return h
	}
	return CollectHost()
}

// Queues 返回最近一次队列采样；未采样时现场采集。
//
// 快照由 sampleLoop 每轮刷新，因此这里的缓存最多滞后一个采样间隔；
// 采集失败时缓存本身会变成 Available=false 并带上原因，不会长期返回旧值。
func (s *Service) Queues(ctx context.Context) QueueSnapshot {
	if s == nil {
		return UnavailableQueues("运维服务未启用")
	}
	s.lastMu.RLock()
	q := s.lastQueue
	s.lastMu.RUnlock()
	if !q.CollectedAt.IsZero() {
		return q
	}
	if s.asynqOpt == nil {
		return UnavailableQueues("Redis 未配置，队列状态不可用")
	}
	return CollectQueues(ctx, s.asynqOpt, s.BacklogThreshold(ctx))
}

// ArchiveRetainDays 返回归档任务的保留天数：后台设置优先，环境变量兜底。
//
// 归档是重试耗尽后的失败证据，但 Asynq 会永久保留它。清理作业每天读一次
// 这个值，改设置后下一个周期即生效。
func (s *Service) ArchiveRetainDays(ctx context.Context) int {
	fallback := defaultArchiveRetainDays
	if s != nil && s.cfg != nil && s.cfg.Ops.ArchiveRetainDays > 0 {
		fallback = s.cfg.Ops.ArchiveRetainDays
	}
	if s == nil {
		return fallback
	}
	n := s.settingInt(ctx, "archived_retain_days", fallback)
	if n <= 0 {
		return fallback
	}
	return n
}

// BacklogThreshold 返回积压判定阈值：后台设置里可调，未设置或非法时用默认值。
//
// 阈值随采样缓存一起写入快照，因此改设置后最多一个采样间隔即生效。
func (s *Service) BacklogThreshold(ctx context.Context) int {
	n := s.settingInt(ctx, "backlog_threshold", backlogThreshold)
	if n <= 0 {
		return backlogThreshold
	}
	return n
}

// Redis 返回 Redis 快照。每次调用都实时读取（INFO 很轻）。
func (s *Service) Redis(ctx context.Context) RedisStats {
	if s == nil {
		return RedisStats{Available: false, Reason: "运维服务未启用"}
	}
	return CollectRedis(ctx, s.redis)
}

// ResetStatistics 清空 HTTP、DB、历史统计（不影响业务数据）。
func (s *Service) ResetStatistics() {
	if s == nil {
		return
	}
	s.HTTP.Reset()
	s.DBStats.Reset()
	s.History.Clear()
}

// AsynqOptions 暴露队列连接参数给 handler（读取任务详情用）。
func (s *Service) AsynqOptions() asynq.RedisConnOpt {
	if s == nil {
		return nil
	}
	return s.asynqOpt
}

// DBHandle 返回 GORM 句柄。
func (s *Service) DBHandle() *gorm.DB {
	if s == nil {
		return nil
	}
	return s.db
}
