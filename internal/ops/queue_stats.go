package ops

import (
	"context"
	"sort"
	"strconv"
	"time"

	"github.com/hibiken/asynq"
)

// QueueInfo 是单个队列的快照。
//
// 字段与 Asynq Inspector 的 QueueInfo 一一对应，宁可多采也不要让运维
// 为了一个数字去连 Redis。取不到的字段（如 Paused）曾经缺失，导致
// 「队列被暂停但页面显示正常」——这属于最不该沉默的一类状态。
type QueueInfo struct {
	Queue     string  `json:"queue"`
	Size      int     `json:"size"`
	Pending   int     `json:"pending"`
	Active    int     `json:"active"`
	Scheduled int     `json:"scheduled"`
	Retry     int     `json:"retry"`
	Archived  int     `json:"archived"`
	Completed int     `json:"completed"`
	Processed int     `json:"processed"`
	Failed    int     `json:"failed"`
	LatencyMS float64 `json:"latency_ms"`
	MemoryMB  float64 `json:"memory_mb"`
	// Paused 为 true 表示队列已暂停：任务仍会入队，但不会被消费。
	Paused bool `json:"paused"`
	// Backlog 为 true 表示 Pending+Retry 明显偏高，前端据此标红。
	Backlog bool `json:"backlog"`
}

// WorkerSnapshot 是运行中的 worker 进程。
type WorkerSnapshot struct {
	ID          string    `json:"id"`
	Host        string    `json:"host"`
	PID         int       `json:"pid"`
	Concurrency int       `json:"concurrency"`
	Queues      []string  `json:"queues"`
	Status      string    `json:"status"`
	StartedAt   time.Time `json:"started_at"`
	ActiveTasks int       `json:"active_tasks"`
}

// ScheduleSnapshot 是调度器条目。
type ScheduleSnapshot struct {
	ID   string    `json:"id"`
	Spec string    `json:"spec"`
	Task string    `json:"task"`
	Next time.Time `json:"next"`
	Prev time.Time `json:"prev"`
}

// 队列健康三档，语义与系统信息页的组件健康保持一致。
const (
	QueueHealthHealthy   = "healthy"
	QueueHealthDegraded  = "degraded"
	QueueHealthUnhealthy = "unhealthy"
)

// QueueHealth 是后端给出的队列诊断结论。
//
// 判定放在服务端而不是前端：同一结论还要被性能页、系统信息页的组件健康
// （componentAsynq）以及以后的通知通道复用，各处自行推断必然分叉。
type QueueHealth struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// QueueSnapshot 是队列维度的聚合结果。
type QueueSnapshot struct {
	Available    bool               `json:"available"`
	Reason       string             `json:"reason,omitempty"`
	Health       QueueHealth        `json:"health"`
	Queues       []QueueInfo        `json:"queues"`
	Workers      []WorkerSnapshot   `json:"workers"`
	Schedules    []ScheduleSnapshot `json:"schedules"`
	TotalPending int                `json:"total_pending"`
	TotalFailed  int                `json:"total_failed"`
	// TotalActive / WorkerCapacity 让前端能算出并发占用率：
	// 只有「worker 在跑」不足以下结论，「worker 跑满了」才是。
	TotalActive      int       `json:"total_active"`
	WorkerCapacity   int       `json:"worker_capacity"`
	BacklogThreshold int       `json:"backlog_threshold"`
	CollectedAt      time.Time `json:"collected_at"`
}

// backlogThreshold 是「积压」判定阈值：Pending+Retry 超过它即标红。
const backlogThreshold = 100

// queueInspector 是 CollectQueues / CollectActiveTasks 用到的最小 Asynq 接口。
//
// 抽象出来只为一件事：让「读不到 Redis」以外的分支都能被单测覆盖。
// *asynq.Inspector 天然满足它，生产路径不做任何包装。
type queueInspector interface {
	Queues() ([]string, error)
	GetQueueInfo(queue string) (*asynq.QueueInfo, error)
	Servers() ([]*asynq.ServerInfo, error)
	SchedulerEntries() ([]*asynq.SchedulerEntry, error)
	ListActiveTasks(q string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	ListPendingTasks(q string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	ListScheduledTasks(q string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	ListRetryTasks(q string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	Close() error
}

// UnavailableQueues 构造不可用快照，保证 Reason 与 Health 不会一处有值一处为空。
// 列表一律给空切片而不是 nil：JSON 里是 [] 而不是 null，前端直接 .length 也安全。
func UnavailableQueues(reason string) QueueSnapshot {
	return QueueSnapshot{
		Available: false,
		Reason:    reason,
		Health:    QueueHealth{Status: QueueHealthUnhealthy, Reason: reason},
		Queues:    []QueueInfo{},
		Workers:   []WorkerSnapshot{},
		Schedules: []ScheduleSnapshot{},
	}
}

// CollectQueues 通过 Asynq Inspector 读取队列、worker 与调度器状态。
//
// 只做点查，不扫描全部任务：GetQueueInfo 与 Servers 都是常数级 Redis 读取。
// threshold 是「积压」的判定线，来自 ops/performance 设置；<=0 时退回默认值。
func CollectQueues(ctx context.Context, opt asynq.RedisConnOpt, threshold int) QueueSnapshot {
	if opt == nil {
		return UnavailableQueues("Redis 未配置，队列状态不可用")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	insp := asynq.NewInspector(opt)
	defer func() { _ = insp.Close() }()

	return collectQueues(ctx, insp, threshold)
}

// collectQueues 是可测试的采集主体：依赖注入的 inspector，不碰 Redis 连接。
func collectQueues(ctx context.Context, insp queueInspector, threshold int) QueueSnapshot {
	if threshold <= 0 {
		threshold = backlogThreshold
	}
	names, err := insp.Queues()
	if err != nil {
		return UnavailableQueues("读取队列失败：" + err.Error())
	}
	// 新部署尚未投递任何任务时 Queues() 返回空；这时至少报告 default 队列。
	if len(names) == 0 {
		names = []string{"default"}
	}

	snap := QueueSnapshot{
		Available:        true,
		CollectedAt:      time.Now().UTC(),
		BacklogThreshold: threshold,
		Queues:           make([]QueueInfo, 0, len(names)),
		Workers:          []WorkerSnapshot{},
		Schedules:        []ScheduleSnapshot{},
	}
	for _, name := range names {
		info, err := insp.GetQueueInfo(name)
		if err != nil {
			continue // 单个队列失败不影响其余队列
		}
		snap.Queues = append(snap.Queues, QueueInfo{
			Queue:     name,
			Size:      info.Size,
			Pending:   info.Pending,
			Active:    info.Active,
			Scheduled: info.Scheduled,
			Retry:     info.Retry,
			Archived:  info.Archived,
			Completed: info.Completed,
			Processed: info.Processed,
			Failed:    info.Failed,
			LatencyMS: round2(float64(info.Latency.Microseconds()) / 1000.0),
			MemoryMB:  round2(float64(info.MemoryUsage) / (1 << 20)),
			Paused:    info.Paused,
			Backlog:   info.Pending+info.Retry > threshold,
		})
		snap.TotalPending += info.Pending + info.Retry
		snap.TotalFailed += info.Failed
		snap.TotalActive += info.Active
	}
	// 最糟的排最前：运维打开页面第一眼要看到的是坏掉的那个队列，
	// 而不是 Redis 键的字母序。
	sortQueuesWorstFirst(snap.Queues)

	if servers, err := insp.Servers(); err == nil {
		for _, s := range servers {
			queues := make([]string, 0, len(s.Queues))
			for q := range s.Queues {
				queues = append(queues, q)
			}
			sort.Strings(queues)
			snap.Workers = append(snap.Workers, WorkerSnapshot{
				ID: s.ID, Host: s.Host, PID: s.PID, Concurrency: s.Concurrency,
				Queues: queues, Status: s.Status, StartedAt: s.Started,
				ActiveTasks: len(s.ActiveWorkers),
			})
			snap.WorkerCapacity += s.Concurrency
		}
	}

	if entries, err := insp.SchedulerEntries(); err == nil {
		for _, e := range entries {
			task := ""
			if e.Task != nil {
				task = e.Task.Type()
			}
			snap.Schedules = append(snap.Schedules, ScheduleSnapshot{
				ID: e.ID, Spec: e.Spec, Task: task, Next: e.Next, Prev: e.Prev,
			})
		}
		sort.SliceStable(snap.Schedules, func(i, j int) bool {
			return snap.Schedules[i].Task < snap.Schedules[j].Task
		})
	}

	snap.Health = diagnoseQueues(snap)
	return snap
}

// diagnoseQueues 给出队列链路的诊断结论。
//
// 顺序即重要性：worker 不在 → 周期性任务全停，比积压严重得多；
// 其次是有 worker 却没有调度条目（调度器崩溃或未启动），最后才是积压。
func diagnoseQueues(snap QueueSnapshot) QueueHealth {
	if !snap.Available {
		reason := snap.Reason
		if reason == "" {
			reason = "队列状态不可用"
		}
		return QueueHealth{Status: QueueHealthUnhealthy, Reason: reason}
	}
	if len(snap.Workers) == 0 {
		return QueueHealth{
			Status: QueueHealthDegraded,
			Reason: "没有运行中的 worker，定时任务不会执行",
		}
	}
	if len(snap.Schedules) == 0 {
		// worker 进程在这里同时注册调度器；有 worker 而没有条目，
		// 说明调度器没起来或已退出，任务不会再被排期。
		return QueueHealth{
			Status: QueueHealthDegraded,
			Reason: "worker 在运行，但没有调度条目：周期性任务可能已停止",
		}
	}
	if snap.TotalPending > snap.BacklogThreshold {
		return QueueHealth{
			Status: QueueHealthDegraded,
			Reason: "队列积压 " + strconv.Itoa(snap.TotalPending) + " 个任务（阈值 " + strconv.Itoa(snap.BacklogThreshold) + "）",
		}
	}
	return QueueHealth{Status: QueueHealthHealthy}
}

// sortQueuesWorstFirst 按「待处理+重试」降序，其次失败数降序，最后按名字升序保证稳定。
func sortQueuesWorstFirst(queues []QueueInfo) {
	sort.SliceStable(queues, func(i, j int) bool {
		a, b := queues[i], queues[j]
		ai, bi := a.Pending+a.Retry, b.Pending+b.Retry
		if ai != bi {
			return ai > bi
		}
		if a.Failed != b.Failed {
			return a.Failed > b.Failed
		}
		return a.Queue < b.Queue
	})
}

// ActiveTask 是一个尚未结束的任务（排队、执行中、定时或重试中）。
type ActiveTask struct {
	ID         string    `json:"id"`
	Queue      string    `json:"queue"`
	Type       string    `json:"type"`
	State      string    `json:"state"` // pending | active | scheduled | retry
	Retried    int       `json:"retried"`
	MaxRetry   int       `json:"max_retry"`
	LastError  string    `json:"last_error,omitempty"`
	IsOrphaned bool      `json:"is_orphaned,omitempty"`
	ProcessAt  time.Time `json:"process_at"`
}

// ActiveTaskSnapshot 是活动任务的一次采集结果。
//
// 只列出「还没结束」的任务：scheduled（定时）、retry（重试中）、
// pending/active 分别采集，各取前 limit 条。completed/archived 不进这里——
// 那属于历史，由 ops_task_runs 承担。
type ActiveTaskSnapshot struct {
	Available bool         `json:"available"`
	Reason    string       `json:"reason,omitempty"`
	Items     []ActiveTask `json:"items"`
	Truncated bool         `json:"truncated"`
	// Counts 是各状态实际采集到的条数，与 Items 的分状态计数一致；
	// 因为每队列每状态最多取 limit 条，它不等于队列总数（见 Truncated）。
	Counts map[string]int `json:"counts"`
	At     time.Time      `json:"collected_at"`
}

// 单次采集每个状态的上限，避免任务积压时一次拉取上千条。
const activeTaskPerState = 50

// CollectActiveTasks 读取各队列的 pending / active / scheduled / retry 任务。
//
// 每个队列每个状态只取前 activeTaskPerState 条；是否还有更多靠多取一条
// 判断（取 limit+1 再截断），因此恰好等于 limit 时不会误报截断。
// queue 非空时只采集该队列：队列行的下钻要的就是一个队列的明细。
func CollectActiveTasks(ctx context.Context, opt asynq.RedisConnOpt, queue string, limit int) ActiveTaskSnapshot {
	if opt == nil {
		return ActiveTaskSnapshot{
			Reason: "Redis 未配置，任务队列不可用", Items: []ActiveTask{}, Counts: map[string]int{},
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	insp := asynq.NewInspector(opt)
	defer func() { _ = insp.Close() }()

	return collectActiveTasks(ctx, insp, queue, limit)
}

func collectActiveTasks(ctx context.Context, insp queueInspector, queue string, limit int) ActiveTaskSnapshot {
	if limit <= 0 || limit > activeTaskPerState {
		limit = activeTaskPerState
	}
	snap := ActiveTaskSnapshot{Counts: map[string]int{}, At: time.Now().UTC(), Items: []ActiveTask{}}

	names, err := insp.Queues()
	if err != nil {
		snap.Reason = "读取队列失败：" + err.Error()
		return snap
	}
	snap.Available = true
	if queue != "" {
		// 指定队列时以参数为准：空队列不会出现在 Queues() 里，
		// 若跟着列表走，下钻一个刚清空的队列会得到「队列不存在」。
		names = []string{queue}
	}
	if len(names) == 0 {
		return snap
	}

	type lister struct {
		state string
		list  func(queue string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	}
	states := []lister{
		{"active", insp.ListActiveTasks},
		{"pending", insp.ListPendingTasks},
		{"scheduled", insp.ListScheduledTasks},
		{"retry", insp.ListRetryTasks},
	}
	for _, name := range names {
		for _, st := range states {
			// 多取一条用来判断「还有更多」，再截回 limit。
			tasks, err := st.list(name, asynq.PageSize(limit+1))
			if err != nil {
				continue
			}
			if len(tasks) > limit {
				snap.Truncated = true
				tasks = tasks[:limit]
			}
			for _, t := range tasks {
				snap.Items = append(snap.Items, ActiveTask{
					ID: t.ID, Queue: name, Type: t.Type, State: st.state,
					Retried: t.Retried, MaxRetry: t.MaxRetry,
					LastError: truncate(t.LastErr, 300), IsOrphaned: t.IsOrphaned,
					ProcessAt: t.NextProcessAt,
				})
			}
			snap.Counts[st.state] += len(tasks)
		}
	}
	// active 排在最前，其余按状态分组的顺序已足够；
	// 同状态内按计划执行时间升序，最早的先处理。
	sortActiveTasks(snap.Items)
	return snap
}

// sortActiveTasks 把 active 提前，其余保持采集顺序。
func sortActiveTasks(items []ActiveTask) {
	rank := map[string]int{"active": 0, "retry": 1, "pending": 2, "scheduled": 3}
	sort.SliceStable(items, func(i, j int) bool {
		return rank[items[i].State] < rank[items[j].State]
	})
}

// ActiveTasks 采集活动任务；queue 为空表示全部队列。
func (s *Service) ActiveTasks(ctx context.Context, queue string, limit int) ActiveTaskSnapshot {
	if s == nil {
		return ActiveTaskSnapshot{Reason: "运维服务未启用", Items: []ActiveTask{}, Counts: map[string]int{}}
	}
	return CollectActiveTasks(ctx, s.asynqOpt, queue, limit)
}

// TaskRuns 返回任务历史存储（可能未启用）。
func (s *Service) TaskRuns() *TaskRunStore {
	if s == nil {
		return NewTaskRunStore(nil)
	}
	return s.Tasks.history
}
