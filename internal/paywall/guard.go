package paywall

import (
	"context"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/wallet"
)

// Guard is the database-backed four-level paywall implementation.
// The resolver below contains the pure pricing rules; Guard owns hook
// dispatch, receipt lookups and persistence of new purchase receipts.
type Guard struct {
	db    *gorm.DB
	hooks contract.HookBus
}

// Options configures the core paywall guard.
type Options struct {
	DB    *gorm.DB
	Hooks contract.HookBus
}

// NewGuard constructs a database-backed paywall guard.
func NewGuard(opts Options) *Guard {
	return &Guard{db: opts.DB, hooks: opts.Hooks}
}

// Resolve applies the paywall levels in strict priority order.
func (g *Guard) Resolve(ctx context.Context, req CheckRequest) (*Decision, error) {
	filtered := req
	if g != nil && g.hooks != nil {
		out, err := g.hooks.ApplyFilters(ctx, "paywall.check_flash_free", req)
		if err != nil {
			return nil, fmt.Errorf("paywall flash-free filter: %w", err)
		}
		switch v := out.(type) {
		case CheckRequest:
			filtered = v
		case *CheckRequest:
			if v != nil {
				filtered = *v
			}
		case nil:
		default:
			return nil, fmt.Errorf("paywall flash-free filter returned %T, want paywall.CheckRequest or *paywall.CheckRequest", out)
		}
	}

	if filtered.FlashFreeHit {
		return &Decision{Allowed: true, UnlockReason: "flash_free"}, nil
	}

	hasFull, hasEpisode, err := g.receipts(ctx, filtered)
	if err != nil {
		return nil, err
	}
	decision := NewResolver(nil).Resolve(ctx,
		SeriesPolicy{
			MediaType: filtered.MediaType, SeriesID: filtered.SeriesID,
			IsVIPContract: filtered.IsVIPContract, PaywallMode: Mode(filtered.PaywallMode),
			FreeEpisodeCount: filtered.FreeEpisodeCount, VIPDiscountBP: filtered.VIPDiscountBP,
			BuyoutPriceCoins: filtered.BuyoutPriceCoins,
		},
		EpisodeTarget{
			EpisodeID: filtered.EpisodeID, EpisodeNo: filtered.EpisodeNo,
			AccessType: filtered.EpisodeAccessType, BasePriceCoins: filtered.EpisodeBaseCoins,
			IsAccessOverride: filtered.IsAccessOverride,
		},
		UserContext{
			UserID: filtered.UserID, IsVIP: filtered.IsVIP,
			HasBoughtEpisode: hasEpisode, HasBoughtFullBook: hasFull,
			AutoSubscribeOn: filtered.AutoSubscribeOn,
		})
	return &Decision{
		Allowed: decision.Allowed, UnlockReason: decision.UnlockReason,
		RequirePay: decision.RequirePay, OriginalCoins: decision.OriginalCoins,
		FinalCoins: decision.FinalCoins, BuyoutPriceCoins: decision.BuyoutPriceCoins,
		CanAutoSubscribe: decision.CanAutoSubscribe,
	}, nil
}

func (g *Guard) receipts(ctx context.Context, req CheckRequest) (hasFull, hasEpisode bool, err error) {
	if g == nil || g.db == nil || req.UserID <= 0 {
		return false, false, nil
	}
	media := strings.TrimSpace(strings.ToLower(req.MediaType))
	var n int64
	if err := g.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FROM media_full_buyouts
		WHERE user_id = ? AND media_type = ? AND series_id = ?`,
		req.UserID, media, req.SeriesID).Scan(&n).Error; err != nil {
		return false, false, fmt.Errorf("query full buyout receipt: %w", err)
	}
	hasFull = n > 0
	if req.EpisodeID <= 0 {
		return hasFull, false, nil
	}
	n = 0
	if err := g.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FROM media_episode_purchases
		WHERE user_id = ? AND media_type = ? AND series_id = ? AND episode_id = ?`,
		req.UserID, media, req.SeriesID, req.EpisodeID).Scan(&n).Error; err != nil {
		return hasFull, false, fmt.Errorf("query episode purchase receipt: %w", err)
	}
	return hasFull, n > 0, nil
}

// RecordPurchase stores a single generic episode or full-buyout receipt.
func (g *Guard) RecordPurchase(ctx context.Context, userID int64, mediaType string, seriesID, episodeID int64, isBuyout bool, res *wallet.ChargeResult) error {
	if g == nil || g.db == nil {
		return fmt.Errorf("paywall database unavailable")
	}
	if userID <= 0 || seriesID <= 0 || strings.TrimSpace(mediaType) == "" || res == nil || res.LedgerEntryID <= 0 {
		return fmt.Errorf("invalid purchase receipt")
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if isBuyout {
		return g.db.WithContext(ctx).Exec(`
			INSERT INTO media_full_buyouts
			(user_id, media_type, series_id, paid_coins_used, bonus_coins_used, ledger_entry_id)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (user_id, media_type, series_id) DO NOTHING`,
			userID, mediaType, seriesID, res.PaidCoinsUsed, res.BonusCoinsUsed, res.LedgerEntryID).Error
	}
	if episodeID <= 0 {
		return fmt.Errorf("episode_id must be positive for episode receipt")
	}
	return g.db.WithContext(ctx).Exec(`
		INSERT INTO media_episode_purchases
		(user_id, media_type, series_id, episode_id, paid_coins_used, bonus_coins_used, ledger_entry_id)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, media_type, episode_id) DO NOTHING`,
		userID, mediaType, seriesID, episodeID, res.PaidCoinsUsed, res.BonusCoinsUsed, res.LedgerEntryID).Error
}
