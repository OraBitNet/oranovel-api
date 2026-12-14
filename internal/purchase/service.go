// Package purchase 实现全品类内容的双轨货币购买落库。
//
// 三种购买形态共享同一套流程：
//  1. 用 paywall.Resolver 做四级付费墙判定（限免 / 已购 / 单章特例 / 作品策略）；
//  2. 需要付费时调 ledger.ConsumeDualCurrency（赠币优先 FIFO + 真金补足 + 隔离分账）；
//  3. 在同一事务的 Mutation 内写入统一购买凭证（media_episode_purchases /
//     media_full_buyouts）。
//
// 并发重复购买由凭证表的唯一约束兜底：第二个事务撞唯一键会回滚，
// 扣款随之回滚，不会出现「扣了两次钱只给一份权益」。
package purchase

import (
	"context"

	"log/slog"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
)

// 媒体类型。
const (
	MediaNovel = "novel"
)

// 购买形态。
const (
	KindChapter = "chapter"
	KindEpisode = "episode"
	KindSeries  = "series"
	// KindBatch 是「批量章节解锁」：一次扣款对应多张单章凭证。
	KindBatch = "batch"
)

// ShareRatioFunc 返回作者分成基点（10000 = 100%）。按作者等级由装配层提供。
// bookID 用于签约体系的作品级覆盖：授权单 > 主合同 > VIP 等级比例。
type ShareRatioFunc func(ctx context.Context, authorID, bookID int64) int64

// Options 构造参数。
type Options struct {
	DB         *gorm.DB
	Ledger     *ledger.Service
	Resolver   *paywall.Resolver
	ShareRatio ShareRatioFunc
	Log        *slog.Logger
	Actions    ActionPublisher
}

// ActionPublisher is the narrow event sink used by core modules.
type ActionPublisher interface {
	PublishAction(context.Context, string, any) error
}

// BoardRecorder 把成功消费转交给排行榜（leaderboard.Service 已满足）。
//
// 用接口而不是直接依赖：purchase 是核心包，排行榜同理，两者都不该为了
// 一次埋点产生编译期耦合；nil 时埋点静默跳过。
//
// 参数用基本类型而不是 DTO：两边各自声明 DTO 会在接缝处产生类型不兼容
// （leaderboard.PurchaseRecord ≠ purchase.PurchaseRecord），而基本类型
// 天然是双方都能对齐的契约。
type BoardRecorder interface {
	RecordPaidPurchase(ctx context.Context, mediaType string, seriesID, authorID, userID, paidMinor, bonusMinor int64)
}

// Service 是购买落库服务。
type Service struct {
	db       *gorm.DB
	led      *ledger.Service
	resolver *paywall.Resolver
	share    ShareRatioFunc
	boards   BoardRecorder
	actions  ActionPublisher
	log      *slog.Logger
}

// NewService 构造服务。
func NewService(o Options) *Service {
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	share := o.ShareRatio
	if share == nil {
		share = func(context.Context, int64, int64) int64 { return 0 }
	}
	return &Service{db: o.DB, led: o.Ledger, resolver: o.Resolver, share: share, actions: o.Actions, log: log}
}

// SetBoardRecorder 注入排行榜埋点（装配层在构造排行榜服务之后调用）。
func (s *Service) SetBoardRecorder(rec BoardRecorder) {
	if s == nil {
		return
	}
	s.boards = rec
}

// SetActionPublisher connects successful purchase events to the application bus.
func (s *Service) SetActionPublisher(pub ActionPublisher) {
	if s != nil {
		s.actions = pub
	}
}

// recordBoard 在购买成功后写入实时榜单。
//
// 只记录本次实际扣掉的金额：重放（Replayed）不重复计分，否则同一笔购买
// 在客户端重试时会把畅销榜刷高两倍。
func (s *Service) recordBoard(ctx context.Context, req Request, res *ledger.DualConsumeResult, authorID int64) {
	if s == nil || res == nil || res.Replayed {
		return
	}
	if res.PaidConsumedMinor <= 0 && res.BonusConsumedMinor <= 0 {
		return
	}
	if s.boards != nil {
		s.boards.RecordPaidPurchase(ctx, req.MediaType, req.SeriesID, authorID, req.UserID,
			res.PaidConsumedMinor, res.BonusConsumedMinor)
	}
	if s.actions != nil {
		_ = s.actions.PublishAction(ctx, contract.EventPurchasePaid, map[string]any{
			"media_type": req.MediaType, "series_id": req.SeriesID, "episode_id": req.EpisodeID,
			"author_id": authorID, "user_id": req.UserID,
			"paid_coins_used": res.PaidConsumedMinor, "bonus_coins_used": res.BonusConsumedMinor,
		})
	}
}

// Receipt 是一次购买的对外结果。
type Receipt struct {
	Kind               string `json:"kind"`
	MediaType          string `json:"media_type"`
	SeriesID           int64  `json:"series_id"`
	EpisodeID          int64  `json:"episode_id,omitempty"`
	Unlocked           bool   `json:"unlocked"`
	UnlockReason       string `json:"unlock_reason,omitempty"`
	BonusConsumedMinor int64  `json:"bonus_consumed_minor"`
	PaidConsumedMinor  int64  `json:"paid_consumed_minor"`
	CashShareMinor     int64  `json:"cash_share_minor"`
	SubsidyShareMinor  int64  `json:"subsidy_share_minor"`
	FlowNumber         string `json:"flow_number,omitempty"`
	Replayed           bool   `json:"replayed"`
	// ChapterIDs 只在批量解锁（KindBatch）时填充，便于前端刷新目录状态。
	ChapterIDs []int64 `json:"chapter_ids,omitempty"`
	// OriginalCoins / DiscountBP 是批量解锁的折扣快照（整数基点，10000=原价）。
	OriginalCoins int64 `json:"original_coins,omitempty"`
	DiscountBP    int64 `json:"discount_bp,omitempty"`
}

// Request 是统一的购买请求。
type Request struct {
	UserID       int64
	OperationKey string
	Kind         string
	MediaType    string
	SeriesID     int64
	EpisodeID    int64
}

// Buy 按 Kind 分派到三种购买形态。
func (s *Service) Buy(ctx context.Context, req Request) (*Receipt, error) {
	if s.db == nil || s.led == nil || s.resolver == nil {
		return nil, httpx.Internal("购买服务未装配")
	}
	if req.UserID <= 0 {
		return nil, httpx.Unauthorized("请先登录后再购买")
	}
	if req.OperationKey == "" {
		return nil, httpx.BadRequest("invalid_operation_key", "缺少幂等键")
	}
	switch req.Kind {
	case KindChapter:
		if req.MediaType != MediaNovel {
			return nil, httpx.BadRequest("invalid_media", "章节购买仅支持小说")
		}
		return s.buyEpisodeLike(ctx, req, targetNovel)
	case KindEpisode:
		return nil, httpx.BadRequest("invalid_kind", "单集购买已下线，请使用小说章节购买")
	case KindSeries:
		return s.buySeries(ctx, req)
	case KindBatch:
		return nil, httpx.BadRequest("invalid_kind", "批量解锁请使用 BuyBatch")
	}
	return nil, httpx.BadRequest("invalid_kind", "购买类型无效")
}

// ---- 内部实现 ----

// seriesPolicy 是 Resolve 所需的作品策略。
type seriesPolicy struct {
	policy   paywall.SeriesPolicy
	authorID int64
}

// target 抽象「小说章节」与「漫画/短剧单集」的差异。
type target struct {
	// loadSeries 读取作品策略。
	loadSeries func(ctx context.Context, tx *gorm.DB, mediaType string, seriesID int64) (*seriesPolicy, error)
	// loadEpisode 读取单集与所属系列。
	loadEpisode func(ctx context.Context, tx *gorm.DB, mediaType string, episodeID int64) (*episodeRow, error)
	// receiptTable 是购买凭证表。
	receiptTable string
	// episodeColumn 是凭证表里指向单集的列名。
	episodeColumn string
}

// receiptWhere 返回查询购买凭证的 WHERE 子句与参数。
func (t target) receiptWhere(userID int64, mediaType string, episodeID int64) (string, []any) {
	return "user_id = ? AND media_type = ? AND " + t.episodeColumn + " = ?",
		[]any{userID, mediaType, episodeID}
}

type episodeRow struct {
	ID               int64  `gorm:"column:id"`
	SeriesID         int64  `gorm:"column:series_id"`
	EpisodeNo        int    `gorm:"column:episode_no"`
	AccessType       string `gorm:"column:access_type"`
	PriceCoins       int64  `gorm:"column:price_coins"`
	IsAccessOverride bool   `gorm:"column:is_access_override"`
}

// buyEpisodeLike 处理单章/单集购买。
func (s *Service) buyEpisodeLike(ctx context.Context, req Request, tgt target) (*Receipt, error) {
	if req.EpisodeID <= 0 {
		return nil, httpx.BadRequest("invalid_episode", "章节/单集无效")
	}
	ep, err := tgt.loadEpisode(ctx, s.db.WithContext(ctx), req.MediaType, req.EpisodeID)
	if err != nil {
		return nil, err
	}
	if ep == nil {
		return nil, httpx.NotFound("章节/单集不存在")
	}
	series, err := tgt.loadSeries(ctx, s.db.WithContext(ctx), req.MediaType, ep.SeriesID)
	if err != nil {
		return nil, err
	}
	if series == nil {
		return nil, httpx.NotFound("作品不存在")
	}
	// 买断模式下 Resolve 返回的是「整本价」，按单章卖会让读者以整本价买一章。
	// 必须显式拒绝并引导前端走 KindSeries。
	if series.policy.PaywallMode == paywall.ModeBuyout {
		return nil, httpx.BadRequest("buyout_required", "该作品需整本买断")
	}

	bought, err := s.hasEpisodeReceipt(ctx, tgt, req.UserID, req.MediaType, ep.ID)
	if err != nil {
		return nil, err
	}
	hasBuyout, err := s.hasBuyout(ctx, req.UserID, req.MediaType, ep.SeriesID)
	if err != nil {
		return nil, err
	}
	isVIP := s.isVIP(ctx, req.UserID)

	decision := s.resolver.Resolve(ctx, series.policy, paywall.EpisodeTarget{
		EpisodeID: ep.ID, EpisodeNo: ep.EpisodeNo, AccessType: ep.AccessType,
		BasePriceCoins: ep.PriceCoins, IsAccessOverride: ep.IsAccessOverride,
	}, paywall.UserContext{
		UserID: req.UserID, IsVIP: isVIP,
		HasBoughtEpisode: bought, HasBoughtFullBook: hasBuyout,
	})
	if decision.Allowed {
		return &Receipt{
			Kind: req.Kind, MediaType: req.MediaType, SeriesID: ep.SeriesID,
			EpisodeID: ep.ID, Unlocked: true, UnlockReason: decision.UnlockReason,
		}, nil
	}
	if decision.FinalCoins <= 0 {
		return nil, httpx.BadRequest("invalid_price", "章节价格未配置")
	}

	shareBP := int(s.share(ctx, series.authorID, ep.SeriesID))
	res, err := s.led.ConsumeDualCurrency(ctx, &ledger.DualConsumeRequest{
		OperationKey:  req.OperationKey,
		UserID:        req.UserID,
		AmountMinor:   decision.FinalCoins,
		AuthorID:      series.authorID,
		AuthorShareBP: shareBP,
		Reason:        "media_purchase",
		RefType:       req.MediaType + "_episode",
		RefKey:        itoa64(ep.ID),
		ActorUserID:   req.UserID,
		Metadata: map[string]any{
			"media_type": req.MediaType, "series_id": ep.SeriesID, "episode_id": ep.ID,
			"episode_no": ep.EpisodeNo,
		},
	}, ledger.Options{
		Guard: func(ctx context.Context, tx *gorm.DB, _ map[int64]map[string]int64) error {
			// 快速失败：已持有凭证就不该再扣款。唯一约束是最终兜底。
			where, args := tgt.receiptWhere(req.UserID, req.MediaType, ep.ID)
			var n int64
			if err := tx.WithContext(ctx).Raw(
				"SELECT COUNT(*) FROM "+tgt.receiptTable+" WHERE "+where, args...).Scan(&n).Error; err != nil {
				return err
			}
			if n > 0 {
				return httpx.Conflict("already_purchased", "已购买该章节/单集")
			}
			return nil
		},
		Mutation: func(_ context.Context, tx *gorm.DB, r *ledger.Result) error {
			return insertEpisodeReceipt(tx, tgt, req.UserID, req.MediaType, ep.SeriesID, ep.ID, r)
		},
	})
	if err != nil {
		return nil, err
	}
	s.recordBoard(ctx, Request{
		UserID: req.UserID, Kind: req.Kind, MediaType: req.MediaType,
		SeriesID: ep.SeriesID, EpisodeID: ep.ID,
	}, res, series.authorID)
	return receiptFromDual(req, res, ep.SeriesID, ep.ID), nil
}

// buySeries 处理全本/全剧一口价买断。
func (s *Service) buySeries(ctx context.Context, req Request) (*Receipt, error) {
	if req.SeriesID <= 0 {
		return nil, httpx.BadRequest("invalid_series", "作品无效")
	}
	if req.MediaType != MediaNovel {
		return nil, httpx.BadRequest("invalid_media", "媒体类型无效")
	}
	series, err := seriesTarget(req.MediaType).loadSeries(ctx, s.db.WithContext(ctx), req.MediaType, req.SeriesID)
	if err != nil {
		return nil, err
	}
	if series == nil {
		return nil, httpx.NotFound("作品不存在")
	}
	hasBuyout, err := s.hasBuyout(ctx, req.UserID, req.MediaType, req.SeriesID)
	if err != nil {
		return nil, err
	}
	isVIP := s.isVIP(ctx, req.UserID)

	// 买断判定走 DecideBuyout：买断是「整本一次付清」的动作，不是一次单章消费，
	// 不能借用 Resolve 的单章定价（那会让整本价被 VIP 单章折扣二次打折）。
	decision := s.resolver.DecideBuyout(ctx, series.policy, paywall.UserContext{
		UserID: req.UserID, IsVIP: isVIP, HasBoughtFullBook: hasBuyout,
	})
	if decision.Allowed {
		return &Receipt{
			Kind: KindSeries, MediaType: req.MediaType, SeriesID: req.SeriesID,
			Unlocked: true, UnlockReason: decision.UnlockReason,
		}, nil
	}
	price := decision.BuyoutPriceCoins
	if price <= 0 {
		price = decision.FinalCoins
	}
	if price <= 0 {
		return nil, httpx.BadRequest("buyout_unavailable", "该作品不支持买断")
	}

	shareBP := int(s.share(ctx, series.authorID, req.SeriesID))
	res, err := s.led.ConsumeDualCurrency(ctx, &ledger.DualConsumeRequest{
		OperationKey:  req.OperationKey,
		UserID:        req.UserID,
		AmountMinor:   price,
		AuthorID:      series.authorID,
		AuthorShareBP: shareBP,
		Reason:        "media_buyout",
		RefType:       req.MediaType + "_series",
		RefKey:        itoa64(req.SeriesID),
		ActorUserID:   req.UserID,
		Metadata:      map[string]any{"media_type": req.MediaType, "series_id": req.SeriesID},
	}, ledger.Options{
		Guard: func(ctx context.Context, tx *gorm.DB, _ map[int64]map[string]int64) error {
			var n int64
			if err := tx.WithContext(ctx).Raw(
				"SELECT COUNT(*) FROM media_full_buyouts WHERE user_id = ? AND media_type = ? AND series_id = ?",
				req.UserID, req.MediaType, req.SeriesID).Scan(&n).Error; err != nil {
				return err
			}
			if n > 0 {
				return httpx.Conflict("already_purchased", "已买断该作品")
			}
			return nil
		},
		Mutation: func(_ context.Context, tx *gorm.DB, r *ledger.Result) error {
			return tx.Exec(
				"INSERT INTO media_full_buyouts"+
					" (user_id, media_type, series_id, paid_coins_used, bonus_coins_used, ledger_entry_id, created_at)"+
					" VALUES (?, ?, ?, ?, ?, ?, ?)",
				req.UserID, req.MediaType, req.SeriesID,
				res2Paid(r), res2Bonus(r), firstDebitEntryID(r), time.Now().UTC()).Error
		},
	})
	if err != nil {
		return nil, err
	}
	s.recordBoard(ctx, req, res, series.authorID)
	return receiptFromDual(req, res, req.SeriesID, 0), nil
}

// insertEpisodeReceipt 写统一单章/单集购买凭证。
func insertEpisodeReceipt(tx *gorm.DB, tgt target, userID int64, mediaType string,
	seriesID, episodeID int64, r *ledger.Result) error {
	entryID := firstDebitEntryID(r)
	return tx.Exec(
		"INSERT INTO "+tgt.receiptTable+
			" (user_id, media_type, series_id, "+tgt.episodeColumn+
			", paid_coins_used, bonus_coins_used, ledger_entry_id, created_at)"+
			" VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		userID, mediaType, seriesID, episodeID,
		res2Paid(r), res2Bonus(r), entryID, time.Now().UTC()).Error
}

// ---- 数据读取 ----

func (s *Service) hasEpisodeReceipt(ctx context.Context, tgt target, userID int64,
	mediaType string, episodeID int64) (bool, error) {
	where, args := tgt.receiptWhere(userID, mediaType, episodeID)
	var n int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM "+tgt.receiptTable+" WHERE "+where, args...).Scan(&n).Error
	return n > 0, err
}

func (s *Service) hasBuyout(ctx context.Context, userID int64, mediaType string, seriesID int64) (bool, error) {
	var n int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM media_full_buyouts WHERE user_id = ? AND media_type = ? AND series_id = ?",
		userID, mediaType, seriesID).Scan(&n).Error
	return n > 0, err
}

func (s *Service) isVIP(ctx context.Context, userID int64) bool {
	var level int
	_ = s.db.WithContext(ctx).Raw(
		"SELECT COALESCE(level,0) FROM user_memberships WHERE user_id = ? AND level > 0 AND (expires_at IS NULL OR expires_at > now())",
		userID).Scan(&level).Error
	return level > 0
}

// ---- 分录辅助 ----

// firstDebitEntryID 取第一条扣款分录 id，写入凭证的 ledger_entry_id。
func firstDebitEntryID(r *ledger.Result) int64 {
	for _, e := range r.Entries {
		if e.DeltaMinor < 0 {
			return e.ID
		}
	}
	return 0
}

func res2Paid(r *ledger.Result) int64 {
	var v int64
	for _, e := range r.Entries {
		if e.Asset == "coins_paid" && e.DeltaMinor < 0 {
			v += -e.DeltaMinor
		}
	}
	return v
}

func res2Bonus(r *ledger.Result) int64 {
	var v int64
	for _, e := range r.Entries {
		if e.Asset == "coins_bonus" && e.DeltaMinor < 0 {
			v += -e.DeltaMinor
		}
	}
	return v
}

func receiptFromDual(req Request, res *ledger.DualConsumeResult, seriesID, episodeID int64) *Receipt {
	return &Receipt{
		Kind: req.Kind, MediaType: req.MediaType, SeriesID: seriesID, EpisodeID: episodeID,
		Unlocked: true, UnlockReason: "purchased",
		BonusConsumedMinor: res.BonusConsumedMinor,
		PaidConsumedMinor:  res.PaidConsumedMinor,
		CashShareMinor:     res.CashShareMinor,
		SubsidyShareMinor:  res.SubsidyShareMinor,
		FlowNumber:         res.FlowNumber,
		Replayed:           res.Replayed,
	}
}

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
