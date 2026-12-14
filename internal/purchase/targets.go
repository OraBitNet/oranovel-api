package purchase

import (
	"context"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/paywall"
)

// targetNovel 处理小说单章购买。
var targetNovel = target{
	loadSeries: func(ctx context.Context, tx *gorm.DB, _ string, seriesID int64) (*seriesPolicy, error) {
		var row struct {
			AuthorID         int64  `gorm:"column:author_id"`
			IsVIPContract    bool   `gorm:"column:is_vip_contract"`
			PaywallMode      string `gorm:"column:paywall_mode"`
			FreeChapterCount int    `gorm:"column:free_chapter_count"`
			VIPDiscountBP    int64  `gorm:"column:vip_discount_bp"`
			BuyoutPriceCoins int64  `gorm:"column:buyout_price_coins"`
		}
		res := tx.WithContext(ctx).Raw(`
			SELECT author_id, is_vip_contract, paywall_mode, free_chapter_count,
			       vip_discount_bp, buyout_price_coins
			FROM novel_books WHERE id = ?`, seriesID).Scan(&row)
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected == 0 {
			return nil, nil
		}
		return &seriesPolicy{
			authorID: row.AuthorID,
			policy: paywall.SeriesPolicy{
				MediaType: MediaNovel, SeriesID: seriesID,
				IsVIPContract: row.IsVIPContract, PaywallMode: paywall.Mode(row.PaywallMode),
				FreeEpisodeCount: row.FreeChapterCount, VIPDiscountBP: row.VIPDiscountBP,
				BuyoutPriceCoins: row.BuyoutPriceCoins,
			},
		}, nil
	},
	loadEpisode: func(ctx context.Context, tx *gorm.DB, _ string, episodeID int64) (*episodeRow, error) {
		var row episodeRow
		res := tx.WithContext(ctx).Raw(`
			SELECT id, book_id AS series_id, chapter_no AS episode_no,
			       access_type, price_coins, is_access_override
			FROM novel_chapters WHERE id = ?`, episodeID).Scan(&row)
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected == 0 {
			return nil, nil
		}
		return &row, nil
	},
	receiptTable:  "media_episode_purchases",
	episodeColumn: "episode_id",
}

// seriesTarget 按媒体类型取作品策略加载器（买断用）。
func seriesTarget(mediaType string) target {
	return targetNovel
}
