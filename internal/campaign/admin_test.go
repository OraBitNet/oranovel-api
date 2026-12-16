package campaign_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
	"git.orabit.net/orabit/oranovel-api/internal/campaign/mechanics/checkin"
	"git.orabit.net/orabit/oranovel-api/internal/campaign/mechanics/flashfree"
	"git.orabit.net/orabit/oranovel-api/internal/campaign/mechanics/task"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// newMiniRedis 起一个进程内 miniredis 并返回 go-redis 客户端。
func newMiniRedis(t *testing.T) *redis.Client {
	t.Helper()
	mr := miniredis.RunT(t)
	return redis.NewClient(&redis.Options{Addr: mr.Addr()})
}

// newTestRegistry 构造带常用机制的注册表（与装配入口注册的子集一致）。
func newTestRegistry() *campaign.Registry {
	reg := campaign.NewRegistry()
	reg.Register(task.New())
	reg.Register(checkin.New())
	reg.Register(flashfree.New())
	return reg
}

// newRegistryService 构造带机制注册表的服务；rdb 可为 nil。
func newRegistryService(t *testing.T, db *gorm.DB, rdb *redis.Client) *campaign.Service {
	t.Helper()
	return campaign.NewService(campaign.Options{
		DB: db, Redis: rdb, Ledger: newLedger(t, db), Log: logger(), Loc: time.UTC,
		Registry: newTestRegistry(),
	})
}

func validInput(campaignType string, rule string) campaign.CampaignInput {
	return campaign.CampaignInput{
		Code:         "test_campaign",
		Title:        "测试活动",
		CampaignType: campaignType,
		StartAt:      time.Now(),
		EndAt:        time.Now().Add(24 * time.Hour),
		RuleConfig:   json.RawMessage(rule),
	}
}

const validTaskRule = `{"metric":{"key":"read_seconds","event":"reading.heartbeat","aggregate":"sum"},` +
	`"cycle":{"kind":"daily"},"tiers":[{"key":"t1","target":60,"reward":{"type":"bonus_coins","coins":10}}]}`

// TestValidateWithRegistryRejectsUnknownType 未注册的类型必须在落库前被拒绝。
func TestValidateWithRegistryRejectsUnknownType(t *testing.T) {
	in := validInput("lottery", `{}`)
	if err := in.ValidateWithRegistry(newTestRegistry()); err == nil {
		t.Fatal("未知活动类型应被拒绝")
	}
}

// TestValidateWithRegistryRejectsDirtyRule 机制自带的规则校验必须生效。
func TestValidateWithRegistryRejectsDirtyRule(t *testing.T) {
	cases := []struct {
		name string
		rule string
	}{
		{"task 缺档位", `{"metric":{"key":"read_seconds"},"cycle":{"kind":"daily"},"tiers":[]}`},
		{"task 非法聚合", `{"metric":{"key":"read_seconds","aggregate":"avg"},` +
			`"cycle":{"kind":"daily"},"tiers":[{"key":"t1","target":60,"reward":{"type":"bonus_coins","coins":10}}]}`},
		{"checkin 缺每日奖励", `{"cycle":{"kind":"daily"}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			typ := "task"
			if c.name == "checkin 缺每日奖励" {
				typ = "checkin"
			}
			in := validInput(typ, c.rule)
			// 非草稿才会触发机制规则校验：这里显式置为 active。
			in.Status = campaign.StatusActive
			if err := in.ValidateWithRegistry(newTestRegistry()); err == nil {
				t.Fatalf("脏规则应被拒绝: %s", c.rule)
			}
		})
	}
}

// TestValidateWithRegistryNormalizes 合法规则应被归一化后写回 RuleConfig。
func TestValidateWithRegistryNormalizes(t *testing.T) {
	in := validInput("task", validTaskRule)
	// 归一化只在非草稿状态下发生。
	in.Status = campaign.StatusActive
	if err := in.ValidateWithRegistry(newTestRegistry()); err != nil {
		t.Fatalf("合法规则不应报错: %v", err)
	}
	if len(in.RuleConfig) == 0 {
		t.Fatal("归一化后的 RuleConfig 不应为空")
	}
	var got map[string]any
	if err := json.Unmarshal(in.RuleConfig, &got); err != nil {
		t.Fatalf("归一化规则不是合法 JSON: %v", err)
	}
	if got["metric"] == nil || got["tiers"] == nil {
		t.Fatalf("归一化规则缺少关键字段: %s", string(in.RuleConfig))
	}
}

// TestValidateWithRegistryDraftAllowsEmptyRule 草稿允许空规则（不传 rule_config），
// 但仍拒绝未知类型；非草稿状态空规则必须报错。纯逻辑，不依赖数据库。
func TestValidateWithRegistryDraftAllowsEmptyRule(t *testing.T) {
	reg := newTestRegistry()

	draft := validInput("task", "")
	draft.Status = campaign.StatusDraft
	if err := draft.ValidateWithRegistry(reg); err != nil {
		t.Fatalf("草稿空规则应通过: %v", err)
	}

	// 状态留空默认 draft：同样允许空规则。
	empty := validInput("task", "")
	empty.Status = ""
	if err := empty.ValidateWithRegistry(reg); err != nil {
		t.Fatalf("默认草稿空规则应通过: %v", err)
	}

	// 草稿 + 未知类型：仍拒绝。
	unknown := validInput("lottery", "")
	unknown.Status = campaign.StatusDraft
	if err := unknown.ValidateWithRegistry(reg); err == nil {
		t.Fatal("草稿未知类型仍应被拒绝")
	}

	// active + 空规则：必须报错（走机制规则校验）。
	active := validInput("task", "")
	active.Status = campaign.StatusActive
	if err := active.ValidateWithRegistry(reg); err == nil {
		t.Fatal("active 空规则应被拒绝")
	}
}

// TestCreateCampaignDraftAllowsEmptyRule 新建草稿活动允许不传 rule_config：
// 前端「新建活动」先落一个只含基础字段的骨架，规则随后再配置。
func TestCreateCampaignDraftAllowsEmptyRule(t *testing.T) {
	db := testdb.Start(t)
	svc := newRegistryService(t, db, nil)
	in := campaign.CampaignInput{
		Code:         "draft_no_rule",
		Title:        "草稿活动",
		CampaignType: campaign.TypeTask,
		Status:       campaign.StatusDraft,
		StartAt:      time.Now(),
		EndAt:        time.Now().Add(24 * time.Hour),
	}
	got, err := svc.CreateCampaign(context.Background(), in)
	if err != nil {
		t.Fatalf("新建草稿活动不应因空规则失败: %v", err)
	}
	if got.Status != campaign.StatusDraft {
		t.Fatalf("新建后状态 = %s, want draft", got.Status)
	}
	if len(got.RuleConfig) != 0 && string(got.RuleConfig) != "{}" {
		t.Fatalf("草稿空规则应落库为 {}, 实际 = %s", string(got.RuleConfig))
	}
}

// TestCreateCampaignActiveRejectsEmptyRule 直接创建 active 活动时，空规则必须被拒绝。
func TestCreateCampaignActiveRejectsEmptyRule(t *testing.T) {
	db := testdb.Start(t)
	svc := newRegistryService(t, db, nil)
	in := campaign.CampaignInput{
		Code:         "active_no_rule",
		Title:        "上线即空规则",
		CampaignType: campaign.TypeTask,
		Status:       campaign.StatusActive,
		StartAt:      time.Now(),
		EndAt:        time.Now().Add(24 * time.Hour),
	}
	if _, err := svc.CreateCampaign(context.Background(), in); err == nil {
		t.Fatal("active 活动空规则应被拒绝")
	}
}

// TestUpdateCampaignDraftAllowsEmptyRule 编辑草稿活动时仍允许空规则；
// 但把草稿改为 active 时必须完整校验规则。
func TestUpdateCampaignDraftAllowsEmptyRule(t *testing.T) {
	db := testdb.Start(t)
	svc := newRegistryService(t, db, nil)
	c := seedCampaignRow(t, db, "upd_draft_empty", campaign.TypeTask, campaign.StatusDraft, `{}`)
	base := campaign.CampaignInput{
		Title:   "草稿改名",
		Status:  campaign.StatusDraft,
		StartAt: time.Now(),
		EndAt:   time.Now().Add(24 * time.Hour),
	}
	if _, err := svc.UpdateCampaign(context.Background(), c.ID, base); err != nil {
		t.Fatalf("编辑草稿空规则应成功: %v", err)
	}
	// 改为 active 且空规则：必须被拒绝。
	activate := base
	activate.Status = campaign.StatusActive
	if _, err := svc.UpdateCampaign(context.Background(), c.ID, activate); err == nil {
		t.Fatal("草稿改 active 且空规则应被拒绝")
	}
}

// seedCampaignRow 直接插入一条活动并返回其快照。
func seedCampaignRow(t *testing.T, db *gorm.DB, code, typ, status, ruleJSON string) *campaign.Campaign {
	t.Helper()
	var c campaign.Campaign
	err := db.Raw(`
		INSERT INTO campaigns (code, title, campaign_type, status, start_at, end_at,
		                       max_budget_amount, rule_config)
		VALUES (?, '测试活动', ?, ?, now() - interval '1 day', now() + interval '1 day', 0, ?::jsonb)
		RETURNING id, code, campaign_type, status, version`,
		code, typ, status, ruleJSON).Scan(&c).Error
	if err != nil {
		t.Fatalf("插入活动失败: %v", err)
	}
	return &c
}

// TestSaveCampaignConfigRejectsActive active 状态修改规则必须被拒绝。
func TestSaveCampaignConfigRejectsActive(t *testing.T) {
	db := testdb.Start(t)
	svc := newRegistryService(t, db, nil)
	c := seedCampaignRow(t, db, "active_camp", campaign.TypeTask, campaign.StatusActive, validTaskRule)
	_, err := svc.SaveCampaignConfig(context.Background(), c.ID, json.RawMessage(validTaskRule), nil)
	if err == nil {
		t.Fatal("active 活动改规则应被拒绝")
	}
}

// TestSaveCampaignConfigDraft 草稿保存规则应成功并 version+1。
func TestSaveCampaignConfigDraft(t *testing.T) {
	db := testdb.Start(t)
	svc := newRegistryService(t, db, nil)
	c := seedCampaignRow(t, db, "draft_camp", campaign.TypeTask, campaign.StatusDraft, `{}`)
	got, err := svc.SaveCampaignConfig(context.Background(), c.ID, json.RawMessage(validTaskRule), nil)
	if err != nil {
		t.Fatalf("草稿保存规则失败: %v", err)
	}
	if got.Version <= c.Version {
		t.Fatalf("version 未增加: before=%d after=%d", c.Version, got.Version)
	}
}

// TestPublishCampaignAndInvalidateCache 发布应置 active、写 published_at、version+1，
// 并删除活动定义缓存。
func TestPublishCampaignAndInvalidateCache(t *testing.T) {
	db := testdb.Start(t)
	rdb := newMiniRedis(t)
	svc := newRegistryService(t, db, rdb)
	c := seedCampaignRow(t, db, "pub_camp", campaign.TypeTask, campaign.StatusPaused, validTaskRule)

	ctx := context.Background()
	cacheKey := "campaign:def:pub_camp"
	if err := rdb.Set(ctx, cacheKey, []byte(`{"id":1}`), 0).Err(); err != nil {
		t.Fatalf("预置缓存失败: %v", err)
	}

	got, err := svc.PublishCampaign(ctx, c.ID)
	if err != nil {
		t.Fatalf("发布失败: %v", err)
	}
	if got.Status != campaign.StatusActive {
		t.Fatalf("发布后状态 = %s, want active", got.Status)
	}
	if got.Version <= c.Version {
		t.Fatalf("发布后 version 未增加: before=%d after=%d", c.Version, got.Version)
	}
	n, _ := rdb.Exists(ctx, cacheKey).Result()
	if n != 0 {
		t.Fatalf("发布后活动定义缓存应被删除，实际仍存在")
	}
}

// TestPublishCampaignRejectsDirtyRule 现有 rule_config 非法时不允许发布。
func TestPublishCampaignRejectsDirtyRule(t *testing.T) {
	db := testdb.Start(t)
	svc := newRegistryService(t, db, nil)
	c := seedCampaignRow(t, db, "dirty_pub", campaign.TypeTask, campaign.StatusDraft, `{}`)
	if _, err := svc.PublishCampaign(context.Background(), c.ID); err == nil {
		t.Fatal("脏规则不应允许发布")
	}
}

// TestPreviewCampaignConfig 预览应返回归一化规则与预算估算且不落库。
func TestPreviewCampaignConfig(t *testing.T) {
	db := testdb.Start(t)
	svc := newRegistryService(t, db, nil)
	c := seedCampaignRow(t, db, "preview_camp", campaign.TypeTask, campaign.StatusDraft, `{}`)

	res, err := svc.PreviewCampaignConfig(context.Background(), c.ID,
		json.RawMessage(`{"metric":{"key":"read_seconds"},"cycle":{"kind":"daily"},`+
			`"tiers":[{"key":"t1","target":60,"reward":{"type":"bonus_coins","coins":10}},`+
			`{"key":"t2","target":120,"reward":{"type":"bonus_coins","coins":30}}]}`), nil)
	if err != nil {
		t.Fatalf("预览失败: %v", err)
	}
	if _, ok := res["rule_config"]; !ok {
		t.Fatal("预览缺少 rule_config")
	}
	estimate, ok := res["budget_estimate"].(map[string]any)
	if !ok {
		t.Fatalf("预览缺少 budget_estimate: %+v", res)
	}
	if fmt.Sprintf("%v", estimate["coins_per_user"]) != "40" {
		t.Fatalf("预算估算 coins_per_user = %v, want 40", estimate["coins_per_user"])
	}
	// 未写库：原 rule_config 仍为空。
	var cur campaign.Campaign
	if err := db.Where("id = ?", c.ID).Take(&cur).Error; err != nil {
		t.Fatalf("读取活动失败: %v", err)
	}
	if len(cur.RuleConfig) != 0 && string(cur.RuleConfig) != "{}" {
		t.Fatalf("预览不应写库，实际 rule_config=%s", string(cur.RuleConfig))
	}
}
