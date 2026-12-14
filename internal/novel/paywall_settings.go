package novel

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
)

// PaywallInput 是作品收费配置入参。
//
// 全部数值字段用指针：nil 表示「本次不修改」，0 是合法的业务取值
// （例如 VIPDiscountBP=0 代表 VIP 完全免费），两者不能用零值混为一谈。
//
// 刻意不含 is_vip_contract：签约状态由授权单派生，只由 internal/signing
// 回写，作者与后台都不能手工切换（否则可绕过签约直接开启收费）。
type PaywallInput struct {
	PaywallMode       string
	FreeChapterCount  *int
	PricePerThousand  *int64
	VIPDiscountBP     *int64
	BuyoutPriceCoins  *int64
	BatchDiscountJSON string // {"10":9000,"50":8500,"all":7500}
}

// 收费参数的业务边界。上限不是技术限制，而是防止误填（千字 9999 币
// 会把整本书定成无人购买的价格）；折扣基点 10000 已是原价上限。
const (
	maxFreeChapterCount = 100_000
	maxPricePerThousand = 1_000
	maxVIPDiscountBP    = 10_000
	minBatchDiscountBP  = 1
	maxBatchDiscountBP  = 9_999
)

// paywallPatch 是校验并夹取后的收费配置，只含调用方显式提供的字段。
type paywallPatch struct {
	PaywallMode       string
	FreeChapterCount  *int
	PricePerThousand  *int64
	VIPDiscountBP     *int64
	BuyoutPriceCoins  *int64
	BatchDiscountJSON string
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// normalizePaywallInput 校验收费配置并夹取数值边界。
//
// 模式非法直接拒绝（枚举写错无法安全猜测意图）；数值越界则夹取而不是报错——
// 作者可能从旧表单带来历史值，夹取让配置仍然可保存，同时不会产生极端定价。
func normalizePaywallInput(in PaywallInput) (paywallPatch, error) {
	out := paywallPatch{}

	mode := strings.TrimSpace(in.PaywallMode)
	if mode != "" {
		if !paywall.ValidMode(paywall.Mode(mode)) {
			return paywallPatch{}, httpx.BadRequest("invalid_paywall_mode", "收费模式无效")
		}
		out.PaywallMode = mode
	}

	if in.FreeChapterCount != nil {
		v := clampInt64(int64(*in.FreeChapterCount), 0, maxFreeChapterCount)
		n := int(v)
		out.FreeChapterCount = &n
	}
	if in.PricePerThousand != nil {
		v := clampInt64(*in.PricePerThousand, 0, maxPricePerThousand)
		out.PricePerThousand = &v
	}
	if in.VIPDiscountBP != nil {
		v := clampInt64(*in.VIPDiscountBP, 0, maxVIPDiscountBP)
		out.VIPDiscountBP = &v
	}
	if in.BuyoutPriceCoins != nil {
		v := *in.BuyoutPriceCoins
		if v < 0 {
			v = 0
		}
		out.BuyoutPriceCoins = &v
	}

	raw := strings.TrimSpace(in.BatchDiscountJSON)
	if raw != "" {
		// 只接受「数字对象」。用 int64 解码顺带拒绝小数、字符串与嵌套结构，
		// 避免脏数据落库后 ParseBatchDiscount 静默回落到默认折扣。
		var m map[string]int64
		if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
			return paywallPatch{}, httpx.BadRequest("invalid_batch_discount", "批量折扣必须为 1-9999 的基点")
		}
		for _, v := range m {
			if v < minBatchDiscountBP || v > maxBatchDiscountBP {
				return paywallPatch{}, httpx.BadRequest("invalid_batch_discount", "批量折扣必须为 1-9999 的基点")
			}
		}
		out.BatchDiscountJSON = raw
	}
	return out, nil
}

// UpdatePaywallSettings 更新收费配置并立即重算整本书的章节定价。
//
// 配置更新与批量重算必须同事务：否则中途失败会留下「作品策略已变、
// 章节价格还是旧的」的不一致状态，读者按旧价购买会直接引发退款纠纷。
func (s *Service) UpdatePaywallSettings(ctx context.Context, bookID, authorID int64, in PaywallInput) (*NovelBook, int, error) {
	patch, err := normalizePaywallInput(in)
	if err != nil {
		return nil, 0, err
	}

	affected := 0
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var book NovelBook
		if err := tx.Raw(
			`SELECT * FROM novel_books WHERE id = ? AND author_id = ? AND deleted_at IS NULL FOR UPDATE`,
			bookID, authorID).Scan(&book).Error; err != nil {
			return err
		}
		if book.ID == 0 {
			return httpx.NotFound("作品不存在")
		}

		u := newUpdate()
		if patch.PaywallMode != "" {
			u.set("paywall_mode", patch.PaywallMode)
		}
		if patch.FreeChapterCount != nil {
			u.set("free_chapter_count", *patch.FreeChapterCount)
		}
		if patch.PricePerThousand != nil {
			u.set("price_per_thousand", *patch.PricePerThousand)
		}
		if patch.VIPDiscountBP != nil {
			u.set("vip_discount_bp", *patch.VIPDiscountBP)
		}
		if patch.BuyoutPriceCoins != nil {
			u.set("buyout_price_coins", *patch.BuyoutPriceCoins)
		}
		if patch.BatchDiscountJSON != "" {
			// 显式 ::jsonb，避免参数被推断成 text 后依赖隐式赋值转换。
			u.set("batch_discount_json", gorm.Expr("?::jsonb", patch.BatchDiscountJSON))
		}

		if !u.empty() {
			sql, args := u.build()
			args = append(args, book.ID)
			if err := tx.Exec(`UPDATE novel_books SET `+sql+` WHERE id = ?`, args...).Error; err != nil {
				return err
			}
		}

		n, err := recalcPaywallTx(tx, &book)
		if err != nil {
			return err
		}
		affected = n
		return nil
	})
	if err != nil {
		return nil, 0, err
	}

	fresh, err := s.GetBook(ctx, bookID)
	if err != nil {
		return nil, 0, err
	}
	return fresh, affected, nil
}

// BatchRecalculatePaywall 按当前作品策略重算全部章节定价（后台/运维入口）。
func (s *Service) BatchRecalculatePaywall(ctx context.Context, bookID int64) (int, error) {
	affected := 0
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var book NovelBook
		if err := tx.Raw(
			`SELECT * FROM novel_books WHERE id = ? AND deleted_at IS NULL FOR UPDATE`,
			bookID).Scan(&book).Error; err != nil {
			return err
		}
		if book.ID == 0 {
			return httpx.NotFound("作品不存在")
		}
		n, err := recalcPaywallTx(tx, &book)
		if err != nil {
			return err
		}
		affected = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	return affected, nil
}

// RecalculatePaywallForAuthor 是作者侧入口：先校验归属再重算。
func (s *Service) RecalculatePaywallForAuthor(ctx context.Context, bookID, authorID int64) (int, error) {
	affected := 0
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var book NovelBook
		if err := tx.Raw(
			`SELECT * FROM novel_books WHERE id = ? AND author_id = ? AND deleted_at IS NULL FOR UPDATE`,
			bookID, authorID).Scan(&book).Error; err != nil {
			return err
		}
		if book.ID == 0 {
			return httpx.NotFound("作品不存在")
		}
		n, err := recalcPaywallTx(tx, &book)
		if err != nil {
			return err
		}
		affected = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	return affected, nil
}

// recalcPaywallTx 是批量重算的事务体。
//
// 先在事务内重读作品行（调用方刚更新过），保证使用的是最新策略；再一次性
// 读入章节定价输入，用 paywall 的纯规则算出目标值，最后一条 unnest UPDATE
// 落库。整本重算只产生两次往返，章节再多也不会退化成 N 次 UPDATE。
func recalcPaywallTx(tx *gorm.DB, book *NovelBook) (int, error) {
	var fresh NovelBook
	if err := tx.Raw(
		`SELECT * FROM novel_books WHERE id = ? AND deleted_at IS NULL`, book.ID).Scan(&fresh).Error; err != nil {
		return 0, err
	}
	if fresh.ID == 0 {
		return 0, httpx.NotFound("作品不存在")
	}

	var rows []struct {
		ID               int64  `gorm:"column:id"`
		ChapterNo        int    `gorm:"column:chapter_no"`
		WordCount        int    `gorm:"column:word_count"`
		AccessType       string `gorm:"column:access_type"`
		PriceCoins       int64  `gorm:"column:price_coins"`
		IsAccessOverride bool   `gorm:"column:is_access_override"`
	}
	if err := tx.Raw(`
		SELECT id, chapter_no, word_count, access_type, price_coins, is_access_override
		FROM novel_chapters WHERE book_id = ? ORDER BY chapter_no ASC`,
		fresh.ID).Scan(&rows).Error; err != nil {
		return 0, err
	}

	refs := make([]paywall.ChapterRef, 0, len(rows))
	for _, r := range rows {
		refs = append(refs, paywall.ChapterRef{
			ID: r.ID, No: r.ChapterNo, WordCount: r.WordCount,
			AccessType: r.AccessType, PriceCoins: r.PriceCoins,
			IsAccessOverride: r.IsAccessOverride,
		})
	}
	plan := paywall.PlanBatchRecalculate(seriesPolicyOf(&fresh), refs)

	ids := make([]int64, 0, len(plan))
	types := make([]string, 0, len(plan))
	prices := make([]int64, 0, len(plan))
	for _, p := range plan {
		if p.Skip {
			continue
		}
		ids = append(ids, p.ID)
		types = append(types, p.AccessType)
		prices = append(prices, p.PriceCoins)
	}
	if len(ids) == 0 {
		return 0, nil
	}

	// 用 pgtype.Array 绑定数组：GORM 会把普通切片展开成 (?,?,?)，而 unnest
	// 需要的是单个数组参数。is_access_override 条件在 SQL 层再兜一次底，
	// 防止并发修改下的竞态覆盖作者手动特例。
	res := tx.Exec(`
		UPDATE novel_chapters AS c
		SET access_type = v.access_type, price_coins = v.price_coins
		FROM unnest(?::bigint[], ?::text[], ?::bigint[]) AS v(id, access_type, price_coins)
		WHERE c.id = v.id AND c.book_id = ? AND c.is_access_override = FALSE`,
		int64Array(ids), textArray(types), int64Array(prices), fresh.ID)
	if res.Error != nil {
		return 0, res.Error
	}
	return int(res.RowsAffected), nil
}

// int64Array / textArray 构造带维度信息的 PG 数组参数。
func int64Array(v []int64) pgtype.Array[int64] {
	return pgtype.Array[int64]{
		Elements: v,
		Dims:     []pgtype.ArrayDimension{{Length: int32(len(v)), LowerBound: 1}},
		Valid:    true,
	}
}

func textArray(v []string) pgtype.Array[string] {
	return pgtype.Array[string]{
		Elements: v,
		Dims:     []pgtype.ArrayDimension{{Length: int32(len(v)), LowerBound: 1}},
		Valid:    true,
	}
}
