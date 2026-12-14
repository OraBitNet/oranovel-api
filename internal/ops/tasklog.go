package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

// taskLogKey 是任务执行日志的 Redis 列表键。
//
// 用 LPUSH + LTRIM 维持一个有界栈：最新的记录在头部。serve 进程读取它时
// 不需要连 PostgreSQL，worker 也不因为写日志而承担数据库压力。
const taskLogKey = "ops:tasklog"

// TaskEvent 是一次后台任务执行的记录。
type TaskEvent struct {
	// ID 是 asynq 任务 id；同一个任务重试时会保持相同 id。
	ID         string    `json:"id"`
	Queue      string    `json:"queue"`
	Type       string    `json:"type"`
	Status     string    `json:"status"` // start | success | failure | retry
	DurationMS int64     `json:"duration_ms,omitempty"`
	Retried    int       `json:"retried,omitempty"`
	Error      string    `json:"error,omitempty"`
	At         time.Time `json:"at"`
}

// TaskLog 是有界的 Redis 任务日志。
type TaskLog struct {
	rdb  *redis.Client
	size int
	// history 是可选的数据库历史；为 nil 时只写 Redis 与 slog。
	history *TaskRunStore
}

// NewTaskLog 构造任务日志。rdb 为 nil 或 size<=0 时关闭记录（读返回空）。
func NewTaskLog(rdb *redis.Client, size int) *TaskLog {
	if size < 0 {
		size = 0
	}
	return &TaskLog{rdb: rdb, size: size}
}

// WithHistory 挂上数据库历史（链式，装配层调用）。
func (t *TaskLog) WithHistory(store *TaskRunStore) *TaskLog {
	if t != nil {
		t.history = store
	}
	return t
}

// Enabled 报告是否启用。
func (t *TaskLog) Enabled() bool {
	return t != nil && t.rdb != nil && t.size > 0
}

// HistoryEnabled 报告数据库历史是否可用。
func (t *TaskLog) HistoryEnabled() bool {
	return t != nil && t.history.Enabled()
}

// Append 写入一条任务记录。失败只返回错误由调用方决定是否忽略。
func (t *TaskLog) Append(ctx context.Context, ev TaskEvent) error {
	if !t.Enabled() {
		return nil
	}
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	pipe := t.rdb.Pipeline()
	pipe.LPush(ctx, taskLogKey, b)
	pipe.LTrim(ctx, taskLogKey, 0, int64(t.size-1))
	_, err = pipe.Exec(ctx)
	return err
}

// List 返回最近的记录（最新在前）。
func (t *TaskLog) List(ctx context.Context, limit int) ([]TaskEvent, error) {
	if !t.Enabled() {
		return []TaskEvent{}, nil
	}
	if limit <= 0 || limit > t.size {
		limit = t.size
	}
	raw, err := t.rdb.LRange(ctx, taskLogKey, 0, int64(limit-1)).Result()
	if err != nil {
		return nil, err
	}
	out := make([]TaskEvent, 0, len(raw))
	for _, item := range raw {
		var ev TaskEvent
		if err := json.Unmarshal([]byte(item), &ev); err != nil {
			continue // 单条损坏不应让整个列表不可用
		}
		out = append(out, ev)
	}
	return out, nil
}

// Find 按任务 id 返回该任务的所有记录（最新在前）。
func (t *TaskLog) Find(ctx context.Context, id string, limit int) ([]TaskEvent, error) {
	all, err := t.List(ctx, limit)
	if err != nil {
		return nil, err
	}
	out := make([]TaskEvent, 0, 4)
	for _, ev := range all {
		if ev.ID == id {
			out = append(out, ev)
		}
	}
	return out, nil
}

// Clear 清空任务日志（运维操作，需 ops.performance.manage）。
func (t *TaskLog) Clear(ctx context.Context) (int64, error) {
	if !t.Enabled() {
		return 0, nil
	}
	return t.rdb.Del(ctx, taskLogKey).Result()
}

// TaskMiddleware 是 asynq 的 ServeMux 中间件：记录任务开始、成功、失败与重试。
//
// 之所以放在中间件而不是逐任务包装：registerJobs 有二十多个条目，
// 任何一条漏包都会造成监控盲区。中间件对全部任务类型生效。
//
// 双写：Redis 有界列表供近实时视图，数据库历史供筛选、分页与长期保留。
// 两者互不影响，任何一路失败都不能拦住任务本身。
func TaskMiddleware(t *TaskLog) asynq.MiddlewareFunc {
	return func(next asynq.Handler) asynq.Handler {
		return asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
			// nil 或未配置时仍然直通：中间件装上去就该执行下游。
			if t == nil {
				return next.ProcessTask(ctx, task)
			}
			start := time.Now()
			queue := ""
			retried, maxRetry := 0, 0
			if q, ok := asynq.GetQueueName(ctx); ok {
				queue = q
			}
			if n, ok := asynq.GetRetryCount(ctx); ok {
				retried = n
			}
			if n, ok := asynq.GetMaxRetry(ctx); ok {
				maxRetry = n
			}
			id := taskID(ctx)
			host, _ := hostname()

			_ = t.Append(ctx, TaskEvent{
				ID: id, Queue: queue, Type: task.Type(),
				Status: "start", Retried: retried,
			})
			runID := t.history.Start(ctx, id, queue, task.Type(), host, retried)

			err := next.ProcessTask(ctx, task)
			dur := time.Since(start).Milliseconds()

			ev := TaskEvent{
				ID: id, Queue: queue, Type: task.Type(),
				DurationMS: dur, Retried: retried,
			}
			if err != nil {
				ev.Status = "failure"
				// 错误摘要截断，避免一条超长错误把列表项撑爆。
				ev.Error = truncate(taskErrText(err), 500)
				// asynq 的默认重试策略会在失败后自动重排；这里只标注「还会重试」。
				if maxRetry <= 0 || retried+1 < maxRetry {
					ev.Status = "retry"
				}
			} else {
				ev.Status = "success"
			}
			// 任务结束的写入必须脱离已取消的 ctx：超时或停机时 ctx 已经 done，
			// 用它写历史会静默删掉刚刚跑完的那一行。
			doneCtx := context.WithoutCancel(ctx)
			_ = t.Append(doneCtx, ev)
			status := TaskRunSuccess
			if ev.Status == "failure" || ev.Status == "retry" {
				status = TaskRunFailure
			}
			_ = t.history.Finish(doneCtx, runID, status, dur, ev.Error)
			return err
		})
	}
}

// taskID 读取当前任务 id；取不到时用类型 + 时间兜底，保证列表可读。
func taskID(ctx context.Context) string {
	if id, ok := asynq.GetTaskID(ctx); ok {
		return id
	}
	return fmt.Sprintf("unknown-%d", time.Now().UnixNano())
}

func taskErrText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// truncate 按字符截断错误摘要。
//
// 按字节截断会把中文错误切成非法 UTF-8：Redis 能存，PostgreSQL 存不了，
// 于是一条任务失败反而让历史写入失败。按键数截断同时满足两处。
func truncate(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}
