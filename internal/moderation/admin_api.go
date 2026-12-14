package moderation

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
)

// 审核台与词库的后台查询/维护入口。
//
// 这些都挂在 AuditService 上：审核台是「自动漏斗的人工兜底」，
// 与举报（Report）是两条独立流程。

// TaskFilter 是审核台列表的筛选条件。
type TaskFilter struct {
	Status     string
	RiskLevel  string
	TargetType string
}

// ListTasks 分页返回审核任务（pending 优先，先到先审）。
func (s *AuditService) ListTasks(ctx context.Context, f TaskFilter, page, size int) ([]ModerationTask, int64, error) {
	if s == nil || s.db == nil {
		return nil, 0, nil
	}
	page, size = normalizePage(page, size)
	q := s.db.WithContext(ctx).Model(&ModerationTask{})
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if f.RiskLevel != "" {
		q = q.Where("ai_risk_level = ?", f.RiskLevel)
	}
	if f.TargetType != "" {
		q = q.Where("target_type = ?", f.TargetType)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var items []ModerationTask
	err := q.Order("CASE WHEN status = 'pending' THEN 0 ELSE 1 END, created_at ASC").
		Offset((page - 1) * size).Limit(size).Find(&items).Error
	return items, total, err
}

// GetTask 读取单个任务。
func (s *AuditService) GetTask(ctx context.Context, id int64) (*ModerationTask, error) {
	if s == nil || s.db == nil {
		return nil, errNotFound("审核任务不存在")
	}
	var task ModerationTask
	err := s.db.WithContext(ctx).Take(&task, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errNotFound("审核任务不存在")
	}
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// PendingCount 返回待审数量（后台红点/仪表盘用）。
func (s *AuditService) PendingCount(ctx context.Context) int64 {
	if s == nil || s.db == nil {
		return 0
	}
	var n int64
	_ = s.db.WithContext(ctx).Raw(
		`SELECT COUNT(*) FROM moderation_tasks WHERE status = ?`, TaskPending).Scan(&n).Error
	return n
}

// ListWords 分页返回词库。
func (s *AuditService) ListWords(ctx context.Context, keyword string, page, size int) ([]ModerationWord, int64, error) {
	if s == nil || s.db == nil {
		return nil, 0, nil
	}
	page, size = normalizePage(page, size)
	q := s.db.WithContext(ctx).Model(&ModerationWord{})
	if kw := strings.TrimSpace(keyword); kw != "" {
		q = q.Where("word ILIKE ?", "%"+kw+"%")
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var items []ModerationWord
	err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&items).Error
	return items, total, err
}

// WordInput 是词条创建/更新入参。
type WordInput struct {
	ID          int64
	Word        string
	Category    string
	ActionLevel string
	IsEnabled   bool
}

// SaveWord 新增或更新词条，并在成功后立即热加载自动机。
//
// 热加载放在写之后而不是等每 5 分钟的任务：站长刚加的词应当马上生效
// （至少在审核台自己这台节点上）。多节点场景下其余节点最迟 5 分钟跟进。
func (s *AuditService) SaveWord(ctx context.Context, in WordInput, loader wordLister) (*ModerationWord, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("审核服务不可用")
	}
	word := strings.TrimSpace(in.Word)
	if word == "" {
		return nil, errInvalid("词条不能为空")
	}
	if len([]rune(word)) > 128 {
		return nil, errInvalid("词条不能超过 128 个字符")
	}
	category := strings.TrimSpace(in.Category)
	if category == "" {
		category = "general"
	}
	action := normalizeAction(in.ActionLevel)
	now := time.Now().UTC()

	if in.ID > 0 {
		res := s.db.WithContext(ctx).Exec(`
			UPDATE moderation_words
			SET word = ?, category = ?, action_level = ?, is_enabled = ?, updated_at = ?
			WHERE id = ?`, word, category, action, in.IsEnabled, now, in.ID)
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected == 0 {
			return nil, errNotFound("词条不存在")
		}
	} else {
		res := s.db.WithContext(ctx).Exec(`
			INSERT INTO moderation_words (word, category, action_level, is_enabled, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (word) DO UPDATE
			SET category = EXCLUDED.category, action_level = EXCLUDED.action_level,
			    is_enabled = EXCLUDED.is_enabled, updated_at = EXCLUDED.updated_at`,
			word, category, action, in.IsEnabled, now, now)
		if res.Error != nil {
			return nil, res.Error
		}
	}

	if s.ac != nil && loader != nil {
		if _, err := s.ac.Reload(ctx, loader); err != nil {
			// 词已经写库，热加载失败只影响本节点即时生效；记 Warn 不回滚。
			s.log.Warn("词库热加载失败（下轮定时任务会重试）", "err", err)
		}
	}

	var out ModerationWord
	if err := s.db.WithContext(ctx).Where("word = ?", word).Take(&out).Error; err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteWord 删除词条并热加载。
func (s *AuditService) DeleteWord(ctx context.Context, id int64, loader wordLister) error {
	if s == nil || s.db == nil {
		return errors.New("审核服务不可用")
	}
	res := s.db.WithContext(ctx).Exec(`DELETE FROM moderation_words WHERE id = ?`, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errNotFound("词条不存在")
	}
	if s.ac != nil && loader != nil {
		if _, err := s.ac.Reload(ctx, loader); err != nil {
			s.log.Warn("词库热加载失败", "err", err)
		}
	}
	return nil
}

// ReloadWords 从数据库热加载 L1 词库，返回是否真的重建了自动机。
//
// 供 Asynq 定时任务与后台写词后调用：只有 MAX(updated_at) 变化才重建。
func (s *AuditService) ReloadWords(ctx context.Context) (int, error) {
	if s == nil || s.ac == nil || s.db == nil {
		return 0, nil
	}
	rebuilt, err := s.ac.Reload(ctx, &WordSource{DB: s.db})
	if err != nil {
		return 0, err
	}
	if rebuilt {
		return 1, nil
	}
	return 0, nil
}

// LoadWords 由装配层注入到 AutomatonStore.Reload（与 WordSource 等价）。
func LoadWords(db *gorm.DB) *WordSource { return &WordSource{DB: db} }

// WordLoader 暴露给装配层的词库加载器（与 AutomatonStore.Reload 共用）。
func (s *AuditService) WordLoader(db *gorm.DB) wordLister {
	return &WordSource{DB: db}
}

// normalizePage 收敛分页参数。
func normalizePage(page, size int) (int, int) {
	if page < 1 {
		page = 1
	}
	if size <= 0 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	return page, size
}
