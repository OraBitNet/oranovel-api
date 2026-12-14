package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

// 活动运营接口（后台 JSON API 的数据层）。
//
// 所有写操作都只改白名单字段；code 一经创建不可修改（它是幂等键与
// user_campaign_claims 的语义锚点）。

// CampaignInput 是新建/编辑活动的入参。
type CampaignInput struct {
	Code            string          `json:"code"`
	Title           string          `json:"title"`
	CampaignType    string          `json:"campaign_type"`
	Status          string          `json:"status"`
	StartAt         time.Time       `json:"start_at"`
	EndAt           time.Time       `json:"end_at"`
	MaxBudgetAmount int64           `json:"max_budget_amount"`
	TriggerEvent    string          `json:"trigger_event"`
	RuleConfig      json.RawMessage `json:"rule_config"`
	UIConfig        json.RawMessage `json:"ui_config"`
}

// Validate 校验入参。
func (in *CampaignInput) Validate() error {
	in.Code = strings.TrimSpace(in.Code)
	in.Title = strings.TrimSpace(in.Title)
	if in.Code == "" || len(in.Code) > 64 {
		return errors.New("活动 code 必填且不超过 64 字符")
	}
	for _, r := range in.Code {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return errors.New("活动 code 只能包含小写字母、数字与下划线")
		}
	}
	if in.Title == "" || len([]rune(in.Title)) > 128 {
		return errors.New("活动标题必填且不超过 128 字符")
	}
	switch in.CampaignType {
	case TypeReaderTask, TypeWritingContest, TypeFlashFree, TypeRechargePromo:
	default:
		return fmt.Errorf("未知的活动类型: %s", in.CampaignType)
	}
	if in.StartAt.IsZero() || in.EndAt.IsZero() {
		return errors.New("活动开始与结束时间必填")
	}
	if !in.StartAt.Before(in.EndAt) {
		return errors.New("活动开始时间必须早于结束时间")
	}
	if in.MaxBudgetAmount < 0 {
		return errors.New("预算上限不能为负（0 表示不限）")
	}
	if len(in.RuleConfig) == 0 {
		in.RuleConfig = json.RawMessage(`{}`)
	}
	if !json.Valid(in.RuleConfig) {
		return errors.New("活动规则不是合法 JSON")
	}
	if len(in.UIConfig) == 0 {
		in.UIConfig = json.RawMessage(`{}`)
	}
	if !json.Valid(in.UIConfig) {
		return errors.New("活动 UI 配置不是合法 JSON")
	}
	if in.Status == "" {
		in.Status = StatusDraft
	}
	return nil
}

// CreateCampaign 新建活动。
func (s *Service) CreateCampaign(ctx context.Context, in CampaignInput) (*Campaign, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}
	// 阅读宝箱的档位必须自洽：解析失败/档位非法就拒绝建活动。
	if in.CampaignType == TypeReaderTask {
		rc, err := ParseRuleConfig(in.RuleConfig)
		if err != nil {
			return nil, err
		}
		if _, err := rc.Normalize(); err != nil {
			return nil, err
		}
	}
	var c Campaign
	err := s.db.WithContext(ctx).Raw(`
		INSERT INTO campaigns (code, title, campaign_type, status, start_at, end_at,
		                       max_budget_amount, used_budget_amount, trigger_event,
		                       rule_config, ui_config)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?::jsonb, ?::jsonb)
		RETURNING id, code, title, campaign_type, status, start_at, end_at,
		          max_budget_amount, used_budget_amount, trigger_event,
		          rule_config, ui_config, version, created_at, updated_at`,
		in.Code, in.Title, in.CampaignType, in.Status, in.StartAt, in.EndAt,
		in.MaxBudgetAmount, in.TriggerEvent, string(in.RuleConfig), string(in.UIConfig)).
		Scan(&c).Error
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			return nil, fmt.Errorf("活动 code %s 已存在", in.Code)
		}
		return nil, err
	}
	return &c, nil
}

// UpdateCampaign 编辑活动（只改白名单字段）。
func (s *Service) UpdateCampaign(ctx context.Context, id int64, in CampaignInput) (*Campaign, error) {
	if id <= 0 {
		return nil, ErrCampaignNotFound
	}
	if err := in.Validate(); err != nil {
		return nil, err
	}
	// 预算上限与规则可能被改动，但已用额度绝不在此处清零——
	// 重置预算是一个单独的、需要显式操作的接口（ResetBudget）。
	var c Campaign
	err := s.db.WithContext(ctx).Raw(`
		UPDATE campaigns
		SET title = ?, status = ?, start_at = ?, end_at = ?,
		    max_budget_amount = ?, trigger_event = ?,
		    rule_config = ?::jsonb, ui_config = ?::jsonb,
		    version = version + 1
		WHERE id = ?
		RETURNING id, code, title, campaign_type, status, start_at, end_at,
		          max_budget_amount, used_budget_amount, trigger_event,
		          rule_config, ui_config, version, created_at, updated_at`,
		in.Title, in.Status, in.StartAt, in.EndAt, in.MaxBudgetAmount,
		in.TriggerEvent, string(in.RuleConfig), string(in.UIConfig), id).Scan(&c).Error
	if err != nil {
		return nil, err
	}
	if c.ID == 0 {
		return nil, ErrCampaignNotFound
	}
	return &c, nil
}

// SetStatus 切换活动状态。
//
// 允许 draft/paused→active、active→paused/ended。circuit_broken 是系统状态，
// 运营想恢复必须先 ResetBudget（把 used_budget_amount 清零并回到 active），
// 否则「熔断」形同虚设——点一下就能继续超发。
func (s *Service) SetStatus(ctx context.Context, id int64, status string) (*Campaign, error) {
	switch status {
	case StatusDraft, StatusActive, StatusPaused, StatusEnded:
	default:
		return nil, fmt.Errorf("非法状态: %s", status)
	}
	var c Campaign
	err := s.db.WithContext(ctx).Raw(`
		UPDATE campaigns SET status = ?, version = version + 1
		WHERE id = ? AND status <> ?
		RETURNING id, code, title, campaign_type, status, start_at, end_at,
		          max_budget_amount, used_budget_amount, trigger_event,
		          rule_config, ui_config, version, created_at, updated_at`,
		status, id, StatusCircuitBroken).Scan(&c).Error
	if err != nil {
		return nil, err
	}
	if c.ID == 0 {
		// 要么不存在，要么正处于 circuit_broken。
		var cur Campaign
		if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&cur).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, ErrCampaignNotFound
			}
			return nil, err
		}
		if cur.Status == StatusCircuitBroken {
			return nil, errors.New("活动已熔断，请先重置预算")
		}
		return &cur, nil
	}
	return &c, nil
}

// ResetBudget 重置已用额度并把活动恢复为 active（熔断后的运营恢复手段）。
func (s *Service) ResetBudget(ctx context.Context, id int64) (*Campaign, error) {
	var c Campaign
	err := s.db.WithContext(ctx).Raw(`
		UPDATE campaigns
		SET used_budget_amount = 0, status = ?, version = version + 1
		WHERE id = ?
		RETURNING id, code, title, campaign_type, status, start_at, end_at,
		          max_budget_amount, used_budget_amount, trigger_event,
		          rule_config, ui_config, version, created_at, updated_at`,
		StatusActive, id).Scan(&c).Error
	if err != nil {
		return nil, err
	}
	if c.ID == 0 {
		return nil, ErrCampaignNotFound
	}
	return &c, nil
}

// ListCampaigns 分页列出活动（后台）。
func (s *Service) ListCampaigns(ctx context.Context, campaignType string, page, size int) ([]Campaign, int64, error) {
	if page < 1 {
		page = 1
	}
	if size <= 0 || size > 100 {
		size = 20
	}
	q := s.db.WithContext(ctx).Model(&Campaign{})
	if campaignType != "" {
		q = q.Where("campaign_type = ?", campaignType)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []Campaign
	if err := q.Order("status ASC, created_at DESC").
		Offset((page - 1) * size).Limit(size).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// CampaignByID 读取单个活动。
func (s *Service) CampaignByID(ctx context.Context, id int64) (*Campaign, error) {
	var c Campaign
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&c).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrCampaignNotFound
		}
		return nil, err
	}
	return &c, nil
}

// CampaignStats 是后台活动列表的附加统计。
type CampaignStats struct {
	Claimed         int64 `json:"claimed"`
	GrantPending    int64 `json:"grant_pending"`
	RemainingBudget int64 `json:"remaining_budget"` // -1 表示不限
	ActiveTiers     int64 `json:"active_tiers"`
}

// Stats 计算某活动的领奖统计。
func (s *Service) Stats(ctx context.Context, campaignID int64) (CampaignStats, error) {
	var st CampaignStats
	err := s.db.WithContext(ctx).Raw(`
		SELECT
			COUNT(*) FILTER (WHERE status = 'claimed') AS claimed,
			COUNT(*) FILTER (WHERE status = 'grant_pending') AS grant_pending,
			COUNT(DISTINCT tier_key) FILTER (WHERE status IN ('in_progress','claimable')) AS active_tiers
		FROM user_campaign_claims WHERE campaign_id = ?`, campaignID).
		Scan(&st).Error
	if err != nil {
		return st, err
	}
	used, max, err := s.budgetSnapshot(ctx, campaignID)
	if err != nil {
		return st, err
	}
	if max <= 0 {
		st.RemainingBudget = -1
	} else {
		st.RemainingBudget = max - used
		if st.RemainingBudget < 0 {
			st.RemainingBudget = 0
		}
	}
	return st, nil
}
