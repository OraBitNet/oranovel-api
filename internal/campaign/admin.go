package campaign

import (
	"bytes"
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

// Validate 校验入参的基础字段。
//
// 只做与机制无关的字段校验（code/标题/时间/预算/JSON 合法性）；活动类型的
// 合法性与 rule_config 的具体规则由 ValidateWithRegistry 交给机制注册表校验，
// 这样新增机制无需改动本方法。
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

// ValidateWithRegistry 在基础字段校验之后，用机制注册表校验活动类型与规则配置。
//
// 类型必须解析到已注册的机制（未知类型在任何状态下都拒绝）。草稿（status=draft
// 或留空默认 draft）允许空/未配置的 rule_config——后台「新建活动」会先建一个只含
// 基础字段的骨架，此时只要求 JSON 合法（Validate 已校验）并跳过机制规则校验；
// 非草稿状态则必须通过机制的 Validate 归一化与规则校验，归一化结果写回
// in.RuleConfig，落库的是补齐默认值后的稳定形态。
func (in *CampaignInput) ValidateWithRegistry(reg *Registry) error {
	// 状态为空时默认 draft（与 Validate 内部一致），草稿允许空/未配置规则。
	allowEmptyRule := in.Status == "" || in.Status == StatusDraft
	return in.validateWithRegistry(reg, allowEmptyRule)
}

// validateWithRegistry 是 ValidateWithRegistry 与 UpdateCampaign 复用的校验内核。
//
// allowEmptyRule 为 true（草稿骨架）时只做基础字段与 JSON 合法性校验并跳过机制
// 规则校验；否则用机制 Validate 校验并归一化 rule_config。无论哪种情况，类型都
// 必须能解析到已注册机制，未知类型一律拒绝。
func (in *CampaignInput) validateWithRegistry(reg *Registry, allowEmptyRule bool) error {
	if err := in.Validate(); err != nil {
		return err
	}
	if reg == nil {
		return errors.New("活动机制注册表未装配")
	}
	m, ok := reg.Resolve(in.CampaignType)
	if !ok {
		return fmt.Errorf("未知的活动类型: %s", in.CampaignType)
	}
	if allowEmptyRule {
		return nil
	}
	normalized, err := m.Validate(in.RuleConfig)
	if err != nil {
		return err
	}
	in.RuleConfig = normalized
	return nil
}

// CreateCampaign 新建活动。
func (s *Service) CreateCampaign(ctx context.Context, in CampaignInput) (*Campaign, error) {
	if err := in.ValidateWithRegistry(s.registry); err != nil {
		return nil, err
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
//
// code 与 campaign_type 一经创建不可修改：入参为空时沿用原值，不同则报错。
func (s *Service) UpdateCampaign(ctx context.Context, id int64, in CampaignInput) (*Campaign, error) {
	if id <= 0 {
		return nil, ErrCampaignNotFound
	}
	cur, err := s.CampaignByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if in.Code == "" {
		in.Code = cur.Code
	} else if in.Code != cur.Code {
		return nil, errors.New("活动 code 创建后不可修改")
	}
	if in.CampaignType == "" {
		in.CampaignType = cur.CampaignType
	} else if in.CampaignType != cur.CampaignType {
		return nil, errors.New("活动类型创建后不可修改")
	}
	// 只有「当前本就是草稿且仍保持草稿」时才允许空/未配置的 rule_config；
	// 一旦要转为 active 或原状态已非草稿，都必须完整校验规则。
	allowEmptyRule := cur.Status == StatusDraft && (in.Status == "" || in.Status == StatusDraft)
	if err := in.validateWithRegistry(s.registry, allowEmptyRule); err != nil {
		return nil, err
	}
	// 预算上限与规则可能被改动，但已用额度绝不在此处清零——
	// 重置预算是一个单独的、需要显式操作的接口（ResetBudget）。
	var c Campaign
	err = s.db.WithContext(ctx).Raw(`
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
	s.InvalidateCampaignCache(ctx, c.Code)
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
		s.InvalidateCampaignCache(ctx, cur.Code)
		return &cur, nil
	}
	s.InvalidateCampaignCache(ctx, c.Code)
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
	s.InvalidateCampaignCache(ctx, c.Code)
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

// SaveCampaignConfig 保存活动规则与 UI 配置。
//
// 只有 draft / paused 允许改规则：active 状态下改规则会让用户看到的档位与
// 已建立的进度/领取记录错位，必须显式暂停后再改。规则经机制 Validate 归一化，
// ui_config 必须是合法 JSON（空则记 {}）；成功后 version+1 并失效活动缓存。
func (s *Service) SaveCampaignConfig(ctx context.Context, id int64, ruleConfig, uiConfig json.RawMessage) (*Campaign, error) {
	cur, err := s.CampaignByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if cur.Status != StatusDraft && cur.Status != StatusPaused {
		return nil, errors.New("活动进行中不能修改规则，请先暂停")
	}
	m, ok := s.registry.Resolve(cur.CampaignType)
	if !ok {
		return nil, fmt.Errorf("未知的活动类型: %s", cur.CampaignType)
	}
	normalized, err := m.Validate(ruleConfig)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(uiConfig)) == 0 {
		uiConfig = json.RawMessage(`{}`)
	}
	if !json.Valid(uiConfig) {
		return nil, errors.New("活动 UI 配置不是合法 JSON")
	}
	var c Campaign
	err = s.db.WithContext(ctx).Raw(`
		UPDATE campaigns
		SET rule_config = ?::jsonb, ui_config = ?::jsonb, version = version + 1, updated_at = now()
		WHERE id = ?
		RETURNING id, code, title, campaign_type, status, start_at, end_at,
		          max_budget_amount, used_budget_amount, trigger_event,
		          rule_config, ui_config, version, created_at, updated_at`,
		string(normalized), string(uiConfig), id).Scan(&c).Error
	if err != nil {
		return nil, err
	}
	if c.ID == 0 {
		return nil, ErrCampaignNotFound
	}
	s.InvalidateCampaignCache(ctx, c.Code)
	return &c, nil
}

// PreviewCampaignConfig 校验并归一化配置，返回预览结果（不写库、不写审计）。
//
// 返回归一化后的 rule_config、ui_config 与粗预算估算，供后台「发布前预览」。
func (s *Service) PreviewCampaignConfig(ctx context.Context, id int64, ruleConfig, uiConfig json.RawMessage) (map[string]any, error) {
	cur, err := s.CampaignByID(ctx, id)
	if err != nil {
		return nil, err
	}
	m, ok := s.registry.Resolve(cur.CampaignType)
	if !ok {
		return nil, fmt.Errorf("未知的活动类型: %s", cur.CampaignType)
	}
	normalized, err := m.Validate(ruleConfig)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(uiConfig)) == 0 {
		uiConfig = json.RawMessage(`{}`)
	}
	if !json.Valid(uiConfig) {
		return nil, errors.New("活动 UI 配置不是合法 JSON")
	}
	return map[string]any{
		"rule_config":     normalized,
		"ui_config":       uiConfig,
		"budget_estimate": estimateBudget(cur.MaxBudgetAmount, normalized),
	}, nil
}

// PublishCampaign 发布活动：状态变为 active、写入 published_at、version+1。
//
// 只有 draft / paused 允许发布；发布前用机制 Validate 复核现有 rule_config，
// 脏规则不允许上线。成功后失效活动缓存，让新配置在 30 秒内全实例生效。
func (s *Service) PublishCampaign(ctx context.Context, id int64) (*Campaign, error) {
	cur, err := s.CampaignByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if cur.Status != StatusDraft && cur.Status != StatusPaused {
		return nil, errors.New("只有草稿或暂停的活动可以发布")
	}
	m, ok := s.registry.Resolve(cur.CampaignType)
	if !ok {
		return nil, fmt.Errorf("未知的活动类型: %s", cur.CampaignType)
	}
	if _, err := m.Validate(cur.RuleConfig); err != nil {
		return nil, err
	}
	var c Campaign
	err = s.db.WithContext(ctx).Raw(`
		UPDATE campaigns
		SET status = ?, published_at = now(), version = version + 1, updated_at = now()
		WHERE id = ?
		RETURNING id, code, title, campaign_type, status, start_at, end_at,
		          max_budget_amount, used_budget_amount, trigger_event,
		          rule_config, ui_config, version, created_at, updated_at, published_at`,
		StatusActive, id).Scan(&c).Error
	if err != nil {
		return nil, err
	}
	if c.ID == 0 {
		return nil, ErrCampaignNotFound
	}
	s.InvalidateCampaignCache(ctx, c.Code)
	return &c, nil
}

// estimateBudget 给出活动配置的粗略预算估算（不写库）。
//
// 口径：每用户满档可领取的赠币总额（非币奖励按 0 计），以及档位（奖励节点）
// 数量与活动预算上限。不同机制的规则形态各异，这里只做与机制无关的通用解析：
// 数组型档位（task.tiers / checkin.streak）逐个累加 reward.coins，
// 固定奖励（checkin.daily_reward / contest.streak_reward）单独计入。
func estimateBudget(maxBudget int64, ruleConfig json.RawMessage) map[string]any {
	var doc map[string]any
	_ = json.Unmarshal(ruleConfig, &doc)

	var coins int64
	tiers := 0
	addCoins := func(v any) {
		if n, ok := v.(float64); ok && n > 0 {
			coins += int64(n)
		}
	}
	addReward := func(v any) {
		if rw, ok := v.(map[string]any); ok {
			addCoins(rw["coins"])
		}
	}

	for _, key := range []string{"tiers", "streak"} {
		if arr, ok := doc[key].([]any); ok {
			for _, it := range arr {
				tiers++
				if m, ok := it.(map[string]any); ok {
					addReward(m["reward"])
				}
			}
		}
	}
	for _, key := range []string{"daily_reward", "streak_reward"} {
		if rw, ok := doc[key].(map[string]any); ok {
			tiers++
			addCoins(rw["coins"])
		}
	}

	return map[string]any{
		"tier_count":        tiers,
		"coins_per_user":    coins,
		"max_budget_amount": maxBudget,
	}
}
