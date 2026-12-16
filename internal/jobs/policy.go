package jobs

import (
	"sort"
	"time"

	"github.com/hibiken/asynq"
)

// 任务运行策略。
//
// 此前所有任务都用 Asynq 默认值：MaxRetry=25、无 Timeout、无 Unique。
// 一个每秒级 cron 一旦持续失败，一天会入队数千条任务，每条再重试 25 次，
// 把 worker 的槽位全部吃掉——一个坏任务就能让所有后台工作停摆。
// 策略集中在作业包里，scheduler 与按需投递器共用，避免两处各写一套。
type TaskPolicy struct {
	// Queue 是任务入队的队列。慢任务（外部调用、全表重算）与秒级落库
	// 分开后，互不抢占对方的执行槽位；取值必须是 QueueDefault/QueueIO。
	Queue string
	// MaxRetry 是最大重试次数，不含首次执行。
	MaxRetry int
	// Timeout 是单次执行的硬上限；0 表示不限制（不推荐）。
	Timeout time.Duration
	// UniqueTTL 是去重锁的兜底时长。Asynq 在任务完成/归档时释放锁，
	// 因此 TTL 主要防进程崩溃后锁永久残留；取值大于任务预期耗时即可。
	UniqueTTL time.Duration
}

// 队列名。worker 必须订阅这两个队列（见 internal/app 的 resolveQueueWeights），
// 删掉任何一个都会让对应任务无人消费。
const (
	QueueDefault = "default"
	QueueIO      = "io"
)

var (
	// 秒级落库/发布：必须短小，超时或卡住时宁可失败等下一轮。
	fastTaskPolicy = TaskPolicy{
		Queue: QueueDefault, MaxRetry: 2, Timeout: 45 * time.Second, UniqueTTL: 2 * time.Minute,
	}
	// 分钟/小时级扫描：允许 3 次重试覆盖瞬时故障。
	normalTaskPolicy = TaskPolicy{
		Queue: QueueDefault, MaxRetry: 3, Timeout: 3 * time.Minute, UniqueTTL: 10 * time.Minute,
	}
	// 每日重活（榜重算、共读矩阵、历史清理）：跑得久，但绝不允许重叠。
	slowTaskPolicy = TaskPolicy{
		Queue: QueueIO, MaxRetry: 2, Timeout: 30 * time.Minute, UniqueTTL: 2 * time.Hour,
	}
	// TTS 生成调用外部服务，比普通分钟级任务慢，但不能无限占槽。
	// 去重窗口必须长于超时，否则任务还在跑时锁已过期，下一轮会重复入队。
	ttsTaskPolicy = TaskPolicy{
		Queue: QueueIO, MaxRetry: 2, Timeout: 20 * time.Minute, UniqueTTL: 30 * time.Minute,
	}
	// AI 审核是按需投递：按 payload 里的审核任务 ID 去重，避免同一条被重复送审。
	aiReviewTaskPolicy = TaskPolicy{
		Queue: QueueIO, MaxRetry: 2, Timeout: 5 * time.Minute, UniqueTTL: 15 * time.Minute,
	}
)

// taskPolicies 是任务类型的策略表。新增任务类型时必须在这里登记，
// 否则会落到 normalTaskPolicy — 至少不会退回危险的 Asynq 默认值。
var taskPolicies = map[string]TaskPolicy{
	// 秒级：高频落库与转正，上一轮没跑完时跳过下一轮。
	TaskHistoryFlush:           fastTaskPolicy,
	TaskReadFlush:              fastTaskPolicy,
	TaskTrafficFlush:           fastTaskPolicy,
	TaskFlushRecommendCounters: fastTaskPolicy,
	TaskScheduledPublish:       fastTaskPolicy,
	TaskFlashFreeRefresh:       fastTaskPolicy,
	TaskOrderExpire:            fastTaskPolicy,

	// 分钟级：结算、扫描、词库热加载。
	TaskMembershipExpire:      normalTaskPolicy,
	TaskExpireBonusCoinLots:   normalTaskPolicy,
	TaskSettleUrgeStakes:      normalTaskPolicy,
	TaskDeleteSweep:           normalTaskPolicy,
	TaskRepairClaimGrants:     normalTaskPolicy,
	TaskCampaignProgressFlush: normalTaskPolicy,
	TaskFlushRecommendTaste:   normalTaskPolicy,
	TaskLevelBadgeCheck:       normalTaskPolicy,
	TaskModerationReloadWords: normalTaskPolicy,
	TaskArchiveCleanup:        normalTaskPolicy,

	// 每日/重活。
	TaskUpdateCheck:           slowTaskPolicy,
	TaskAuditRetention:        slowTaskPolicy,
	TaskRunCleanup:            slowTaskPolicy,
	TaskMediaCleanup:          slowTaskPolicy,
	TaskLifecycleSweep:        slowTaskPolicy,
	TaskContractExpiryCheck:   slowTaskPolicy,
	TaskRoyaltyStatementBuild: slowTaskPolicy,
	TaskEvaluateHorseRacing:   slowTaskPolicy,
	TaskRebuildCoRead:         slowTaskPolicy,
	TaskContestStreakScan:     slowTaskPolicy,
	TaskRebuildRising:         slowTaskPolicy,
	TaskRebuildCreator:        slowTaskPolicy,
	TaskRebuildRating:         slowTaskPolicy,

	// 特殊。
	TaskTTSGenerate:        ttsTaskPolicy,
	TaskModerationAIReview: aiReviewTaskPolicy,
}

// PolicyFor 返回任务类型的策略；未登记的类型走 normalTaskPolicy。
func PolicyFor(taskType string) TaskPolicy {
	if p, ok := taskPolicies[taskType]; ok {
		return p
	}
	return normalTaskPolicy
}

// Options 转成 Asynq 的投递选项。每次调用返回新切片，调用方可以安全地 append。
func (p TaskPolicy) Options() []asynq.Option {
	opts := []asynq.Option{}
	if p.Queue != "" {
		opts = append(opts, asynq.Queue(p.Queue))
	}
	opts = append(opts, asynq.MaxRetry(p.MaxRetry))
	if p.Timeout > 0 {
		opts = append(opts, asynq.Timeout(p.Timeout))
	}
	if p.UniqueTTL > 0 {
		opts = append(opts, asynq.Unique(p.UniqueTTL))
	}
	return opts
}

// QueueNames 返回策略涉及的全部队列名。
//
// worker 据此保证订阅覆盖：哪怕运维把 ORANOVEL_QUEUE_WEIGHTS 配漏了某个
// 队列，也会以兜底权重补上，任务永远不会因为配置失误而无人消费。
func QueueNames() []string {
	seen := map[string]bool{}
	names := make([]string, 0, 2)
	for _, p := range taskPolicies {
		if p.Queue == "" || seen[p.Queue] {
			continue
		}
		seen[p.Queue] = true
		names = append(names, p.Queue)
	}
	// default 是兜底队列，永远订阅：策略表漏登记的新任务也会落到这里。
	if !seen[QueueDefault] {
		names = append(names, QueueDefault)
	}
	sort.Strings(names)
	return names
}
