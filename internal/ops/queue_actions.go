package ops

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/hibiken/asynq"
)

// 队列处置的错误分类。handler 据此决定状态码：
// 「任务已经不在了」「你传的参数不对」「队列根本没接上」是三种不同的答复。
var (
	// ErrQueueTargetNotFound 表示队列或任务不存在（可能已被别的运维处理掉）。
	ErrQueueTargetNotFound = errors.New("队列或任务不存在")
	// ErrQueueTargetInvalid 表示参数不合法。
	ErrQueueTargetInvalid = errors.New("队列或任务参数不合法")
	// ErrQueueStateConflict 表示任务当前状态不允许该操作（例如已在执行却要求重试）。
	ErrQueueStateConflict = errors.New("任务状态不允许该操作")
	// ErrQueueUnavailable 表示运维服务或 Redis 未装配。
	ErrQueueUnavailable = errors.New("队列未连接")
)

// queueAdmin 是把 Asynq 的写操作抽出来的最小接口，用途与 queueInspector 相同：
// 让处置逻辑能在没有 Redis 的情况下被测试，生产路径直接用 *asynq.Inspector。
type queueAdmin interface {
	Queues() ([]string, error)
	PauseQueue(queue string) error
	UnpauseQueue(queue string) error
	ListArchivedTasks(queue string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	RunTask(queue, id string) error
	DeleteTask(queue, id string) error
	Close() error
}

// 队列名的合法字符：与 Asynq 内部的键命名保持一致，挡掉拼错或注入的怪名字。
var queueNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// ArchiveBatchResult 是批量处置的结果。失败数不为 0 时前端要如实显示，
// 否则「清理了 3 条」会掩盖另外 7 条没动的事实。
type ArchiveBatchResult struct {
	Processed int `json:"processed"`
	Failed    int `json:"failed"`
}

// 一次批量处置的规模限制：不用 Asynq 的 *AllArchivedTasks 就是为了有上限。
const (
	ArchiveBatchDefault = 50
	ArchiveBatchMax     = 200
)

func validateQueueName(queue string) error {
	if !queueNamePattern.MatchString(queue) {
		return fmt.Errorf("%w：队列名 %q", ErrQueueTargetInvalid, queue)
	}
	return nil
}

// ValidateQueueName 是队列名校验的导出版本，供 HTTP 层在拼 Redis 键之前
// 拦掉拼错或注入的怪名字（如按队列名读历史趋势）。
func ValidateQueueName(queue string) error {
	return validateQueueName(queue)
}

func validateTaskID(id string) error {
	if id == "" || len(id) > 128 {
		return fmt.Errorf("%w：任务 ID 为空或过长", ErrQueueTargetInvalid)
	}
	return nil
}

// withAdmin 打开一个 Inspector 并交给 fn。
//
// Asynq 的 Inspector 方法不接受 context（内部自带超时），因此调用方传入的
// ctx 只用于进入前判断是否已取消，不参与单次 Redis 调用的超时控制。
func (s *Service) withAdmin(fn func(queueAdmin) error) error {
	if s == nil || s.asynqOpt == nil {
		return ErrQueueUnavailable
	}
	insp := asynq.NewInspector(s.asynqOpt)
	defer func() { _ = insp.Close() }()
	return fn(insp)
}

// PauseQueue 暂停队列：任务仍可入队，但不会被消费。
func (s *Service) PauseQueue(ctx context.Context, queue string) error {
	return s.setQueuePaused(ctx, queue, true)
}

// ResumeQueue 恢复队列消费。
func (s *Service) ResumeQueue(ctx context.Context, queue string) error {
	return s.setQueuePaused(ctx, queue, false)
}

func (s *Service) setQueuePaused(ctx context.Context, queue string, paused bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.withAdmin(func(admin queueAdmin) error {
		return setQueuePausedAction(admin, queue, paused)
	})
}

// RetryTask 把单个任务立即回到待处理队列（适用于 retry / scheduled / archived）。
func (s *Service) RetryTask(ctx context.Context, queue, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.withAdmin(func(admin queueAdmin) error {
		return retryTaskAction(admin, queue, id)
	})
}

// DeleteTask 删除单个任务，不可撤销。
func (s *Service) DeleteTask(ctx context.Context, queue, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.withAdmin(func(admin queueAdmin) error {
		return deleteTaskAction(admin, queue, id)
	})
}

// RetryArchived 批量把归档任务放回队列，最多 limit 条。
func (s *Service) RetryArchived(ctx context.Context, queue string, limit int) (ArchiveBatchResult, error) {
	return s.batchArchived(ctx, queue, limit, false)
}

// PurgeArchived 批量删除归档任务，最多 limit 条。
func (s *Service) PurgeArchived(ctx context.Context, queue string, limit int) (ArchiveBatchResult, error) {
	return s.batchArchived(ctx, queue, limit, true)
}

func (s *Service) batchArchived(ctx context.Context, queue string, limit int, remove bool) (ArchiveBatchResult, error) {
	var res ArchiveBatchResult
	if err := ctx.Err(); err != nil {
		return res, err
	}
	err := s.withAdmin(func(admin queueAdmin) error {
		var err error
		res, err = batchArchivedAction(admin, queue, limit, remove)
		return err
	})
	return res, err
}

/* ---------- 以下是纯函数：只依赖 queueAdmin，便于单测覆盖每个分支 ---------- */

func setQueuePausedAction(admin queueAdmin, queue string, paused bool) error {
	if err := validateQueueName(queue); err != nil {
		return err
	}
	if paused {
		err := admin.PauseQueue(queue)
		// 已经暂停时 Asynq 会回一个错误，但对操作者来说目标状态已经达成：
		// 两个管理员同时点「暂停」不该让其中一个人看到报错。
		if isAlreadyPaused(err) {
			return nil
		}
		return classifyQueueError(err)
	}
	return classifyQueueError(admin.UnpauseQueue(queue))
}

func retryTaskAction(admin queueAdmin, queue, id string) error {
	if err := validateQueueName(queue); err != nil {
		return err
	}
	if err := validateTaskID(id); err != nil {
		return err
	}
	return classifyQueueError(admin.RunTask(queue, id))
}

func deleteTaskAction(admin queueAdmin, queue, id string) error {
	if err := validateQueueName(queue); err != nil {
		return err
	}
	if err := validateTaskID(id); err != nil {
		return err
	}
	return classifyQueueError(admin.DeleteTask(queue, id))
}

// batchArchivedAction 逐条处置归档任务。
//
// 不用 Asynq 的 RunAllArchivedTasks / DeleteAllArchivedTasks：那两个没有上限，
// 一次可能把上万条任务同时推回队列，或在一次误点里删光全部证据。
func batchArchivedAction(admin queueAdmin, queue string, limit int, remove bool) (ArchiveBatchResult, error) {
	var res ArchiveBatchResult
	if err := validateQueueName(queue); err != nil {
		return res, err
	}
	if limit <= 0 {
		limit = ArchiveBatchDefault
	}
	if limit > ArchiveBatchMax {
		limit = ArchiveBatchMax
	}

	tasks, err := admin.ListArchivedTasks(queue, asynq.PageSize(limit))
	if err != nil {
		return res, classifyQueueError(err)
	}
	for _, t := range tasks {
		var opErr error
		if remove {
			opErr = admin.DeleteTask(queue, t.ID)
		} else {
			opErr = admin.RunTask(queue, t.ID)
		}
		if opErr != nil {
			// 单条失败（刚好被执行、或被并发的另一次处置带走）不阻断整批，
			// 但必须计入 Failed，让调用方知道这批没处理干净。
			res.Failed++
			continue
		}
		res.Processed++
	}
	return res, nil
}

// classifyQueueError 把 Asynq 的错误翻译成可区分的类别。
//
// Asynq 的「状态不允许」并没有导出错误值（内部是 errors.E + FailedPrecondition），
// 只能按消息识别：task is already running / task is already in pending state。
// 匹配失败时退回原始错误，由 handler 按 500 处理，不会把真实故障伪装成 404。
func classifyQueueError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, asynq.ErrQueueNotFound) || errors.Is(err, asynq.ErrTaskNotFound) {
		return fmt.Errorf("%w：%v", ErrQueueTargetNotFound, err)
	}
	if msg := err.Error(); strings.Contains(msg, "already running") || strings.Contains(msg, "already in pending") {
		return fmt.Errorf("%w：%v", ErrQueueStateConflict, err)
	}
	return err
}

// isAlreadyPaused 判断「队列已暂停」这一类无害冲突。
func isAlreadyPaused(err error) bool {
	return err != nil && strings.Contains(err.Error(), "already paused")
}

// 归档保留的清理上限：每批 100 条、每队列每次最多 5 批。
// 上限保证清理任务不会在 Redis 上一次扫太久，也不会把执行槽位占满。
const defaultArchiveRetainDays = 7

const (
	archiveRetentionBatchSize  = 100
	archiveRetentionMaxBatches = 5
)

// PurgeArchivedOlderThan 删除「最后一次失败」早于 cutoff 的归档任务，
// 返回每个队列删除的条数。
//
// Asynq 的 TaskInfo 没有归档时间字段，但归档紧接着最后一次失败发生，
// 所以 LastFailedAt 是可靠的价格最低的代理。零值（无法证明年龄）一律保留。
func (s *Service) PurgeArchivedOlderThan(ctx context.Context, cutoff time.Time, limitPerQueue int) (map[string]int, error) {
	deleted := map[string]int{}
	if err := ctx.Err(); err != nil {
		return deleted, err
	}
	if s == nil || s.asynqOpt == nil {
		return deleted, ErrQueueUnavailable
	}
	insp := asynq.NewInspector(s.asynqOpt)
	defer func() { _ = insp.Close() }()
	return purgeArchivedOlderThanAction(insp, cutoff, limitPerQueue)
}

// purgeArchivedOlderThanAction 是可测试的清理主体。
func purgeArchivedOlderThanAction(admin queueAdmin, cutoff time.Time, limitPerQueue int) (map[string]int, error) {
	if limitPerQueue <= 0 || limitPerQueue > ArchiveBatchMax {
		limitPerQueue = archiveRetentionBatchSize
	}
	names, err := admin.Queues()
	if err != nil {
		return nil, err
	}
	result := make(map[string]int, len(names))
	for _, queue := range names {
		total := 0
		for batch := 0; batch < archiveRetentionMaxBatches; batch++ {
			tasks, err := admin.ListArchivedTasks(queue, asynq.PageSize(limitPerQueue))
			if err != nil {
				break // 一个队列读失败不影响其它队列
			}
			removed := 0
			for _, t := range tasks {
				if t.LastFailedAt.IsZero() || !t.LastFailedAt.Before(cutoff) {
					continue
				}
				if err := admin.DeleteTask(queue, t.ID); err != nil {
					continue // 单条删不掉不阻断整批
				}
				removed++
			}
			total += removed
			// ListArchivedTasks 按归档时间升序：第一批没有可删的就可以停，
			// 不必把整个队列翻完；删满一批才继续下一批。
			if removed == 0 || len(tasks) < limitPerQueue {
				break
			}
		}
		result[queue] = total
	}
	return result, nil
}
