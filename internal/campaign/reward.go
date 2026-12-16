package campaign

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/ident"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
)

// RewardSpec 是奖励的声明式配置。
type RewardSpec struct {
	Type       string          `json:"type"`
	Coins      int64           `json:"coins,omitempty"`
	ExpireDays int             `json:"expire_days,omitempty"`
	Quota      int             `json:"quota,omitempty"`
	TemplateID int64           `json:"template_id,omitempty"`
	Params     json.RawMessage `json:"params,omitempty"`
}

// RewardHandler 是奖励发放处理器。所有发放必须幂等。
type RewardHandler interface {
	// Type 返回奖励类型的稳定标识。
	Type() string
	// Validate 校验奖励配置。
	Validate(spec RewardSpec) error
	// Grant 发放奖励，返回发放凭证（grantRef）。
	Grant(ctx context.Context, env *Env, claim *Claim, spec RewardSpec) (grantRef string, err error)
}

// RewardRegistry 是奖励处理器注册表，并发安全。
type RewardRegistry struct {
	mu       sync.RWMutex
	handlers map[string]RewardHandler
}

// NewRewardRegistry 构造奖励注册表；ledger 非 nil 时自动注册 bonus_coins 处理器。
func NewRewardRegistry(ledgerSvc *ledger.Service) *RewardRegistry {
	r := &RewardRegistry{handlers: make(map[string]RewardHandler)}
	if ledgerSvc != nil {
		r.Register(&BonusCoinsHandler{})
	}
	return r
}

// Register 注册奖励处理器；重复注册或 Type 为空 panic。
func (r *RewardRegistry) Register(h RewardHandler) {
	if h == nil {
		panic("campaign: 注册的奖励处理器不能为 nil")
	}
	typ := h.Type()
	if typ == "" {
		panic("campaign: 奖励处理器 Type 不能为空")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.handlers[typ]; exists {
		panic(fmt.Sprintf("campaign: 奖励处理器 %q 重复注册", typ))
	}
	r.handlers[typ] = h
}

// Resolve 按类型查找奖励处理器。
func (r *RewardRegistry) Resolve(typ string) (RewardHandler, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	h, ok := r.handlers[typ]
	return h, ok
}

// Validate 用对应处理器校验奖励配置。
func (r *RewardRegistry) Validate(spec RewardSpec) error {
	h, ok := r.Resolve(spec.Type)
	if !ok {
		return fmt.Errorf("未知的奖励类型: %s", spec.Type)
	}
	return h.Validate(spec)
}

// Grant 用对应处理器发放奖励。
func (r *RewardRegistry) Grant(ctx context.Context, env *Env, claim *Claim, spec RewardSpec) (string, error) {
	h, ok := r.Resolve(spec.Type)
	if !ok {
		return "", fmt.Errorf("未知的奖励类型: %s", spec.Type)
	}
	return h.Grant(ctx, env, claim, spec)
}

// List 返回全部奖励处理器（按 Type 升序）。
func (r *RewardRegistry) List() []RewardHandler {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]RewardHandler, 0, len(r.handlers))
	for _, h := range r.handlers {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Type() < out[j].Type() })
	return out
}

// defaultRewardExpireDays 是赠币默认到期天数。
const defaultRewardExpireDays = 7

// BonusCoinsHandler 发放赠币，复用 ledger.GrantBonusCoins。
type BonusCoinsHandler struct{}

// Type 返回奖励类型标识。
func (h *BonusCoinsHandler) Type() string { return "bonus_coins" }

// Validate 要求赠币数为正。
func (h *BonusCoinsHandler) Validate(spec RewardSpec) error {
	if spec.Coins <= 0 {
		return fmt.Errorf("bonus_coins 奖励的 coins 必须为正")
	}
	return nil
}

// Grant 发放赠币。
//
// 幂等键沿用 (活动, 用户, 档位, 周期) 派生，与 claim.go 的 grantBonus 保持一致，
// 因此「领取补偿」与「正常领取」命中同一批次，绝不重复发币。
func (h *BonusCoinsHandler) Grant(ctx context.Context, env *Env, claim *Claim, spec RewardSpec) (string, error) {
	if env == nil || env.Ledger == nil {
		return "", fmt.Errorf("账本服务未装配")
	}
	if claim == nil {
		return "", fmt.Errorf("领取记录为空")
	}
	expireDays := spec.ExpireDays
	if expireDays <= 0 {
		expireDays = defaultRewardExpireDays
	}
	now := time.Now().UTC()
	if env.Now != nil {
		now = env.Now().UTC()
	}
	opKey := ident.Deterministic("campaign-claim",
		fmt.Sprintf("%d", claim.CampaignID),
		fmt.Sprintf("%d", claim.UserID),
		claim.TierKey, claim.CycleKey)
	res, err := env.Ledger.GrantBonusCoins(ctx, &ledger.GrantBonusRequest{
		UserID:           claim.UserID,
		SourceOpKey:      opKey,
		InitialCoins:     spec.Coins,
		ExpiresAt:        now.AddDate(0, 0, expireDays),
		SourceCampaignID: claim.CampaignID,
		ActorUserID:      claim.UserID,
		Metadata: map[string]any{
			"campaign_id": claim.CampaignID,
			"tier_key":    claim.TierKey,
			"cycle_key":   claim.CycleKey,
		},
	}, ledger.Options{})
	if err != nil {
		return "", err
	}
	return res.SourceOpKey, nil
}
