package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hibiken/asynq"
)

// fakeInspector 实现 queueInspector，用来在不连 Redis 的前提下覆盖各分支。
//
// 列表方法忽略分页参数并一次性返回全部任务：这样「多取一条判断截断」
// 的逻辑照样被验证（返回 3 条、limit 2 时应截断并置 Truncated）。
type fakeInspector struct {
	queueNames []string
	queueErr   error

	infos   map[string]*asynq.QueueInfo
	infoErr map[string]error

	servers    []*asynq.ServerInfo
	serversErr error

	entries    []*asynq.SchedulerEntry
	entriesErr error

	// tasks 按状态分组，键为 active / pending / scheduled / retry。
	tasks map[string][]*asynq.TaskInfo
	// perQueue 非空时按队列返回，用于验证 queue 过滤；否则各队列共享 tasks。
	perQueue map[string]map[string][]*asynq.TaskInfo
	listErr  map[string]error
	closed   bool
}

func (f *fakeInspector) Queues() ([]string, error) { return f.queueNames, f.queueErr }

func (f *fakeInspector) GetQueueInfo(queue string) (*asynq.QueueInfo, error) {
	if err := f.infoErr[queue]; err != nil {
		return nil, err
	}
	info, ok := f.infos[queue]
	if !ok {
		return nil, errors.New("queue not found: " + queue)
	}
	return info, nil
}

func (f *fakeInspector) Servers() ([]*asynq.ServerInfo, error) { return f.servers, f.serversErr }

func (f *fakeInspector) SchedulerEntries() ([]*asynq.SchedulerEntry, error) {
	return f.entries, f.entriesErr
}

func (f *fakeInspector) list(queue, state string) ([]*asynq.TaskInfo, error) {
	if err := f.listErr[state]; err != nil {
		return nil, err
	}
	if f.perQueue != nil {
		if byState, ok := f.perQueue[queue]; ok {
			return byState[state], nil
		}
		return nil, nil
	}
	return f.tasks[state], nil
}

func (f *fakeInspector) ListActiveTasks(q string, _ ...asynq.ListOption) ([]*asynq.TaskInfo, error) {
	return f.list(q, "active")
}

func (f *fakeInspector) ListPendingTasks(q string, _ ...asynq.ListOption) ([]*asynq.TaskInfo, error) {
	return f.list(q, "pending")
}

func (f *fakeInspector) ListScheduledTasks(q string, _ ...asynq.ListOption) ([]*asynq.TaskInfo, error) {
	return f.list(q, "scheduled")
}

func (f *fakeInspector) ListRetryTasks(q string, _ ...asynq.ListOption) ([]*asynq.TaskInfo, error) {
	return f.list(q, "retry")
}

func (f *fakeInspector) Close() error { f.closed = true; return nil }

// healthyServer 构造一个订阅 default、并发 n 的 worker。
func healthyServer(concurrency, active int) *asynq.ServerInfo {
	workers := make([]*asynq.WorkerInfo, 0, active)
	for i := 0; i < active; i++ {
		workers = append(workers, &asynq.WorkerInfo{})
	}
	return &asynq.ServerInfo{
		ID: "worker-1", Host: "node-a", PID: 100, Concurrency: concurrency,
		Queues: map[string]int{"default": 1}, Status: "running",
		Started: time.Now(), ActiveWorkers: workers,
	}
}

func cronEntry(task string) *asynq.SchedulerEntry {
	return &asynq.SchedulerEntry{
		ID: "entry-" + task, Spec: "@every 1m", Task: asynq.NewTask(task, nil),
		Next: time.Now().Add(time.Minute),
	}
}

func TestCollectQueuesUnavailableWhenQueueListFails(t *testing.T) {
	snap := collectQueues(context.Background(), &fakeInspector{
		queueErr: errors.New("dial tcp: connection refused"),
	}, 0)
	if snap.Available {
		t.Fatal("读取队列失败时必须标记 Available=false")
	}
	if snap.Health.Status != QueueHealthUnhealthy {
		t.Fatalf("Health=%q want %q", snap.Health.Status, QueueHealthUnhealthy)
	}
	if snap.Health.Reason == "" {
		t.Fatal("不可用时 Health.Reason 必须给出原因")
	}
}

func TestCollectQueuesFallsBackToDefaultQueue(t *testing.T) {
	insp := &fakeInspector{
		queueNames: nil,
		infos:      map[string]*asynq.QueueInfo{"default": {Queue: "default"}},
		servers:    []*asynq.ServerInfo{healthyServer(4, 0)},
		entries:    []*asynq.SchedulerEntry{cronEntry("order:expire")},
	}
	snap := collectQueues(context.Background(), insp, 0)
	if len(snap.Queues) != 1 || snap.Queues[0].Queue != "default" {
		t.Fatalf("空队列列表时应兜底为 default，实际 %+v", snap.Queues)
	}
}

func TestCollectQueuesAggregatesAndSortsWorstFirst(t *testing.T) {
	insp := &fakeInspector{
		queueNames: []string{"alpha", "beta", "gamma"},
		infos: map[string]*asynq.QueueInfo{
			"alpha": {Queue: "alpha", Pending: 5, Active: 1, Retry: 0, Failed: 2},
			"beta":  {Queue: "beta", Pending: 120, Active: 2, Retry: 10, Failed: 0, Paused: true},
			"gamma": {Queue: "gamma", Pending: 30, Active: 0, Retry: 5, Failed: 9},
		},
		servers: []*asynq.ServerInfo{healthyServer(8, 3)},
		entries: []*asynq.SchedulerEntry{cronEntry("order:expire")},
	}
	snap := collectQueues(context.Background(), insp, 0)

	if got := snap.TotalPending; got != 170 {
		t.Fatalf("TotalPending=%d want 170", got)
	}
	if got := snap.TotalFailed; got != 11 {
		t.Fatalf("TotalFailed=%d want 11", got)
	}
	if got := snap.TotalActive; got != 3 {
		t.Fatalf("TotalActive=%d want 3", got)
	}
	if got := snap.WorkerCapacity; got != 8 {
		t.Fatalf("WorkerCapacity=%d want 8", got)
	}

	order := []string{snap.Queues[0].Queue, snap.Queues[1].Queue, snap.Queues[2].Queue}
	want := []string{"beta", "gamma", "alpha"}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("队列应按积压降序，实际顺序 %v", order)
		}
	}
	if !snap.Queues[0].Backlog {
		t.Fatal("beta 待处理+重试 130 应标记积压")
	}
	if !snap.Queues[0].Paused {
		t.Fatal("beta 的 Paused 必须被采集到（否则暂停队列看起来一切正常）")
	}
	if snap.Queues[1].Backlog {
		t.Fatal("gamma 待处理+重试 35 不应标记积压")
	}
}

func TestCollectQueuesSkipsBrokenQueue(t *testing.T) {
	insp := &fakeInspector{
		queueNames: []string{"bad", "good"},
		infos:      map[string]*asynq.QueueInfo{"good": {Queue: "good", Pending: 3}},
		infoErr:    map[string]error{"bad": errors.New("boom")},
		servers:    []*asynq.ServerInfo{healthyServer(4, 0)},
		entries:    []*asynq.SchedulerEntry{cronEntry("order:expire")},
	}
	snap := collectQueues(context.Background(), insp, 0)
	if len(snap.Queues) != 1 || snap.Queues[0].Queue != "good" {
		t.Fatalf("单个队列读取失败不应影响其余队列，实际 %+v", snap.Queues)
	}
	if snap.TotalPending != 3 {
		t.Fatalf("TotalPending=%d want 3", snap.TotalPending)
	}
}

func TestDiagnoseQueuesOrdering(t *testing.T) {
	base := QueueSnapshot{Available: true, BacklogThreshold: backlogThreshold}

	// worker 缺席优先于积压：定时任务全停比堆任务更严重。
	noWorker := base
	noWorker.TotalPending = backlogThreshold + 50
	if got := diagnoseQueues(noWorker); got.Status != QueueHealthDegraded || got.Reason == "" ||
		!strings.Contains(got.Reason, "worker") {
		t.Fatalf("无 worker 时应给出 worker 相关降级，实际 %+v", got)
	}

	// 有 worker 但无调度条目：调度器没起来或已退出。
	noCron := base
	noCron.Workers = []WorkerSnapshot{{ID: "w1", Concurrency: 4}}
	if got := diagnoseQueues(noCron); got.Status != QueueHealthDegraded || !strings.Contains(got.Reason, "调度") {
		t.Fatalf("缺调度条目时应降级，实际 %+v", got)
	}

	// 三者齐备但积压超阈值。
	backlog := base
	backlog.Workers = []WorkerSnapshot{{ID: "w1", Concurrency: 4}}
	backlog.Schedules = []ScheduleSnapshot{{ID: "e1", Task: "t"}}
	backlog.TotalPending = backlogThreshold + 1
	if got := diagnoseQueues(backlog); got.Status != QueueHealthDegraded || !strings.Contains(got.Reason, "积压") {
		t.Fatalf("超阈值应报告积压，实际 %+v", got)
	}

	healthy := backlog
	healthy.TotalPending = 1
	if got := diagnoseQueues(healthy); got.Status != QueueHealthHealthy || got.Reason != "" {
		t.Fatalf("正常状态不应带原因，实际 %+v", got)
	}
}

func TestCollectActiveTasksTruncation(t *testing.T) {
	three := []*asynq.TaskInfo{
		{ID: "1", Type: "a"}, {ID: "2", Type: "a"}, {ID: "3", Type: "a"},
	}
	ctx := context.Background()

	// 返回条数超过 limit：置 Truncated 并截回 limit。
	snap := collectActiveTasks(ctx, &fakeInspector{
		queueNames: []string{"default"},
		tasks:      map[string][]*asynq.TaskInfo{"pending": three},
	}, "", 2)
	if !snap.Truncated {
		t.Fatal("超过 limit 时必须标记截断")
	}
	if len(snap.Items) != 2 || snap.Counts["pending"] != 2 {
		t.Fatalf("items=%d counts=%v", len(snap.Items), snap.Counts)
	}

	// 恰好等于 limit：不应误报截断（旧实现用 >= 会误报）。
	snap = collectActiveTasks(ctx, &fakeInspector{
		queueNames: []string{"default"},
		tasks:      map[string][]*asynq.TaskInfo{"pending": three[:2]},
	}, "", 2)
	if snap.Truncated {
		t.Fatal("恰好 limit 条不应标记截断")
	}
}

func TestSortActiveTasksPutsActiveFirst(t *testing.T) {
	items := []ActiveTask{
		{ID: "p", State: "pending"},
		{ID: "s", State: "scheduled"},
		{ID: "a", State: "active"},
		{ID: "r", State: "retry"},
	}
	sortActiveTasks(items)
	want := []string{"a", "r", "p", "s"}
	for i := range want {
		if items[i].ID != want[i] {
			t.Fatalf("排序结果=%v want %v", items, want)
		}
	}
}

func TestCollectQueuesUsesConfiguredThreshold(t *testing.T) {
	insp := &fakeInspector{
		queueNames: []string{"default"},
		infos:      map[string]*asynq.QueueInfo{"default": {Queue: "default", Pending: 20}},
		servers:    []*asynq.ServerInfo{healthyServer(4, 0)},
		entries:    []*asynq.SchedulerEntry{cronEntry("order:expire")},
	}
	// 阈值 10 时 20 个待处理即积压；用默认 100 则不会。
	snap := collectQueues(context.Background(), insp, 10)
	if snap.BacklogThreshold != 10 {
		t.Fatalf("BacklogThreshold=%d want 10", snap.BacklogThreshold)
	}
	if !snap.Queues[0].Backlog {
		t.Fatal("阈值 10 时 20 个待处理应标记积压")
	}
	if snap.Health.Status != QueueHealthDegraded {
		t.Fatalf("超过自定义阈值应降级，实际 %+v", snap.Health)
	}

	loose := collectQueues(context.Background(), insp, 1000)
	if loose.Queues[0].Backlog {
		t.Fatal("阈值 1000 时 20 个待处理不应标记积压")
	}
}

func TestCollectActiveTasksFiltersByQueue(t *testing.T) {
	insp := &fakeInspector{
		queueNames: []string{"alpha", "beta"},
		perQueue: map[string]map[string][]*asynq.TaskInfo{
			"alpha": {"pending": {{ID: "a1", Type: "t"}}},
			"beta":  {"pending": {{ID: "b1", Type: "t"}, {ID: "b2", Type: "t"}}},
		},
	}
	snap := collectActiveTasks(context.Background(), insp, "beta", 50)
	if len(snap.Items) != 2 {
		t.Fatalf("只应返回 beta 的 2 条，实际 %d", len(snap.Items))
	}
	for _, it := range snap.Items {
		if it.Queue != "beta" {
			t.Fatalf("混入了其它队列的任务：%+v", it)
		}
	}

	// 空队列也要能下钻：Queues() 里没有它时按参数采集，不报错。
	empty := collectActiveTasks(context.Background(), insp, "gamma", 50)
	if !empty.Available || len(empty.Items) != 0 {
		t.Fatalf("空队列应返回可用且无任务，实际 %+v", empty)
	}
}
