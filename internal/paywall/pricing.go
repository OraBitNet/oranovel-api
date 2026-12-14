package paywall

// 本文件是「一键批量重算」的纯规则：不碰数据库、不碰网络，只把
// (作品策略, 章节列表) 映射成目标 access_type / price_coins。
//
// 之所以要把规则抽出来，是因为它同时被三处使用：创作者工作台、Vue 后台、
// Asynq 任务，任何一处的行为漂移都是定价事故；纯函数让它们共享同一份语义，
// 也让 `go test ./internal/paywall/...` 无需数据库即可验证。

// MinChargeableWords 是「可收费」的最低字数。低于它的章节（请假条、通告、
// 上架感言）一律免费，避免按字计费出现 0 币或 1 币的荒谬定价。
const MinChargeableWords = 300

// ChapterRef 是重算时的章节输入。只带定价需要的列，避免把正文读进内存。
type ChapterRef struct {
	ID               int64
	No               int
	WordCount        int
	AccessType       string
	PriceCoins       int64
	IsAccessOverride bool
}

// ChapterPricing 是重算后单个章节的目标状态。
//
// Skip=true 表示该章节不参与本次重算（当前是 is_access_override 的手动特例，
// 或作品处于 manual 模式），调用方必须原样保留其现有 access_type / price_coins。
type ChapterPricing struct {
	ID         int64
	AccessType string
	PriceCoins int64
	Skip       bool
}

// ChapterPrice 按千字价计算单章价格：ceil(words * pricePerThousand / 1000)。
//
// 向上取整而不是向下：读者看的是「千字 N 币」的报价，2 千字章节按 5 币/千字
// 应收 10 币；1500 字应收 8 币（7.5 向上），向下会让作者长期少收。
// 非零字数至少 1 币，避免出现「标价 0 的付费章」。
func ChapterPrice(words int, pricePerThousand int64) int64 {
	if words <= 0 || pricePerThousand <= 0 {
		return 0
	}
	price := (int64(words)*pricePerThousand + 999) / 1000
	if price < 1 {
		price = 1
	}
	return price
}

// PlanBatchRecalculate 计算整本书的目标定价计划。
//
// 规则（与 CLAUDE.md §三 的四级付费墙一致，L1/L2 属于读者维度、不落库，故这里
// 只推导作品策略层）：
//   - is_access_override = true 的章节 → Skip（作者手动特例永不被批量抹平）；
//   - paywall_mode = manual → 全书 Skip（纯手动模式不接受批量重算）；
//   - 未签约 / free_all → 全书 free；
//   - chapter_no <= free_chapter_count → free；
//   - word_count < MinChargeableWords → free（通告章）；
//   - 其余：free_n_then_vip → vip，其他 → paid，价格按 ChapterPrice。
func PlanBatchRecalculate(series SeriesPolicy, chapters []ChapterRef) []ChapterPricing {
	out := make([]ChapterPricing, 0, len(chapters))
	manual := series.PaywallMode == ModeManual
	allFree := !series.IsVIPContract || series.PaywallMode == ModeFreeAll

	for _, ch := range chapters {
		switch {
		case ch.IsAccessOverride || manual:
			out = append(out, ChapterPricing{ID: ch.ID, Skip: true})
			continue
		case allFree:
			out = append(out, ChapterPricing{ID: ch.ID, AccessType: AccessFree})
			continue
		case ch.No <= series.FreeEpisodeCount:
			out = append(out, ChapterPricing{ID: ch.ID, AccessType: AccessFree})
			continue
		case ch.WordCount < MinChargeableWords:
			out = append(out, ChapterPricing{ID: ch.ID, AccessType: AccessFree})
			continue
		}

		// 超出免费区间且字数达标：进入收费区。
		//
		// buyout 模式不按章计价（读者买的是整本），章节自身的 access_type/price
		// 只是展示用；统一落 paid + 0 价，避免「买一章 = 付整本价」被误算。
		if series.PaywallMode == ModeBuyout {
			out = append(out, ChapterPricing{ID: ch.ID, AccessType: AccessPaid})
			continue
		}
		access := AccessPaid
		if series.PaywallMode == ModeFreeNThenVIP {
			access = AccessVIP
		}
		out = append(out, ChapterPricing{
			ID: ch.ID, AccessType: access,
			PriceCoins: ChapterPrice(ch.WordCount, series.PricePerThousand),
		})
	}
	return out
}
