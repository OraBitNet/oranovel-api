package api

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ops"
)

// 队列处置接口。
//
// 这些是运维中心里唯一的写入口：暂停/恢复队列、重试或删除单个任务、
// 批量重试/清理归档任务。全部挂在 ops.tasks.manage 权限与限流之后，
// 每次动作都写审计——「谁在几点把队列停了」必须能查。
//
// 语义约定：
//   - 目标不存在 → 404（可能已被别人处理，前端刷新即可）；
//   - 参数不合法 → 400；
//   - 队列未装配 → 503（不是用户的错）。

// failQueueAction 把 ops 层的错误翻译成信封响应。
func failQueueAction(c *gin.Context, err error) {
	switch {
	case errors.Is(err, ops.ErrQueueTargetNotFound):
		httpx.Fail(c, httpx.NotFound(err.Error()))
	case errors.Is(err, ops.ErrQueueTargetInvalid):
		httpx.Fail(c, httpx.BadRequest("invalid_queue_target", err.Error()))
	case errors.Is(err, ops.ErrQueueStateConflict):
		httpx.Fail(c, httpx.New(http.StatusConflict, "queue_state_conflict", err.Error(), nil))
	case errors.Is(err, ops.ErrQueueUnavailable):
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", err.Error(), nil))
	default:
		httpx.Fail(c, err)
	}
}

// OpsPauseQueue 暂停一个队列。
//
// POST /admin/ops/performance/queues/:queue/pause
func (d *Deps) OpsPauseQueue(c *gin.Context) {
	d.setQueuePaused(c, true)
}

// OpsResumeQueue 恢复一个队列。
//
// POST /admin/ops/performance/queues/:queue/resume
func (d *Deps) OpsResumeQueue(c *gin.Context) {
	d.setQueuePaused(c, false)
}

func (d *Deps) setQueuePaused(c *gin.Context, paused bool) {
	if d.Ops == nil {
		failQueueAction(c, ops.ErrQueueUnavailable)
		return
	}
	queue := c.Param("queue")
	var err error
	action := "ops.queue.pause"
	message := "队列已暂停"
	if paused {
		err = d.Ops.PauseQueue(c.Request.Context(), queue)
	} else {
		action = "ops.queue.resume"
		message = "队列已恢复"
		err = d.Ops.ResumeQueue(c.Request.Context(), queue)
	}
	if err != nil {
		failQueueAction(c, err)
		return
	}
	d.audit(c, action, "queue", queue, nil)
	httpx.OK(c, gin.H{"queue": queue, "paused": paused}, message)
}

// OpsRetryQueueTask 立即重试单个任务。
//
// POST /admin/ops/performance/queues/:queue/tasks/:id/retry
func (d *Deps) OpsRetryQueueTask(c *gin.Context) {
	if d.Ops == nil {
		failQueueAction(c, ops.ErrQueueUnavailable)
		return
	}
	queue, id := c.Param("queue"), c.Param("id")
	if err := d.Ops.RetryTask(c.Request.Context(), queue, id); err != nil {
		failQueueAction(c, err)
		return
	}
	d.audit(c, "ops.queue.task.retry", "queue_task", queue+"/"+id, nil)
	httpx.OK(c, gin.H{"queue": queue, "id": id}, "任务已重新入队")
}

// OpsDeleteQueueTask 删除单个任务（不可撤销）。
//
// DELETE /admin/ops/performance/queues/:queue/tasks/:id
func (d *Deps) OpsDeleteQueueTask(c *gin.Context) {
	if d.Ops == nil {
		failQueueAction(c, ops.ErrQueueUnavailable)
		return
	}
	queue, id := c.Param("queue"), c.Param("id")
	if err := d.Ops.DeleteTask(c.Request.Context(), queue, id); err != nil {
		failQueueAction(c, err)
		return
	}
	d.audit(c, "ops.queue.task.delete", "queue_task", queue+"/"+id, nil)
	httpx.OK(c, gin.H{"queue": queue, "id": id}, "任务已删除")
}

// OpsRetryArchivedTasks 批量重试归档任务，单次最多 ops.ArchiveBatchMax 条。
//
// POST /admin/ops/performance/queues/:queue/archived/retry?limit=50
func (d *Deps) OpsRetryArchivedTasks(c *gin.Context) {
	d.batchArchived(c, false)
}

// OpsPurgeArchivedTasks 批量删除归档任务，单次最多 ops.ArchiveBatchMax 条。
//
// POST /admin/ops/performance/queues/:queue/archived/purge?limit=50
func (d *Deps) OpsPurgeArchivedTasks(c *gin.Context) {
	d.batchArchived(c, true)
}

func (d *Deps) batchArchived(c *gin.Context, remove bool) {
	if d.Ops == nil {
		failQueueAction(c, ops.ErrQueueUnavailable)
		return
	}
	queue := c.Param("queue")
	limit := parsePositiveInt(c.Query("limit"), ops.ArchiveBatchDefault, 1, ops.ArchiveBatchMax)
	var (
		res     ops.ArchiveBatchResult
		err     error
		action  = "ops.queue.archived.retry"
		message = "归档任务已重新入队"
	)
	if remove {
		res, err = d.Ops.PurgeArchived(c.Request.Context(), queue, limit)
		action, message = "ops.queue.archived.purge", "归档任务已删除"
	} else {
		res, err = d.Ops.RetryArchived(c.Request.Context(), queue, limit)
	}
	if err != nil {
		failQueueAction(c, err)
		return
	}
	d.audit(c, action, "queue", queue, map[string]any{
		"processed": res.Processed, "failed": res.Failed, "limit": limit,
	})
	httpx.OK(c, gin.H{
		"queue": queue, "processed": res.Processed, "failed": res.Failed, "limit": limit,
	}, message)
}
