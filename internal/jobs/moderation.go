package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hibiken/asynq"

	"git.orabit.net/orabit/oranovel-api/internal/moderation"
)

// 审核模块的定时任务名。
const (
	// TaskModerationReloadWords 热加载 L1 词库（词库变化时才真正重建）。
	TaskModerationReloadWords = "moderation:reload_words"
	// TaskModerationAIReview 是 L3 语义审核任务（按需入队，无 cron）。
	TaskModerationAIReview = "moderation:ai_review"
)

// AIReviewPayload 是 ai_review 任务的载荷。
type AIReviewPayload struct {
	TaskID int64 `json:"task_id"`
}

// Enqueuer 把审核任务投递到 Asynq。
//
// 装配层把 *asynq.Client 包进这里；Redis 未配置时传 nil，
// AuditService 会退化为「只写库、等人审」。
type Enqueuer struct{ client *asynq.Client }

// NewEnqueuer 构造投递器。client 为 nil 时返回 nil（调用方按可选依赖处理）。
func NewEnqueuer(client *asynq.Client) *Enqueuer {
	if client == nil {
		return nil
	}
	return &Enqueuer{client: client}
}

// EnqueueAIReview 实现 moderation.TaskEnqueuer。
func (e *Enqueuer) EnqueueAIReview(ctx context.Context, taskID int64) error {
	if e == nil || e.client == nil || taskID <= 0 {
		return nil
	}
	payload, err := json.Marshal(AIReviewPayload{TaskID: taskID})
	if err != nil {
		return err
	}
	// 策略与其他任务共用：超时、有限重试、按审核任务 ID 去重。
	// 已有同 ID 的任务在队列/执行中时，Enqueue 会返回 ErrDuplicateTask；
	// 对调用方来说「这条已经在审」就是成功，不该变成一次审核失败。
	_, err = e.client.EnqueueContext(ctx, asynq.NewTask(TaskModerationAIReview, payload),
		PolicyFor(TaskModerationAIReview).Options()...)
	if errors.Is(err, asynq.ErrDuplicateTask) {
		return nil
	}
	return err
}

// ModerationReloadWords 热加载 L1 词库，返回是否重建。
func ModerationReloadWords(ctx context.Context, d Deps) (int, error) {
	if d.ModerationAudit == nil {
		return 0, nil
	}
	return d.ModerationAudit.ReloadWords(ctx)
}

// ModerationAIReview 是 ai_review 任务的处理器。
func ModerationAIReview(ctx context.Context, d Deps, payload []byte) (int, error) {
	if d.ModerationAudit == nil {
		return 0, nil
	}
	var p AIReviewPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return 0, fmt.Errorf("解析审核任务载荷失败: %w", err)
	}
	status, err := d.ModerationAudit.SubmitL3(ctx, p.TaskID)
	if err != nil {
		return 0, err
	}
	if status == moderation.TaskApproved {
		return 1, nil
	}
	return 0, nil
}
