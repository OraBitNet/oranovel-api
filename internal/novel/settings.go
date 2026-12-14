package novel

import (
	"context"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/schema"
)

// SettingsDomain 返回小说模块的后台设置域。
//
// 目前只有「作品删除」一节：冷却时长、到期是自动删除还是人工审核、
// 以及永久删除时清理哪些内容。财务流水永远保留，因此不放进可配置项。
func SettingsDomain() *schema.Domain {
	i64 := func(v int64) *int64 { return &v }
	return &schema.Domain{
		Key:   "novel",
		Title: "小说",
		Sections: map[string]*schema.Section{
			"delete-policy": {
				Key: "delete-policy", Title: "作品删除", Version: "1.0.0",
				Groups: []schema.Group{
					{
						Key: "policy", Title: "冷却与到期处理",
						Desc: "作者提交删除申请后先进入冷却冻结期，期间可以随时撤销。",
						Fields: []schema.Field{
							{
								Key: "mode", Label: "到期处理", Type: "select", Default: "manual_review",
								Options: []schema.Option{
									{Label: "人工审核（到期后进入审核队列）", Value: "manual_review"},
									{Label: "自动删除（到期后直接清理）", Value: "auto"},
								},
								Help: "人工审核更稳；自动删除省事，但一旦清理不可恢复。",
							},
							{
								Key: "cooldown_days", Label: "冷却时长（天）", Type: "number",
								Default: int64(14), Min: i64(0), Max: i64(90),
								Help: "只影响新提交的申请：到期时刻在申请当时固化。",
							},
						},
					},
					{
						Key: "purge", Title: "永久删除时清理",
						Desc: "购买凭证、账本分录、书架与收益流水永远保留，用于对账与退款。",
						Fields: []schema.Field{
							{Key: "purge_chapters", Label: "清空章节正文", Type: "switch", Default: true},
							{Key: "purge_comments", Label: "删除段评与书评", Type: "switch", Default: true},
							{Key: "purge_reads", Label: "删除阅读记录", Type: "switch", Default: false,
								Help: "关闭后保留阅读记录，便于纠纷核查。"},
						},
					},
				},
			},
		},
	}
}

// deletePolicyOf 从设置门面读取删除策略；门面为 nil 时用默认值（14 天 + 人工审核）。
//
// 放在领域层而不是 site 层：后台任务没有请求上下文，也要读同一份配置。
type PolicyReader func(ctx context.Context, domain, section, key string, fallback any) any

// DeletePolicyFrom 读取删除策略。
func DeletePolicyFrom(ctx context.Context, get PolicyReader) DeletePolicy {
	policy := DeletePolicy{
		ManualReview: true,
		Cooldown:     14 * 24 * time.Hour,
		Purge:        PurgeOptions{Chapters: true, Comments: true},
	}
	if get == nil {
		return policy
	}
	mode := get(ctx, "novel", "delete-policy", "mode", "manual_review")
	policy.ManualReview = mode != "auto"
	days := settingInt(get(ctx, "novel", "delete-policy", "cooldown_days", 14), 14)
	if days < 0 {
		days = 0
	}
	policy.Cooldown = time.Duration(days) * 24 * time.Hour
	policy.Purge.Chapters = settingBool(get(ctx, "novel", "delete-policy", "purge_chapters", true), true)
	policy.Purge.Comments = settingBool(get(ctx, "novel", "delete-policy", "purge_comments", true), true)
	policy.Purge.Reads = settingBool(get(ctx, "novel", "delete-policy", "purge_reads", false), false)
	return policy
}
