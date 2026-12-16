package jobs

import (
	"testing"
	"time"

	"github.com/hibiken/asynq"
)

// allTaskTypes 是当前 worker 注册的全部任务类型。
//
// 新任务必须同时登记到 taskPolicies：忘了登记会静默落到 normal 策略，
// 虽然不会退回危险的 Asynq 默认值，但慢任务可能被 3 分钟超时打断。
var allTaskTypes = []string{
	TaskOrderExpire, TaskMembershipExpire, TaskUpdateCheck, TaskAuditRetention,
	TaskMediaCleanup, TaskRunCleanup, TaskArchiveCleanup, TaskDeleteSweep,
	TaskExpireBonusCoinLots, TaskLifecycleSweep, TaskHistoryFlush,
	TaskScheduledPublish, TaskFlashFreeRefresh, TaskSettleUrgeStakes,
	TaskReadFlush, TaskTrafficFlush, TaskTTSGenerate,
	TaskEvaluateHorseRacing, TaskFlushRecommendCounters, TaskFlushRecommendTaste,
	TaskRebuildCoRead, TaskContestStreakScan, TaskRepairClaimGrants,
	TaskCampaignProgressFlush,
	TaskRebuildRising, TaskRebuildCreator, TaskRebuildRating,
	TaskLevelBadgeCheck, TaskModerationReloadWords, TaskModerationAIReview,
	TaskContractExpiryCheck,
	TaskRoyaltyStatementBuild,
}

func TestEveryTaskTypeHasRegisteredBoundedPolicy(t *testing.T) {
	for _, task := range allTaskTypes {
		policy, ok := taskPolicies[task]
		if !ok {
			t.Fatalf("任务 %s 没有登记运行策略", task)
		}
		if policy.MaxRetry <= 0 || policy.MaxRetry > 3 {
			t.Fatalf("任务 %s 的 MaxRetry=%d，必须落在 1..3（Asynq 默认是 25）", task, policy.MaxRetry)
		}
		if policy.Timeout <= 0 || policy.Timeout > 30*time.Minute {
			t.Fatalf("任务 %s 的 Timeout=%v 无上限或过长", task, policy.Timeout)
		}
		if policy.UniqueTTL < policy.Timeout {
			t.Fatalf("任务 %s 的去重锁 TTL=%v 短于超时 %v，崩溃后可能重复入队", task, policy.UniqueTTL, policy.Timeout)
		}
	}
}

func TestPolicyOptions(t *testing.T) {
	opts := fastTaskPolicy.Options()
	if len(opts) != 4 {
		t.Fatalf("策略应产出 4 个 Option（Queue+MaxRetry+Timeout+Unique），实际 %d", len(opts))
	}
	seen := map[asynq.OptionType]bool{}
	for _, o := range opts {
		seen[o.Type()] = true
	}
	for _, kind := range []asynq.OptionType{asynq.QueueOpt, asynq.MaxRetryOpt, asynq.TimeoutOpt, asynq.UniqueOpt} {
		if !seen[kind] {
			t.Fatalf("策略缺少 Option 类型 %v", kind)
		}
	}
	if opts[0].Type() != asynq.QueueOpt {
		t.Fatal("Queue Option 必须排在首位，否则后续 Option 覆盖不了队列归属")
	}
}

func TestUnknownTaskUsesSafeDefault(t *testing.T) {
	if p := PolicyFor("brand-new-task"); p != normalTaskPolicy {
		t.Fatalf("未登记任务应走 normal 策略，实际 %+v", p)
	}
}

func TestFastPolicyIsTighterThanSlow(t *testing.T) {
	if fastTaskPolicy.Timeout >= slowTaskPolicy.Timeout {
		t.Fatal("秒级落库任务的超时不应长于每日重活")
	}
	if aiReviewTaskPolicy.Timeout > 5*time.Minute {
		t.Fatal("AI 审核是按需投递，单次执行不应超过 5 分钟")
	}
}

// ioQueueTasks 是分流设计里应跑在 io 队列的任务集合：
// 每日重活与外部调用（TTS、AI 审核），与秒级落库互不抢槽。
var ioQueueTasks = map[string]bool{
	TaskUpdateCheck: true, TaskAuditRetention: true, TaskRunCleanup: true,
	TaskMediaCleanup: true, TaskLifecycleSweep: true, TaskEvaluateHorseRacing: true,
	TaskContractExpiryCheck:   true,
	TaskRoyaltyStatementBuild: true,
	TaskRebuildCoRead:         true, TaskContestStreakScan: true, TaskRebuildRising: true,
	TaskRebuildCreator: true, TaskRebuildRating: true,
	TaskTTSGenerate: true, TaskModerationAIReview: true,
}

func TestEveryTaskPolicyUsesKnownQueue(t *testing.T) {
	for _, task := range allTaskTypes {
		q := taskPolicies[task].Queue
		if q != QueueDefault && q != QueueIO {
			t.Fatalf("任务 %s 的队列 %q 不是 default/io", task, q)
		}
	}
}

func TestTaskQueueAssignmentMatchesDesign(t *testing.T) {
	for _, task := range allTaskTypes {
		q := taskPolicies[task].Queue
		if ioQueueTasks[task] && q != QueueIO {
			t.Fatalf("任务 %s 设计上应跑在 io 队列，实际在 %s", task, q)
		}
		if !ioQueueTasks[task] && q != QueueDefault {
			t.Fatalf("任务 %s 设计上应跑在 default 队列，实际在 %s", task, q)
		}
	}
}

func TestQueueNamesCoversAllQueues(t *testing.T) {
	names := QueueNames()
	want := []string{QueueDefault, QueueIO}
	if len(names) != len(want) {
		t.Fatalf("QueueNames 应返回 %v，实际 %v", want, names)
	}
	for i, n := range names {
		if n != want[i] {
			t.Fatalf("QueueNames 应返回 %v，实际 %v", want, names)
		}
	}
}
