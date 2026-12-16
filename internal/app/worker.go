package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"git.orabit.net/orabit/oranovel-api/internal/cache"
	"git.orabit.net/orabit/oranovel-api/internal/database"
	"git.orabit.net/orabit/oranovel-api/internal/jobs"
	"git.orabit.net/orabit/oranovel-api/internal/ops"
)

// RunWorker 启动 asynq worker 与调度器。
// 数据库或 Redis 不可用时直接失败——worker 没有降级模式。
//
// 多实例语义（调度与消费刻意分开）：
//   - 消费者：所有 master 节点常驻运行 asynq server。任务在入队侧由
//     Unique 去重、消费侧天然一条只被一个 worker 领走，多实例并发消费
//     是安全的；ORANOVEL_WORKER_QUEUES 可让节点只订阅部分队列（分片）。
//   - 调度器：只有持有 PostgreSQL advisory lock 的节点注册 cron 条目。
//     其余节点以纯消费者运行，并在后台周期性重试抢锁——主机下线后锁自动
//     释放，一个重试周期内就有节点接管调度，无需人工改配置、无需重启。
//
// 为什么调度仍然独占：两个调度器会对同一 cron 各排一次任务，Unique 只能
// 挡住执行重叠，挡不住入队翻倍；advisory lock 一次只放行一个调度器。
// ORANOVEL_NODE_TYPE=slave 的节点仍然不启动 worker，避免误配。
func RunWorker(ctx context.Context, d *Deps) error {
	if d.Config != nil && !d.Config.IsMaster() {
		d.Log.Info("当前节点为 slave（ORANOVEL_NODE_TYPE=slave），不启动 worker")
		<-ctx.Done()
		return nil
	}
	if d.Redis == nil {
		// 启动瞬间 Redis 常常还在 LOADING（AOF 重放），此时 mustRedis 会返回 nil。
		// 早先这里直接 <-ctx.Done() 永久待命：容器保持 healthy，队列却再也不消费，
		// 只能靠人工重启。改成按固定间隔重连，Redis 就绪后自行启动。
		if d.Config.Redis.Addr == "" {
			return nil
		}
		rdb, err := retryRedis(ctx, d)
		if err != nil {
			return err
		}
		if rdb == nil {
			return nil
		}
		d.Redis = rdb
	}
	if d.Config.Redis.Addr == "" {
		return nil
	}

	// 队列订阅表：未配置分片时订阅策略涉及的全部队列（含强制保留的 default）；
	// 配置了 ORANOVEL_WORKER_QUEUES 时只订阅列出的队列，未知名字直接拒绝启动。
	queues, err := workerQueueWeights(d)
	if err != nil {
		return err
	}

	redisOpt := asynq.RedisClientOpt{
		Addr:     d.Config.Redis.Addr,
		Password: d.Config.Redis.Password,
		DB:       d.Config.Redis.DB,
	}
	srv := asynq.NewServer(redisOpt, asynq.Config{
		Concurrency: queueConcurrency(d),
		Queues:      queues,
		// 任务最终失败（重试耗尽）时记录一条错误，便于与任务日志对照。
		ErrorHandler: asynq.ErrorHandlerFunc(func(ctx context.Context, task *asynq.Task, err error) {
			d.Log.Error("后台任务最终失败", "task", task.Type(), "err", err)
		}),
	})

	mux := asynq.NewServeMux()
	// 任务执行日志：对全部任务类型生效，避免逐条包装漏掉新增任务。
	if d.Ops != nil && d.Ops.Tasks.Enabled() {
		mux.Use(ops.TaskMiddleware(d.Ops.Tasks))
	}
	registerJobs(mux, d)

	// 心跳文件：容器健康检查据此判断 worker 存活（worker 不监听端口）。
	go func() {
		path := "/data/worker.heartbeat"
		for {
			_ = os.WriteFile(path, []byte(time.Now().UTC().Format(time.RFC3339)), 0o644)
			select {
			case <-ctx.Done():
				return
			case <-time.After(20 * time.Second):
			}
		}
	}()

	// 调度器守护：抢到锁的节点注册 cron 并运行调度器，其余节点保持纯消费
	// 并周期性重试接管。锁与调度器的生命周期完全由守护协程管理。
	go schedulerSupervisor(ctx, d, redisOpt)

	if d.Ops != nil {
		d.Ops.Start(ctx)
	}
	queueNames := make([]string, 0, len(queues))
	for name := range queues {
		queueNames = append(queueNames, name)
	}
	sort.Strings(queueNames)
	d.Log.Info("worker 已启动", "concurrency", queueConcurrency(d), "queues", queueNames)
	runErr := srv.Run(mux)
	// worker 同样需要关闭固定模块资源。
	if d.Modules != nil {
		if closeErr := d.Modules.CloseAll(context.Background()); closeErr != nil {
			d.Log.Warn("模块关闭时有错误", "err", closeErr)
		}
	}
	return runErr
}

// jobDeps 组装任务依赖。
func jobDeps(d *Deps) jobs.Deps {
	jd := jobs.Deps{
		DB: d.DB, Log: d.Log, Update: d.Update, Loc: d.Loc,
	}
	if d.API != nil {
		jd.Orders = d.API.Orders
		jd.Lifecycle = d.API.Lifecycle
		jd.Engagement = d.API.Engagement
		// 小说模块：定时发布、催更结算、阅读缓冲、TTS 生成都依赖它。
		// 早先这里漏了赋值，导致 TaskScheduledPublish/TaskFlashFreeRefresh
		// 即使注册也永远跑空。
		jd.Novel = d.API.Novel
		if d.API.Setting != nil {
			jd.GetSetting = d.API.Setting.Get
		}
		jd.Flash = d.API.Flash
		// 阶段 8：赛马推荐与三级审核。
		jd.Recommend = d.API.Recommend
		jd.ModerationAudit = d.API.ModerationAudit
		// 阶段 9：活动增长引擎与多维排行榜。
		jd.Campaign = d.API.Campaign
		jd.Leaderboard = d.API.Leaderboard
		// 勋章自动授予：按指标检查，10 分钟一轮。
		jd.Levels = d.API.Levels
		// 签约合同与作品授权的到期巡检。
		jd.Signing = d.API.SigningService()
	}
	// 账本由装配层直接构造，API 层可能因缺依赖未装配。
	jd.Ledger = d.Ledger
	jd.Wallet = d.Wallet
	if jd.Ledger == nil && d.API != nil {
		jd.Ledger = d.API.Ledger
	}
	if jd.Wallet == nil && d.API != nil {
		jd.Wallet = d.API.Wallet
	}
	// 任务历史清理：数据在 ops 服务里，任务实现放在 jobs 包。
	if d.Ops != nil {
		jd.TaskRuns = d.Ops.TaskRuns()
		jd.ArchiveCleaner = d.Ops
	}
	return jd
}

// registerJobs 注册定时任务处理器。
func registerJobs(mux *asynq.ServeMux, d *Deps) {
	jd := jobDeps(d)
	logResult := func(name string, n int, err error) error {
		if err != nil {
			d.Log.Error("定时任务失败", "task", name, "err", err)
			return err
		}
		if n > 0 {
			d.Log.Info("定时任务完成", "task", name, "count", n)
		}
		return nil
	}
	mux.HandleFunc(jobs.TaskOrderExpire, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.OrderExpire(ctx, jd)
		return logResult(jobs.TaskOrderExpire, n, err)
	})
	mux.HandleFunc(jobs.TaskMembershipExpire, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.MembershipExpire(ctx, jd)
		return logResult(jobs.TaskMembershipExpire, n, err)
	})
	mux.HandleFunc(jobs.TaskUpdateCheck, func(ctx context.Context, _ *asynq.Task) error {
		return jobs.UpdateCheck(ctx, jd)
	})
	mux.HandleFunc(jobs.TaskAuditRetention, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.AuditRetention(ctx, jd, d.Config.Ops.AuditRetainDays)
		return logResult(jobs.TaskAuditRetention, n, err)
	})
	mux.HandleFunc(jobs.TaskRunCleanup, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.TaskRunCleanupJob(ctx, jd, d.Config.Ops.TaskRunRetainDays, 6)
		return logResult(jobs.TaskRunCleanup, n, err)
	})
	// 归档保留：Asynq 永久保留失败归档，必须定期清；保留天数来自后台设置。
	mux.HandleFunc(jobs.TaskArchiveCleanup, func(ctx context.Context, _ *asynq.Task) error {
		days := 7
		if d.Ops != nil {
			days = d.Ops.ArchiveRetainDays(ctx)
		}
		n, err := jobs.ArchiveCleanupJob(ctx, jd, days)
		return logResult(jobs.TaskArchiveCleanup, n, err)
	})
	mux.HandleFunc(jobs.TaskMediaCleanup, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.MediaCleanup(ctx, jd)
		return logResult(jobs.TaskMediaCleanup, n, err)
	})
	mux.HandleFunc(jobs.TaskDeleteSweep, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.DeleteSweep(ctx, jd)
		return logResult(jobs.TaskDeleteSweep, n, err)
	})
	mux.HandleFunc(jobs.TaskExpireBonusCoinLots, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.ExpireBonusCoinLots(ctx, jd)
		return logResult(jobs.TaskExpireBonusCoinLots, n, err)
	})
	mux.HandleFunc(jobs.TaskLifecycleSweep, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.LifecycleSweep(ctx, jd)
		return logResult(jobs.TaskLifecycleSweep, n, err)
	})
	mux.HandleFunc(jobs.TaskContractExpiryCheck, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.ContractExpiryCheck(ctx, jd)
		return logResult(jobs.TaskContractExpiryCheck, n, err)
	})
	mux.HandleFunc(jobs.TaskRoyaltyStatementBuild, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.RoyaltyStatementBuild(ctx, jd)
		return logResult(jobs.TaskRoyaltyStatementBuild, n, err)
	})
	mux.HandleFunc(jobs.TaskHistoryFlush, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.HistoryFlush(ctx, jd)
		return logResult(jobs.TaskHistoryFlush, n, err)
	})
	// 阶段 5 已声明但此前从不注册的两个任务。
	mux.HandleFunc(jobs.TaskScheduledPublish, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.ScheduledPublish(ctx, jd)
		return logResult(jobs.TaskScheduledPublish, n, err)
	})
	mux.HandleFunc(jobs.TaskFlashFreeRefresh, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.FlashFreeRefresh(ctx, jd)
		return logResult(jobs.TaskFlashFreeRefresh, n, err)
	})
	// 阶段 6：催更结算、阅读缓冲、TTS 生成。
	mux.HandleFunc(jobs.TaskSettleUrgeStakes, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.SettleUrgeStakes(ctx, jd)
		return logResult(jobs.TaskSettleUrgeStakes, n, err)
	})
	mux.HandleFunc(jobs.TaskReadFlush, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.ReadFlush(ctx, jd)
		return logResult(jobs.TaskReadFlush, n, err)
	})
	mux.HandleFunc(jobs.TaskTrafficFlush, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.TrafficFlush(ctx, jd)
		return logResult(jobs.TaskTrafficFlush, n, err)
	})
	mux.HandleFunc(jobs.TaskTTSGenerate, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.TTSGenerate(ctx, jd)
		return logResult(jobs.TaskTTSGenerate, n, err)
	})
	// 阶段 8：赛马评估、计数落库、画像落库、共读重建、词库热加载。
	mux.HandleFunc(jobs.TaskEvaluateHorseRacing, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.EvaluateHorseRacing(ctx, jd)
		return logResult(jobs.TaskEvaluateHorseRacing, n, err)
	})
	mux.HandleFunc(jobs.TaskFlushRecommendCounters, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.FlushRecommendCounters(ctx, jd)
		return logResult(jobs.TaskFlushRecommendCounters, n, err)
	})
	mux.HandleFunc(jobs.TaskFlushRecommendTaste, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.FlushRecommendTaste(ctx, jd)
		return logResult(jobs.TaskFlushRecommendTaste, n, err)
	})
	mux.HandleFunc(jobs.TaskRebuildCoRead, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.RebuildCoReadCache(ctx, jd)
		return logResult(jobs.TaskRebuildCoRead, n, err)
	})
	// 阶段 9：征文全勤、领奖补发、三个离线榜重算。
	mux.HandleFunc(jobs.TaskContestStreakScan, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.ContestStreakScan(ctx, jd)
		return logResult(jobs.TaskContestStreakScan, n, err)
	})
	mux.HandleFunc(jobs.TaskRepairClaimGrants, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.RepairClaimGrants(ctx, jd)
		return logResult(jobs.TaskRepairClaimGrants, n, err)
	})
	mux.HandleFunc(jobs.TaskCampaignProgressFlush, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.CampaignProgressFlush(ctx, jd)
		return logResult(jobs.TaskCampaignProgressFlush, n, err)
	})
	mux.HandleFunc(jobs.TaskRebuildRising, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.RebuildRising(ctx, jd)
		return logResult(jobs.TaskRebuildRising, n, err)
	})
	mux.HandleFunc(jobs.TaskRebuildCreator, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.RebuildCreator(ctx, jd)
		return logResult(jobs.TaskRebuildCreator, n, err)
	})
	mux.HandleFunc(jobs.TaskRebuildRating, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.RebuildRating(ctx, jd)
		return logResult(jobs.TaskRebuildRating, n, err)
	})
	mux.HandleFunc(jobs.TaskLevelBadgeCheck, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.BadgeCheck(ctx, jd)
		return logResult(jobs.TaskLevelBadgeCheck, n, err)
	})
	// 审核：L1 词库热加载与 L3 语义审核。
	// ai_review 由 audit 服务按需入队（无 cron），这里只负责消费；
	// 早先漏了这两个 handler，任务进队列后一直被 Asynq 判为
	// "handler not found" 并重试到上限。
	mux.HandleFunc(jobs.TaskModerationReloadWords, func(ctx context.Context, _ *asynq.Task) error {
		n, err := jobs.ModerationReloadWords(ctx, jd)
		return logResult(jobs.TaskModerationReloadWords, n, err)
	})
	mux.HandleFunc(jobs.TaskModerationAIReview, func(ctx context.Context, t *asynq.Task) error {
		n, err := jobs.ModerationAIReview(ctx, jd, t.Payload())
		return logResult(jobs.TaskModerationAIReview, n, err)
	})
}

// queueConcurrency 返回 worker 的并发数。
//
// 下限 1、上限 64：0 或负数会让 asynq 起不来（或按默认值跑），而过高只会
// 把数据库连接池与下游 API 一起压垮，运维在环境变量里填错时不该由进程承担后果。
func queueConcurrency(d *Deps) int {
	n := 4
	if d.Config != nil && d.Config.Ops.QueueConcurrency > 0 {
		n = d.Config.Ops.QueueConcurrency
	}
	if n > 64 {
		return 64
	}
	return n
}

// resolveQueueWeights 把配置的权重与策略涉及的队列合并成订阅表。
//
// 两条铁律都在这里兑现：
//  1. 策略涉及的队列必须被订阅——配置漏了就以兜底权重补上，任务永远不会
//     因为一次配置失误而无人消费；
//  2. default 永远在订阅表里——分流上线前的在途任务都在 default，把 default
//     从配置里删掉等于把过渡期的存量任务全部搁浅。
func resolveQueueWeights(configured map[string]int) map[string]int {
	weights := make(map[string]int, 4)
	for name, weight := range configured {
		weights[name] = weight
	}
	for _, name := range jobs.QueueNames() {
		if _, ok := weights[name]; !ok {
			weights[name] = defaultQueueWeight
		}
	}
	if _, ok := weights[jobs.QueueDefault]; !ok {
		weights[jobs.QueueDefault] = defaultQueueWeight
	}
	return weights
}

// defaultQueueWeight 是配置里缺失的队列拿到的兜底权重。
// 低权重只是「少消费」，不是「不消费」：漏配 io 会让慢任务排队变慢，
// 但绝不会像漏订阅那样永远停摆。
const defaultQueueWeight = 1

type jobSpec struct {
	cron string
	task string
}

// jobSchedule 是定时任务表（cron 语法，秒级）。
func jobSchedule(d *Deps) []jobSpec {
	specs := []jobSpec{
		{cron: "@every 1m", task: jobs.TaskOrderExpire},
		{cron: "@every 1h", task: jobs.TaskMembershipExpire},
		{cron: "@every 6h", task: jobs.TaskMediaCleanup},
		{cron: "@every 24h", task: jobs.TaskUpdateCheck},
		{cron: "@every 24h", task: jobs.TaskAuditRetention},
		// 任务执行历史每日清理一次：过期删除 + 回收崩溃遗留的 running 行。
		{cron: "@every 24h", task: jobs.TaskRunCleanup},
		// 失败归档永久留在 Redis，按保留天数每日清理一次。
		{cron: "@every 24h", task: jobs.TaskArchiveCleanup},
		// 赠币过期冲正每小时跑一次：过期批次不冲正会一直占用账户余额。
		{cron: "@every 1h", task: jobs.TaskExpireBonusCoinLots},
		// 资产生命周期巡检每日一次：自动续费 → 到期挂起 → 挂起超期销毁。
		{cron: "@every 24h", task: jobs.TaskLifecycleSweep},
		// 签约到期巡检每日一次：30/7/1 天提醒 → 到期置失效并撤销作品角标。
		{cron: "@every 24h", task: jobs.TaskContractExpiryCheck},
		// 稿酬对账每月 1 日生成上一个自然月的对账单（按合同 + 期间幂等）。
		{cron: "@monthly", task: jobs.TaskRoyaltyStatementBuild},
		// 历史足迹写缓冲每 30 秒落库一次：阅读心跳只写 Redis，
		// 由这里批量 UPSERT，避免高频 UPDATE 打爆 PostgreSQL。
		{cron: "@every 30s", task: jobs.TaskHistoryFlush},
		// 阶段 5：定时章节转正（30 秒 → 最多晚 30 秒上线）与限免缓存刷新。
		{cron: "@every 30s", task: jobs.TaskScheduledPublish},
		{cron: "@every 1m", task: jobs.TaskFlashFreeRefresh},
		// 阶段 6：催更结算（每分钟扫描到点合约）、阅读缓冲落库、TTS 生成。
		{cron: "@every 1m", task: jobs.TaskSettleUrgeStakes},
		{cron: "@every 30s", task: jobs.TaskReadFlush},
		{cron: "@every 1m", task: jobs.TaskTrafficFlush},
		{cron: "@every 1m", task: jobs.TaskTTSGenerate},
		// 作品删除冷却扫描：每小时处理到期的删除申请。
		{cron: "@every 1h", task: jobs.TaskDeleteSweep},
		// 阶段 8：赛马推荐与审核。
		// 评估每 6 小时一次；计数与画像缓冲各按分钟级频率落库；
		// 共读矩阵每日重建（全表自连接，不能更频繁）；
		// 词库热加载每 5 分钟探一次变化（无变化时只是一条 MAX(updated_at) 查询）。
		{cron: "@every 6h", task: jobs.TaskEvaluateHorseRacing},
		{cron: "@every 1m", task: jobs.TaskFlushRecommendCounters},
		{cron: "@every 5m", task: jobs.TaskFlushRecommendTaste},
		{cron: "@every 24h", task: jobs.TaskRebuildCoRead},
		// L1 词库热加载：每 5 分钟探一次变化，无变化时只是一条 MAX(updated_at) 查询。
		{cron: "@every 5m", task: jobs.TaskModerationReloadWords},
		// 阶段 9：征文扫描每小时触发（内部按站点 0 点档生效）；
		// 领奖补发 5 分钟一次；三个离线榜每小时重算（RENAME 原子替换）。
		{cron: "@every 1h", task: jobs.TaskContestStreakScan},
		{cron: "@every 5m", task: jobs.TaskRepairClaimGrants},
		// 活动进度热计数每分钟批量落库：阅读心跳只写 Redis，由这里聚合进 PostgreSQL。
		{cron: "@every 1m", task: jobs.TaskCampaignProgressFlush},
		{cron: "@every 1h", task: jobs.TaskRebuildRising},
		{cron: "@every 1h", task: jobs.TaskRebuildCreator},
		{cron: "@every 1h", task: jobs.TaskRebuildRating},
		// 勋章检查：与 level.BadgeCheckInterval 一致，10 分钟覆盖一批用户。
		{cron: "@every 10m", task: jobs.TaskLevelBadgeCheck},
	}
	return specs
}

// redisReconnectRetry 是启动时 Redis 不可用的重连间隔。
const redisReconnectRetry = 5 * time.Second

// retryRedis 反复尝试连接 Redis，直到成功或 ctx 取消。
//
// 返回 (nil, nil) 表示 ctx 在等待期间被取消（正常停机）。
// 启动时的 Redis 处于 LOADING 阶段是常态，因此这里只受 ctx 约束、不设总超时：
// 调度器真正需要队列时，Redis 迟早会就绪。
func retryRedis(ctx context.Context, d *Deps) (*redis.Client, error) {
	waiting := false
	for {
		rdb, err := cache.Open(d.Config.Redis.Addr, d.Config.Redis.Password, d.Config.Redis.DB)
		if err == nil {
			if waiting {
				d.Log.Info("Redis 已就绪，worker 启动")
			}
			return rdb, nil
		}
		if !waiting {
			d.Log.Warn("Redis 暂不可用，worker 等待重连", "err", err, "retry_in", redisReconnectRetry)
			waiting = true
		}
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(redisReconnectRetry):
		}
	}
}

// workerLockRetry 是抢不到调度器锁时的重试间隔。
// 10 秒是权衡：主机器挂掉后最多 10 秒别的节点接管调度；同时不会对
// PostgreSQL 造成任何可感知的额外负载（一次 pg_try_advisory_lock 是内存级操作）。
const workerLockRetry = 10 * time.Second

// workerQueueWeights 计算本节点的队列订阅表。
//
// ORANOVEL_WORKER_QUEUES 为空：订阅策略涉及的全部队列（default 永远保留，
// 兜住过渡期的在途任务）。非空：按配置分片——节点只消费列出的队列。
// 名字必须是策略已知的队列，拼错直接拒绝启动：静默忽略会让那个队列
// 在本节点永远无人消费，这种错必须最显眼地暴露。
func workerQueueWeights(d *Deps) (map[string]int, error) {
	full := resolveQueueWeights(d.Config.Ops.QueueWeights)
	shard := d.Config.Ops.WorkerQueues
	if len(shard) == 0 {
		return full, nil
	}
	known := map[string]bool{}
	for _, name := range jobs.QueueNames() {
		known[name] = true
	}
	weights := make(map[string]int, len(shard))
	for _, name := range shard {
		if !known[name] {
			return nil, fmt.Errorf("ORANOVEL_WORKER_QUEUES 中的队列 %q 不是策略已知的队列（可选：%v）", name, jobs.QueueNames())
		}
		weights[name] = full[name]
	}
	return weights, nil
}

// registerScheduleEntries 把 cron 表注册到调度器。
//
// 策略与任务类型绑定：限制重试次数、单次超时，并阻止上一轮未完成时重复排期。
func registerScheduleEntries(d *Deps, scheduler *asynq.Scheduler) {
	for _, spec := range jobSchedule(d) {
		if _, err := scheduler.Register(spec.cron, asynq.NewTask(spec.task, nil), jobs.PolicyFor(spec.task).Options()...); err != nil {
			d.Log.Error("注册定时任务失败", "task", spec.task, "err", err)
		}
	}
}

// schedulerSupervisor 守护调度器的接管循环。
//
// 每一轮：尝试抢 advisory lock → 抢到就注册 cron 并运行调度器（阻塞直到
// ctx 取消或调度器异常退出）→ 释放锁；没抢到就等 workerLockRetry 后重试。
// 调度器实例不可复用，异常退出后每轮新建一个；重复注册的条目只会多出
// 几条 Inspector 里的展示项（调度在内存里进行），不影响正确性。
func schedulerSupervisor(ctx context.Context, d *Deps, redisOpt asynq.RedisClientOpt) {
	standaloneWarned := false
	for {
		if ctx.Err() != nil {
			return
		}
		lock, busy, err := acquireWorkerOnce(ctx, d, &standaloneWarned)
		switch {
		case err != nil:
			// 连接类错误（数据库重启等）按瞬时故障处理，等下一轮重试。
			d.Log.Warn("获取调度器锁失败，稍后重试", "err", err, "retry_in", workerLockRetry)
		case busy:
			// 另一节点正在调度；本节点保持纯消费，它下线后本节点接管。
		default:
			scheduler := asynq.NewScheduler(redisOpt, nil)
			registerScheduleEntries(d, scheduler)
			if lock != nil {
				d.Log.Info("本节点接管调度器", "lock", lock.Name())
			}
			// Run 阻塞到 Shutdown；用看门狗把 ctx 取消传导给调度器。
			done := make(chan struct{})
			go func() {
				select {
				case <-ctx.Done():
					scheduler.Shutdown()
				case <-done:
				}
			}()
			runErr := scheduler.Run()
			close(done)
			if lock != nil {
				if relErr := lock.Release(); relErr != nil {
					d.Log.Warn("释放调度器锁失败", "err", relErr)
				}
			}
			if ctx.Err() != nil {
				return
			}
			if runErr != nil {
				d.Log.Error("调度器异常退出，稍后重试接管", "err", runErr)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(workerLockRetry):
		}
	}
}

// acquireWorkerOnce 尝试一次获取 worker 独占锁，不重试。
//
// 结果三态：
//   - (lock, false, nil)：抢到了；
//   - (nil, true, nil)：另一节点持有，本节点保持纯消费；
//   - (nil, false, err)：数据库异常，调用方按「没抢到」等下一轮。
//
// DB 未连接时返回 (nil, false, nil)：没有锁可用只能单实例部署，
// 直接视为可调度（与加入锁之前的行为一致），只警告一次。
func acquireWorkerOnce(ctx context.Context, d *Deps, standaloneWarned *bool) (*database.Lock, bool, error) {
	if d.DB == nil {
		if !*standaloneWarned {
			d.Log.Warn("数据库未连接，调度器跳过独占锁（仅适用于单实例部署）")
			*standaloneWarned = true
		}
		return nil, false, nil
	}
	sqlDB, err := d.DB.DB()
	if err != nil {
		return nil, false, fmt.Errorf("获取 sql.DB 失败: %w", err)
	}
	lock, err := database.TryLock(ctx, sqlDB, database.LockWorker, "worker")
	if err != nil {
		if errors.Is(err, database.ErrLockBusy) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return lock, false, nil
}
