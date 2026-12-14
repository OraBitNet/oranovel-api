// Package purchase 实现全品类内容的双轨货币购买落库。
//
// 本文件是阶段 5 增加的「批量章节解锁」：它在 Service 已有的
// resolver → ledger.ConsumeDualCurrency → 凭证落库 三段式上加了一层批量语义——
// 一次扣款、一笔账本交易，对应 N 张 media_episode_purchases 凭证。
//
// 为什么不逐章各扣一次：N 次消费就是 N 个 operation_key，中途失败会留下
// 「扣了 3 章的钱只拿到 2 章权益」的半成品。一次扣款 + 事务内批量插凭证
// 保证要么全成、要么全滚。
package purchase

import (
	"context"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
	"git.orabit.net/orabit/oranovel-api/internal/vip"
)

// BatchRequest 是一次批量章节解锁请求。
//
// AfterNo 是读者当前所在章（0 表示从头开始），Scope 决定取「后 10 章 / 后 50 章 /
// 剩余全部」。OperationKey 由调用方生成；同一批章节重复提交必须用同一个键。
type BatchRequest struct {
	UserID       int64
	OperationKey string
	SeriesID     int64
	AfterNo      int
	Scope        string
}

// BuyBatch 批量解锁小说章节。
//
// 流程与 buyEpisodeLike 完全同构，只是把「一个章节」换成「一组章节」：
//  1. 读作品策略 + 全部章节 + 已购集合，用 paywall.QuoteBatchUnlock 报价；
//  2. 没有可解锁的章节直接返回放行（幂等友好，不报错）；
//  3. 一次 ConsumeDualCurrency，Guard 复查已购、Mutation 批量插凭证。
func (s *Service) BuyBatch(ctx context.Context, req BatchRequest) (*Receipt, error) {
	if s.db == nil || s.led == nil || s.resolver == nil {
		return nil, httpx.Internal("购买服务未装配")
	}
	if req.UserID <= 0 {
		return nil, httpx.Unauthorized("请先登录后再购买")
	}
	if req.OperationKey == "" {
		return nil, httpx.BadRequest("invalid_operation_key", "缺少幂等键")
	}
	if req.SeriesID <= 0 {
		return nil, httpx.BadRequest("invalid_series", "作品无效")
	}
	if !paywall.ValidScope(req.Scope) {
		return nil, httpx.BadRequest("invalid_scope", "批量解锁范围无效")
	}

	series, err := targetNovel.loadSeries(ctx, s.db.WithContext(ctx), MediaNovel, req.SeriesID)
	if err != nil {
		return nil, err
	}
	if series == nil {
		return nil, httpx.NotFound("作品不存在")
	}
	// 买断模式没有「按章卖」的语义：整本价 ≠ 单章价，必须引导到全本买断。
	if series.policy.PaywallMode == paywall.ModeBuyout {
		return nil, httpx.BadRequest("buyout_required", "该作品需整本买断")
	}

	chapters, err := s.loadNovelChapters(ctx, req.SeriesID)
	if err != nil {
		return nil, err
	}
	purchased, err := s.purchasedChapters(ctx, req.UserID, req.SeriesID)
	if err != nil {
		return nil, err
	}
	hasBuyout, err := s.hasBuyout(ctx, req.UserID, MediaNovel, req.SeriesID)
	if err != nil {
		return nil, err
	}
	user := paywall.UserContext{
		UserID: req.UserID, IsVIP: vip.Level(ctx, s.db, req.UserID) > 0,
		HasBoughtFullBook: hasBuyout,
	}

	disc := paywall.DefaultBatchDiscount
	if raw, derr := s.loadBatchDiscountJSON(ctx, req.SeriesID); derr == nil && len(raw) > 0 {
		disc = paywall.ParseBatchDiscount(raw)
	}

	quote := paywall.QuoteBatchUnlock(ctx, s.resolver.FlashFree(), series.policy, chapters, purchased,
		req.AfterNo, req.Scope, disc, user)
	if quote.Empty() {
		// 已全部拥有或无需付费：返回放行，不产生账本分录。
		return &Receipt{
			Kind: KindBatch, MediaType: MediaNovel, SeriesID: req.SeriesID,
			Unlocked: true, UnlockReason: "nothing_to_unlock",
		}, nil
	}
	if quote.FinalCoins <= 0 {
		return nil, httpx.BadRequest("invalid_price", "批量解锁价格未配置")
	}

	shareBP := int(s.share(ctx, series.authorID, req.SeriesID))
	ids := quote.ChapterIDs
	res, err := s.led.ConsumeDualCurrency(ctx, &ledger.DualConsumeRequest{
		OperationKey:  req.OperationKey,
		UserID:        req.UserID,
		AmountMinor:   quote.FinalCoins,
		AuthorID:      series.authorID,
		AuthorShareBP: shareBP,
		Reason:        "novel_batch_unlock",
		RefType:       "novel_batch",
		RefKey:        itoa64(req.SeriesID),
		ActorUserID:   req.UserID,
		Metadata: map[string]any{
			"media_type": MediaNovel, "series_id": req.SeriesID,
			"scope": req.Scope, "discount_bp": quote.DiscountBP,
			"original_coins": quote.OriginalCoins,
		},
	}, ledger.Options{
		Guard: func(ctx context.Context, tx *gorm.DB, _ map[int64]map[string]int64) error {
			// 快速失败：报价与下单之间若有章节被别的请求（或另一个标签页）买走，
			// 重算一次集合差异并拒绝，让前端重新报价，而不是按旧价多扣。
			var owned int64
			if err := tx.WithContext(ctx).Raw(
				`SELECT COUNT(*) FROM media_episode_purchases WHERE user_id = ? AND media_type = 'novel' AND episode_id = ANY(?)`,
				req.UserID, ids).Scan(&owned).Error; err != nil {
				return err
			}
			if owned > 0 {
				return httpx.Conflict("already_purchased", "部分章节已购买，请刷新后重试")
			}
			return nil
		},
		Mutation: func(_ context.Context, tx *gorm.DB, r *ledger.Result) error {
			return insertNovelBatchReceipts(tx, req.UserID, req.SeriesID, ids, r)
		},
	})
	if err != nil {
		return nil, err
	}

	// 批量解锁同样计入畅销榜：本次实际扣款（含真金与赠币拆分）已由账本给出。
	var authorID int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT author_id FROM novel_books WHERE id = ?`, req.SeriesID).Scan(&authorID).Error; err != nil {
		s.log.Warn("读取批量解锁作者失败（不影响购买）", "book_id", req.SeriesID, "err", err)
	}
	s.recordBoard(ctx, Request{
		UserID: req.UserID, Kind: KindBatch, MediaType: MediaNovel, SeriesID: req.SeriesID,
	}, res, authorID)

	receipt := receiptFromDual(Request{
		Kind: KindBatch, MediaType: MediaNovel, SeriesID: req.SeriesID,
	}, res, req.SeriesID, 0)
	receipt.ChapterIDs = ids
	receipt.OriginalCoins = quote.OriginalCoins
	receipt.DiscountBP = quote.DiscountBP
	return receipt, nil
}

// loadNovelChapters 读取一本小说全部已发布章节，转成 paywall 的定价输入。
//
// 只取已发布章节：草稿与待发布章节对读者不存在，不能被「批量解锁」买走。
func (s *Service) loadNovelChapters(ctx context.Context, bookID int64) ([]paywall.ChapterRef, error) {
	var rows []struct {
		ID               int64  `gorm:"column:id"`
		ChapterNo        int    `gorm:"column:chapter_no"`
		WordCount        int    `gorm:"column:word_count"`
		AccessType       string `gorm:"column:access_type"`
		PriceCoins       int64  `gorm:"column:price_coins"`
		IsAccessOverride bool   `gorm:"column:is_access_override"`
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT id, chapter_no, word_count, access_type, price_coins, is_access_override
		FROM novel_chapters WHERE book_id = ? AND status = 'published'
		ORDER BY chapter_no ASC`, bookID).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]paywall.ChapterRef, 0, len(rows))
	for _, r := range rows {
		out = append(out, paywall.ChapterRef{
			ID: r.ID, No: r.ChapterNo, WordCount: r.WordCount,
			AccessType: r.AccessType, PriceCoins: r.PriceCoins,
			IsAccessOverride: r.IsAccessOverride,
		})
	}
	return out, nil
}

// purchasedChapters 返回该用户已购买的章节 id 集合。
func (s *Service) purchasedChapters(ctx context.Context, userID, bookID int64) (map[int64]bool, error) {
	var ids []int64
	err := s.db.WithContext(ctx).Raw(
		`SELECT episode_id FROM media_episode_purchases WHERE user_id = ? AND media_type = 'novel' AND series_id = ?`,
		userID, bookID).Scan(&ids).Error
	if err != nil {
		return nil, err
	}
	out := make(map[int64]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// loadBatchDiscountJSON 读取作品的批量折扣配置。
func (s *Service) loadBatchDiscountJSON(ctx context.Context, bookID int64) ([]byte, error) {
	var raw []byte
	err := s.db.WithContext(ctx).Raw(
		`SELECT batch_discount_json FROM novel_books WHERE id = ? AND deleted_at IS NULL`, bookID).Scan(&raw).Error
	return raw, err
}

// insertNovelBatchReceipts 在账本事务内批量写购买凭证。
//
// 拆分口径与单章购买完全一致：paid_coins_used / bonus_coins_used 取本次分录的
// 实际扣款拆分（同一笔交易，所有凭证共享同一组数值与同一个 ledger_entry_id）。
// 读者看到的「这一章花了多少钱」在批量场景下没有意义，凭证主要用于判权。
func insertNovelBatchReceipts(tx *gorm.DB, userID, bookID int64, chapterIDs []int64, r *ledger.Result) error {
	if len(chapterIDs) == 0 {
		return nil
	}
	entryID := firstDebitEntryID(r)
	paid := res2Paid(r)
	bonus := res2Bonus(r)
	now := time.Now().UTC()
	rows := make([][]any, 0, len(chapterIDs))
	for _, cid := range chapterIDs {
		rows = append(rows, []any{userID, MediaNovel, bookID, cid, paid, bonus, entryID, now})
	}
	// 一条语句插全部行；ON CONFLICT DO NOTHING 只用于「同一用户同一章重复」这一种
	// 情况——正常情况下 Guard 已经挡掉了，这里是唯一约束的兜底语义说明。
	// 注意：真出现冲突时我们**希望**整个事务回滚（避免扣钱不给权益），
	// 因此这里刻意不加 ON CONFLICT。
	return tx.Exec(
		`INSERT INTO media_episode_purchases
		   (user_id, media_type, series_id, episode_id, paid_coins_used, bonus_coins_used, ledger_entry_id, created_at)
		 VALUES `+batchPlaceholders(len(rows), 8),
		flattenRows(rows)...).Error
}

// batchPlaceholders 生成 "($1,$2,...),($1,$2,...)" 风格的占位符串。
//
// GORM 的 ? 占位符由驱动按参数顺序替换，因此这里统一用 ? 即可。
func batchPlaceholders(rows, cols int) string {
	out := make([]byte, 0, rows*(cols*2+3))
	for i := 0; i < rows; i++ {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, '(')
		for j := 0; j < cols; j++ {
			if j > 0 {
				out = append(out, ',')
			}
			out = append(out, '?')
		}
		out = append(out, ')')
	}
	return string(out)
}

func flattenRows(rows [][]any) []any {
	out := make([]any, 0, len(rows)*7)
	for _, r := range rows {
		out = append(out, r...)
	}
	return out
}
