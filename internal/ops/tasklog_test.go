package ops

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

func newTestTaskLog(t *testing.T, size int) (*TaskLog, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	return NewTaskLog(rdb, size), mr
}

func TestTaskLogAppendAndListOrder(t *testing.T) {
	log, _ := newTestTaskLog(t, 100)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := log.Append(ctx, TaskEvent{ID: "t" + string(rune('a'+i)), Type: "x", Status: "success"}); err != nil {
			t.Fatal(err)
		}
	}
	items, err := log.List(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("len=%d want 3", len(items))
	}
	// 最新在前：c, b, a
	if items[0].ID != "tc" || items[2].ID != "ta" {
		t.Fatalf("顺序错误: %+v", items)
	}
}

func TestTaskLogTrimsToSize(t *testing.T) {
	log, mr := newTestTaskLog(t, 5)
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		_ = log.Append(ctx, TaskEvent{ID: "id", Type: "x"})
	}
	items, _ := log.List(ctx, 100)
	if len(items) != 5 {
		t.Fatalf("trim 后应保留 5 条，实际 %d", len(items))
	}
	// 键本身必须存在且长度等于容量。
	if n := mr.Exists(taskLogKey); !n {
		t.Fatal("任务日志键不存在")
	}
}

func TestTaskLogFind(t *testing.T) {
	log, _ := newTestTaskLog(t, 100)
	ctx := context.Background()
	_ = log.Append(ctx, TaskEvent{ID: "a", Status: "start"})
	_ = log.Append(ctx, TaskEvent{ID: "b", Status: "success"})
	_ = log.Append(ctx, TaskEvent{ID: "a", Status: "success"})

	got, err := log.Find(ctx, "a", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("find a 应返回 2 条，实际 %d", len(got))
	}
}

func TestTaskLogDisabled(t *testing.T) {
	var log *TaskLog
	if log.Enabled() {
		t.Fatal("nil TaskLog 不应启用")
	}
	if err := log.Append(context.Background(), TaskEvent{}); err != nil {
		t.Fatal(err)
	}
	items, err := log.List(context.Background(), 10)
	if err != nil || len(items) != 0 {
		t.Fatalf("禁用时应返回空列表: %v %v", items, err)
	}

	zero := NewTaskLog(nil, 0)
	if zero.Enabled() {
		t.Fatal("size=0 不应启用")
	}
}

func TestTaskMiddlewareRecordsSuccessAndFailure(t *testing.T) {
	log, mr := newTestTaskLog(t, 100)
	_ = mr
	mw := TaskMiddleware(log)

	ok := mw(asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
		return nil
	}))
	if err := ok.ProcessTask(context.Background(), asynq.NewTask("demo:ok", nil)); err != nil {
		t.Fatal(err)
	}

	fail := mw(asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
		return errTest
	}))
	if err := fail.ProcessTask(context.Background(), asynq.NewTask("demo:fail", nil)); err == nil {
		t.Fatal("失败任务应原样返回错误")
	}

	items, _ := log.List(context.Background(), 100)
	var starts, succ, fails int
	for _, it := range items {
		switch it.Status {
		case "start":
			starts++
		case "success":
			succ++
		case "failure", "retry":
			fails++
		}
	}
	if starts != 2 || succ != 1 || fails != 1 {
		t.Fatalf("记录不完整: starts=%d success=%d failure=%d (%+v)", starts, succ, fails, items)
	}
}

type testErr struct{}

func (testErr) Error() string { return "boom" }

var errTest = testErr{}

func TestTaskMiddlewarePassThroughWhenDisabled(t *testing.T) {
	mw := TaskMiddleware(nil)
	called := false
	h := mw(asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
		called = true
		return nil
	}))
	_ = h.ProcessTask(context.Background(), asynq.NewTask("x", nil))
	if !called {
		t.Fatal("禁用时仍应调用下游 handler")
	}
}

func TestTaskLogClear(t *testing.T) {
	log, _ := newTestTaskLog(t, 10)
	ctx := context.Background()
	_ = log.Append(ctx, TaskEvent{ID: "x"})
	n, err := log.Clear(ctx)
	if err != nil || n != 1 {
		t.Fatalf("clear n=%d err=%v", n, err)
	}
	items, _ := log.List(ctx, 10)
	if len(items) != 0 {
		t.Fatalf("clear 后应为空: %+v", items)
	}
}
