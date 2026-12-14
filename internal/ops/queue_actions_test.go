package ops

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hibiken/asynq"
)

// fakeAdmin 记录收到的处置动作，并按需注入错误。
type fakeAdmin struct {
	paused    []string
	unpaused  []string
	runCalls  []string
	deleteLog []string
	archived  []*asynq.TaskInfo
	// archivedByQueue 非空时按队列返回，用于验证清理是按队列独立进行的。
	archivedByQueue map[string][]*asynq.TaskInfo

	queueNames []string
	queueErr   error

	pauseErr  error
	runErr    error
	runErrFor map[string]error
	deleteErr error
	listErr   error
	closed    bool
}

func (f *fakeAdmin) Queues() ([]string, error) { return f.queueNames, f.queueErr }

func (f *fakeAdmin) PauseQueue(queue string) error {
	if f.pauseErr != nil {
		return f.pauseErr
	}
	f.paused = append(f.paused, queue)
	return nil
}

func (f *fakeAdmin) UnpauseQueue(queue string) error {
	f.unpaused = append(f.unpaused, queue)
	return nil
}

func (f *fakeAdmin) ListArchivedTasks(queue string, _ ...asynq.ListOption) ([]*asynq.TaskInfo, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	source := f.archived
	if f.archivedByQueue != nil {
		source = f.archivedByQueue[queue]
	}
	// 返回副本：DeleteTask 会修改底层列表，让调用方的 range 与它互不干扰。
	return append([]*asynq.TaskInfo(nil), source...), nil
}

func (f *fakeAdmin) RunTask(queue, id string) error {
	if err, ok := f.runErrFor[id]; ok {
		return err
	}
	if f.runErr != nil {
		return f.runErr
	}
	f.runCalls = append(f.runCalls, queue+"/"+id)
	return nil
}

func (f *fakeAdmin) DeleteTask(queue, id string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleteLog = append(f.deleteLog, queue+"/"+id)
	// 真实 Redis 删掉任务后不会再被列出来；假实现也要跟着移除，
	// 否则批量清理会反复列到同一条，测不出「清完即停」。
	removeFrom := func(tasks []*asynq.TaskInfo) []*asynq.TaskInfo {
		for i, t := range tasks {
			if t.ID == id {
				return append(tasks[:i], tasks[i+1:]...)
			}
		}
		return tasks
	}
	if f.archivedByQueue != nil {
		f.archivedByQueue[queue] = removeFrom(f.archivedByQueue[queue])
	} else {
		f.archived = removeFrom(f.archived)
	}
	return nil
}

func (f *fakeAdmin) Close() error { f.closed = true; return nil }

func TestSetQueuePausedValidatesAndCalls(t *testing.T) {
	admin := &fakeAdmin{}
	if err := setQueuePausedAction(admin, "default", true); err != nil {
		t.Fatalf("暂停失败：%v", err)
	}
	if len(admin.paused) != 1 || admin.paused[0] != "default" {
		t.Fatalf("未调用 PauseQueue：%+v", admin.paused)
	}
	if err := setQueuePausedAction(admin, "default", false); err != nil {
		t.Fatalf("恢复失败：%v", err)
	}
	if len(admin.unpaused) != 1 {
		t.Fatalf("未调用 UnpauseQueue：%+v", admin.unpaused)
	}

	// 非法队列名必须在触达 Redis 之前被挡下。
	for _, bad := range []string{"", "with space", "queue/../x", "长到不合理的名字xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"} {
		if err := setQueuePausedAction(admin, bad, true); !errors.Is(err, ErrQueueTargetInvalid) {
			t.Fatalf("队列名 %q 应被拒绝，实际 %v", bad, err)
		}
	}
	if len(admin.paused) != 1 {
		t.Fatal("非法队列名不应触达 Asynq")
	}
}

func TestQueueActionMapsNotFound(t *testing.T) {
	admin := &fakeAdmin{pauseErr: asynq.ErrQueueNotFound}
	if err := setQueuePausedAction(admin, "ghost", true); !errors.Is(err, ErrQueueTargetNotFound) {
		t.Fatalf("队列不存在应映射为 not found，实际 %v", err)
	}

	admin = &fakeAdmin{runErr: asynq.ErrTaskNotFound}
	if err := retryTaskAction(admin, "default", "task-1"); !errors.Is(err, ErrQueueTargetNotFound) {
		t.Fatalf("任务不存在应映射为 not found，实际 %v", err)
	}

	// 其它错误原样上抛，交给 handler 按 500 处理，不要伪装成 404。
	boom := errors.New("redis timeout")
	admin = &fakeAdmin{deleteErr: boom}
	if err := deleteTaskAction(admin, "default", "task-1"); !errors.Is(err, boom) {
		t.Fatalf("未知错误应原样返回，实际 %v", err)
	}
}

func TestQueueActionMapsStateConflict(t *testing.T) {
	// Asynq 对「已在执行/已在排队」的任务回 FailedPrecondition，文案固定。
	for _, msg := range []string{"asynq: task is already running", "asynq: task is already in pending state"} {
		admin := &fakeAdmin{runErr: errors.New(msg)}
		err := retryTaskAction(admin, "default", "task-1")
		if !errors.Is(err, ErrQueueStateConflict) {
			t.Fatalf("%q 应映射为状态冲突，实际 %v", msg, err)
		}
	}
}

func TestPauseIsIdempotentWhenAlreadyPaused(t *testing.T) {
	// 两个管理员同时点暂停时，后一个不该收到报错。
	admin := &fakeAdmin{pauseErr: errors.New(`queue "default" is already paused`)}
	if err := setQueuePausedAction(admin, "default", true); err != nil {
		t.Fatalf("已暂停的队列再暂停应视为成功，实际 %v", err)
	}
}

func TestRetryAndDeleteTaskValidateID(t *testing.T) {
	admin := &fakeAdmin{}
	if err := retryTaskAction(admin, "default", ""); !errors.Is(err, ErrQueueTargetInvalid) {
		t.Fatalf("空任务 ID 应被拒绝，实际 %v", err)
	}
	if err := deleteTaskAction(admin, "default", ""); !errors.Is(err, ErrQueueTargetInvalid) {
		t.Fatalf("空任务 ID 应被拒绝，实际 %v", err)
	}
	if len(admin.runCalls)+len(admin.deleteLog) != 0 {
		t.Fatal("校验失败时不应触达 Asynq")
	}
}

func TestBatchArchivedCountsPartialFailure(t *testing.T) {
	admin := &fakeAdmin{
		archived:  []*asynq.TaskInfo{{ID: "ok-1"}, {ID: "gone"}, {ID: "ok-2"}},
		runErrFor: map[string]error{"gone": asynq.ErrTaskNotFound},
	}
	res, err := batchArchivedAction(admin, "default", 10, false)
	if err != nil {
		t.Fatalf("批量重试不应整批失败：%v", err)
	}
	if res.Processed != 2 || res.Failed != 1 {
		t.Fatalf("结果 = %+v，期望 2 成功 1 失败", res)
	}
	if len(admin.deleteLog) != 0 {
		t.Fatal("重试模式不应调用 DeleteTask")
	}

	purge := &fakeAdmin{archived: []*asynq.TaskInfo{{ID: "a"}, {ID: "b"}}}
	res, err = batchArchivedAction(purge, "default", 10, true)
	if err != nil || res.Processed != 2 || res.Failed != 0 {
		t.Fatalf("清理结果 = %+v err=%v", res, err)
	}
	if len(purge.deleteLog) != 2 || len(purge.runCalls) != 0 {
		t.Fatalf("清理模式应逐条删除：delete=%v run=%v", purge.deleteLog, purge.runCalls)
	}
}

func TestBatchArchivedClampsLimit(t *testing.T) {
	// limit 超上限时应被夹到 ArchiveBatchMax，而不是原样交给 Asynq。
	admin := &fakeAdmin{}
	if _, err := batchArchivedAction(admin, "default", ArchiveBatchMax*10, true); err != nil {
		t.Fatalf("超上限不应报错：%v", err)
	}
	if _, err := batchArchivedAction(admin, "default", -5, true); err != nil {
		t.Fatalf("负数 limit 应退回默认值：%v", err)
	}
}

func TestQueueActionsRequireRedis(t *testing.T) {
	var s *Service
	if err := s.PauseQueue(context.Background(), "default"); !errors.Is(err, ErrQueueUnavailable) {
		t.Fatalf("未装配的运维服务应返回不可用，实际 %v", err)
	}
	if _, err := (&Service{}).RetryArchived(context.Background(), "default", 10); !errors.Is(err, ErrQueueUnavailable) {
		t.Fatalf("缺少 asynq 连接应返回不可用，实际 %v", err)
	}
}

func TestQueueActionsRespectCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := (&Service{}).PauseQueue(ctx, "default"); !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消的 context 应先返回，实际 %v", err)
	}
}

func TestPurgeArchivedOlderThanOnlyDeletesExpired(t *testing.T) {
	now := time.Now().UTC()
	admin := &fakeAdmin{
		queueNames: []string{"default"},
		archived: []*asynq.TaskInfo{
			{ID: "old-1", LastFailedAt: now.AddDate(0, 0, -10)},
			{ID: "old-2", LastFailedAt: now.AddDate(0, 0, -8)},
			{ID: "fresh", LastFailedAt: now.AddDate(0, 0, -2)},
			{ID: "unknown-age", LastFailedAt: time.Time{}},
		},
	}
	cutoff := now.AddDate(0, 0, -7)
	deleted, err := purgeArchivedOlderThanAction(admin, cutoff, 100)
	if err != nil {
		t.Fatalf("清理失败：%v", err)
	}
	if deleted["default"] != 2 {
		t.Fatalf("应只删 2 条过期归档，实际 %+v", deleted)
	}
	want := []string{"default/old-1", "default/old-2"}
	for i, key := range want {
		if i >= len(admin.deleteLog) || admin.deleteLog[i] != key {
			t.Fatalf("删除顺序/内容不符：%v", admin.deleteLog)
		}
	}
}

func TestPurgeArchivedOlderThanIsPerQueueAndBounded(t *testing.T) {
	old := time.Now().UTC().AddDate(0, 0, -30)
	// 两个队列都要清；假实现会把删掉的任务从各自列表移除，清完即停。
	admin := &fakeAdmin{
		queueNames: []string{"default", "io"},
		archivedByQueue: map[string][]*asynq.TaskInfo{
			"default": {{ID: "a1", LastFailedAt: old}, {ID: "a2", LastFailedAt: old}},
			"io":      {{ID: "b1", LastFailedAt: old}, {ID: "b2", LastFailedAt: old}},
		},
	}
	deleted, err := purgeArchivedOlderThanAction(admin, time.Now().UTC().AddDate(0, 0, -7), 2)
	if err != nil {
		t.Fatalf("清理失败：%v", err)
	}
	if deleted["default"] != 2 || deleted["io"] != 2 {
		t.Fatalf("每个队列都应独立清理，实际 %+v", deleted)
	}
}

func TestPurgeArchivedOlderThanQueueListFailure(t *testing.T) {
	admin := &fakeAdmin{queueErr: errors.New("redis down")}
	if _, err := purgeArchivedOlderThanAction(admin, time.Now(), 100); err == nil {
		t.Fatal("读不到队列列表时必须报错，不能静默返回「清理完成」")
	}
}
