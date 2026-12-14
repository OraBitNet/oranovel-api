package ops

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"
)

// 任务执行状态的取值。running 行由中间件在任务开始时写入，
// 结束时原地更新；worker 崩溃留下的 running 行由每日清理标记为 failure。
const (
	TaskRunRunning = "running"
	TaskRunSuccess = "success"
	TaskRunFailure = "failure"
)

// TaskRun 是一次后台任务执行的历史记录（表 ops_task_runs）。
//
// 与 Redis 任务日志的分工：Redis 留最近 N 条供「活动任务」近实时视图，
// 数据库留可筛选、可分页、重启不丢的历史。只存摘要，不存 payload：
// 历史表用于看「跑没跑、跑了多久、为什么失败」，不是审计事实表。
type TaskRun struct {
	ID         uint64     `json:"id" gorm:"primaryKey"`
	TaskID     string     `json:"task_id"`
	Queue      string     `json:"queue"`
	Type       string     `json:"type"`
	Status     string     `json:"status"`
	Attempt    int        `json:"attempt"`
	DurationMS int64      `json:"duration_ms"`
	Error      string     `json:"error"`
	Host       string     `json:"host"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

// TableName 固定表名，避免 GORM 复数化规则变化。
func (TaskRun) TableName() string { return "ops_task_runs" }

// TaskRunFilter 是历史列表与批量清理共用的筛选条件。
//
// 时间为零值表示不限；Type/Status 为空表示全部。分页只用于列表。
type TaskRunFilter struct {
	Type     string
	Status   string
	From     time.Time
	To       time.Time
	Page     int
	PageSize int
}

// TaskRunStore 读写任务执行历史。db 为 nil 时全部方法退化为空操作，
// 这样未接数据库的部署（只读监控）不会因为历史表缺失而报错。
type TaskRunStore struct {
	db *gorm.DB
}

// NewTaskRunStore 构造历史存储。
func NewTaskRunStore(db *gorm.DB) *TaskRunStore {
	return &TaskRunStore{db: db}
}

// Enabled 报告历史存储是否可用。
func (s *TaskRunStore) Enabled() bool {
	return s != nil && s.db != nil
}

// Start 写入一行 running 记录并返回行 id；写入失败返回 0，调用方据此跳过 Finish。
//
// 任务开始即落库：即使进程随后崩溃，也能从这行看出「哪个任务开始了却没结束」。
func (s *TaskRunStore) Start(ctx context.Context, taskID, queue, typ, host string, attempt int) uint64 {
	if !s.Enabled() {
		return 0
	}
	run := TaskRun{
		TaskID:    truncateRunes(taskID, 120),
		Queue:     truncateRunes(queue, 60),
		Type:      truncateRunes(typ, 120),
		Status:    TaskRunRunning,
		Attempt:   attempt,
		Host:      truncateRunes(host, 120),
		StartedAt: time.Now().UTC(),
	}
	if err := s.db.WithContext(ctx).Create(&run).Error; err != nil {
		return 0
	}
	return run.ID
}

// Finish 把一行 running 记录更新为最终状态。
func (s *TaskRunStore) Finish(ctx context.Context, id uint64, status string, durationMS int64, errText string) error {
	if !s.Enabled() || id == 0 {
		return nil
	}
	now := time.Now().UTC()
	return s.db.WithContext(ctx).Model(&TaskRun{}).
		Where("id = ? AND status = ?", id, TaskRunRunning).
		Updates(map[string]any{
			"status":      status,
			"duration_ms": durationMS,
			"error":       truncateRunes(errText, 900),
			"finished_at": now,
		}).Error
}

// List 按筛选条件分页返回历史，最新在前。
func (s *TaskRunStore) List(ctx context.Context, f TaskRunFilter) ([]TaskRun, int64, error) {
	if !s.Enabled() {
		return []TaskRun{}, 0, nil
	}
	// Count 会改掉 SELECT 子句；两次查询各自建链，避免 Find 带着 count 的投影。
	var total int64
	if err := s.filtered(s.db.WithContext(ctx).Model(&TaskRun{}), f).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	page, size := f.Page, f.PageSize
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	items := []TaskRun{}
	err := s.filtered(s.db.WithContext(ctx).Model(&TaskRun{}), f).
		Order("started_at DESC").Order("id DESC").
		Offset((page - 1) * size).Limit(size).Find(&items).Error
	if err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// Delete 删除符合筛选条件的已完成行，返回删除条数。
//
// 仍处于 running 的行不删：它不是「历史」，删掉只会掩盖正在跑的任务。
func (s *TaskRunStore) Delete(ctx context.Context, f TaskRunFilter) (int64, error) {
	if !s.Enabled() {
		return 0, nil
	}
	q := s.filtered(s.db.WithContext(ctx).Model(&TaskRun{}), f)
	// 条件里永远带着 status <> running，所以批量删除不会被 GORM 的「无条件删除」保护挡住。
	res := q.Where("status <> ?", TaskRunRunning).Delete(&TaskRun{})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

// Cleanup 做两项每日维护：
//   - 删除 finished_at 早于 retainBefore 的行；
//   - 把 started_at 早于 orphanBefore 仍为 running 的行标记为失败，
//     worker 重启后不会再有人认领它们。
//
// 返回删除 + 回收的条数。
func (s *TaskRunStore) Cleanup(ctx context.Context, retainBefore, orphanBefore time.Time) (int64, error) {
	if !s.Enabled() {
		return 0, nil
	}
	db := s.db.WithContext(ctx)
	var total int64

	res := db.Where("finished_at IS NOT NULL AND finished_at < ?", retainBefore).Delete(&TaskRun{})
	if res.Error != nil {
		return total, res.Error
	}
	total += res.RowsAffected

	reclaimed := db.Model(&TaskRun{}).
		Where("status = ? AND started_at < ?", TaskRunRunning, orphanBefore).
		Updates(map[string]any{
			"status":      TaskRunFailure,
			"error":       "执行未完成：worker 退出或任务超时未被回收",
			"finished_at": time.Now().UTC(),
		})
	if reclaimed.Error != nil {
		return total, reclaimed.Error
	}
	total += reclaimed.RowsAffected
	return total, nil
}

// Types 返回历史上出现过的任务类型，供筛选下拉使用。
func (s *TaskRunStore) Types(ctx context.Context) ([]string, error) {
	if !s.Enabled() {
		return []string{}, nil
	}
	out := []string{}
	err := s.db.WithContext(ctx).Model(&TaskRun{}).
		Distinct("type").Order("type ASC").Pluck("type", &out).Error
	if err != nil {
		return nil, err
	}
	return out, nil
}

// filtered 把筛选条件套到查询上。
func (s *TaskRunStore) filtered(q *gorm.DB, f TaskRunFilter) *gorm.DB {
	if f.Type != "" {
		q = q.Where("type = ?", f.Type)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if !f.From.IsZero() {
		q = q.Where("started_at >= ?", f.From)
	}
	if !f.To.IsZero() {
		q = q.Where("started_at <= ?", f.To)
	}
	return q
}

// ValidTaskRunStatus 判断状态过滤值是否合法；空串由调用方先排除。
func ValidTaskRunStatus(v string) bool {
	switch v {
	case TaskRunRunning, TaskRunSuccess, TaskRunFailure:
		return true
	}
	return false
}

// truncateRunes 按字符截断，避免中文错误信息被切成非法 UTF-8 被 PostgreSQL 拒绝。
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	// 字节数不超过 max 时必然不超过 max 个字符，先快速放行。
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return strings.TrimSpace(string(runes[:max]))
}
