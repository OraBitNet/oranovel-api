package schema

// opsDomain：系统运维中心的可调参数。
//
// 只放「需要管理员在后台调整」的少量策略；采集间隔等运行参数走环境变量，
// 避免高频改动触发设置缓存失效与多节点广播。
//
// 这两节没有独立的后台设置页：
//   - /admin/ops/log-settings 直接以 section 形式读写 "logs"，
//     入口是「系统运维 → 日志与审计 → 维护」；
//   - /admin/ops/performance/settings 读写 "performance"，
//     入口是「系统运维 → 性能监控 → 设置」。
func opsDomain() *Domain {
	return &Domain{
		Key:   "ops",
		Title: "系统运维",
		Sections: map[string]*Section{
			"logs": {
				Key: "logs", Title: "日志维护", Version: "1.0.0",
				Groups: []Group{
					{Key: "retention", Title: "保留策略", Fields: []Field{
						numberField("operation_retain_days", "管理员操作日志保留天数", 180, 7, 3650,
							"超过该天数的操作日志会被清理任务分批删除。"),
						numberField("security_retain_days", "安全事件保留天数", 365, 7, 3650,
							"登录失败、权限拒绝、敏感运维操作。资金审计不受此设置影响。"),
					}},
					{Key: "export", Title: "导出限制", Fields: []Field{
						numberField("export_max_days", "单次导出最大时间跨度（天）", 7, 1, 90, ""),
						numberField("export_max_rows", "单次导出最大行数", 20000, 100, 200000, ""),
					}},
					{Key: "runtime", Title: "运行日志缓冲", Fields: []Field{
						Field{Key: "_ring_notice", Label: "", Type: "alert",
							Help: "系统运行日志保存在当前 serve 进程的内存环中（容量由 ORANOVEL_OPS_LOG_RING_SIZE 决定），重启即清空；不会写入数据库。"},
					}},
				},
			},
			"performance": {
				Key: "performance", Title: "性能监控设置", Version: "1.2.0",
				Groups: []Group{
					{Key: "sampling", Title: "采样", Fields: []Field{
						switchField("sampling_enabled", "记录趋势历史", true,
							"关闭后仍可查看实时指标，但不再写入每分钟采样的趋势曲线。采样间隔与历史保留时长由环境变量 ORANOVEL_OPS_SAMPLE_INTERVAL_SEC、ORANOVEL_OPS_HISTORY_MINUTES 决定。"),
					}},
					{Key: "thresholds", Title: "告警阈值", Fields: []Field{
						numberField("cpu_threshold", "CPU 告警阈值（%）", 90, 50, 100,
							"主机 CPU 使用率超过该值时，性能页的用量条转为告警状态。"),
						numberField("mem_threshold", "内存告警阈值（%）", 90, 50, 100,
							"主机内存使用率超过该值时转为告警状态。"),
						numberField("disk_threshold", "磁盘告警阈值（%）", 95, 50, 100,
							"数据盘使用率超过该值时转为告警状态。"),
					}},
					// 队列积压此前写死在代码里（100），主机的 CPU/内存/磁盘阈值却可调，
					// 同一张设置页出现两种口径。现在统一走这里。
					{Key: "queue", Title: "队列", Fields: []Field{
						numberField("backlog_threshold", "单队列积压阈值（个任务）", 100, 1, 100000,
							"单个队列的待处理加重试任务数超过该值时标记为积压，性能页与组件健康都会据此降级。"),
						numberField("archived_retain_days", "失败归档保留天数", 7, 1, 90,
							"重试耗尽的任务会永久留在 Redis 中。worker 每天清理一次超过保留天数的归档，删除前请确认问题已定位。"),
					}},
				},
			},
		},
	}
}
