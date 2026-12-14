package paywall

import (
	"context"
	"testing"
)

type guardHookBus struct {
	apply func(any) (any, error)
}

func (b guardHookBus) OnFilter(string, int, func(context.Context, any) (any, error)) {}
func (b guardHookBus) ApplyFilters(_ context.Context, _ string, payload any) (any, error) {
	if b.apply == nil {
		return payload, nil
	}
	return b.apply(payload)
}
func (guardHookBus) OnAction(string, func(context.Context, any) error) {}
func (guardHookBus) PublishAction(context.Context, string, any) error  { return nil }

func TestGuardResolveFlashFreeFilterHasPriority(t *testing.T) {
	g := NewGuard(Options{Hooks: guardHookBus{apply: func(v any) (any, error) {
		req := v.(CheckRequest)
		req.FlashFreeHit = true
		return req, nil
	}}})
	decision, err := g.Resolve(context.Background(), CheckRequest{
		UserID: 1, MediaType: "novel", SeriesID: 10, EpisodeID: 20,
		PaywallMode: string(ModeBuyout), BuyoutPriceCoins: 999,
	})
	if err != nil || decision == nil || !decision.Allowed || decision.UnlockReason != "flash_free" {
		t.Fatalf("flash-free decision = %#v, err=%v", decision, err)
	}
}

func TestGuardResolveVIPDiscountAndAutoSubscribe(t *testing.T) {
	g := NewGuard(Options{})
	decision, err := g.Resolve(context.Background(), CheckRequest{
		UserID: 1, MediaType: "novel", SeriesID: 10, EpisodeID: 20,
		EpisodeNo: 21, IsVIPContract: true, PaywallMode: string(ModeFreeNThenVIP),
		FreeEpisodeCount: 20, VIPDiscountBP: 8000, EpisodeAccessType: AccessPaid,
		EpisodeBaseCoins: 100, IsVIP: true, AutoSubscribeOn: true,
	})
	if err != nil || decision == nil {
		t.Fatalf("decision = %#v, err=%v", decision, err)
	}
	if decision.Allowed || decision.FinalCoins != 80 || !decision.RequirePay || !decision.CanAutoSubscribe {
		t.Fatalf("VIP decision = %#v", decision)
	}
}
