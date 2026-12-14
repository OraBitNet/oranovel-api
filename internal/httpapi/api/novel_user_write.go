package api

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/internal/purchase"
	"git.orabit.net/orabit/oranovel-api/internal/recommend"
)

// 小说读者侧写接口：书架、自动订阅、单章解锁、批量解锁、整本买断、催更、打赏。
//
// 金额语义：书币的最小单位就是「1 书币」（1 书币 = 1 分记账），因此接口里
// 出现的 price / coins 全部是整数书币，不做小数换算。

// SetNovelShelf 加入或移出书架。
//
// PUT /api/v1/user/novels/:id/shelf  {bookmarked: bool}
//
// 请求体刻意是「目标状态」而不是「切换」：重复提交幂等，浏览器重试与
// 双击不会把书架翻回去。
func (d *Deps) SetNovelShelf(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	if _, ok := d.novelBookOf(c, bookID); !ok {
		return
	}
	var body struct {
		Bookmarked *bool  `json:"bookmarked"`
		Channel    string `json:"channel"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Bookmarked == nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	shelf, err := d.Novel.SetBookmarked(c.Request.Context(), uid, bookID, *body.Bookmarked, body.Channel)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if *body.Bookmarked {
		d.bumpTaste(c, uid, bookID, recommend.SignalShelf)
	}
	resp := gin.H{"bookmarked": *body.Bookmarked}
	if shelf != nil {
		resp["shelf"] = shelf
	}
	msg := "已移出书架"
	if *body.Bookmarked {
		msg = "已加入书架"
	}
	httpx.OK(c, resp, msg)
}

// SetNovelAutoSubscribe 设置「追更自动解锁下一章」。
//
// PUT /api/v1/user/novels/:id/subscribe  {auto_subscribe: bool}
//
// 同样是目标状态：它只是一个偏好开关，不是一次购买。
func (d *Deps) SetNovelAutoSubscribe(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	if _, ok := d.novelBookOf(c, bookID); !ok {
		return
	}
	var body struct {
		AutoSubscribe *bool `json:"auto_subscribe"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.AutoSubscribe == nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Novel.SetAutoSubscribe(c.Request.Context(), uid, bookID, *body.AutoSubscribe); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.bumpTaste(c, uid, bookID, recommend.SignalShelf)
	msg := "已关闭自动订阅"
	if *body.AutoSubscribe {
		msg = "已开启自动订阅"
	}
	httpx.OK(c, gin.H{"auto_subscribe": *body.AutoSubscribe}, msg)
}

// UnlockChapter 单章解锁。
//
// POST /api/v1/user/novels/:id/chapters/:cid/unlock
//
// 幂等键由 Idempotency-Key 提供；service 层再叠一层「凭证表唯一约束」兜底，
// 并发重复购买会撞唯一键回滚，不会扣两次钱。
func (d *Deps) UnlockChapter(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok1 := pathID(c, "id")
	chapterID, ok2 := pathID(c, "cid")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	if d.Purchases == nil {
		httpx.Fail(c, httpx.New(503, "purchase_unavailable", "购买服务暂不可用", nil))
		return
	}
	if _, ok := d.novelBookOf(c, bookID); !ok {
		return
	}
	key, ok := requireIdempotencyKey(c)
	if !ok {
		return
	}
	receipt, err := d.Purchases.Buy(c.Request.Context(), purchase.Request{
		UserID: uid, OperationKey: key, Kind: purchase.KindChapter,
		MediaType: purchase.MediaNovel, SeriesID: bookID, EpisodeID: chapterID,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if receipt != nil {
		d.addFanExp(c.Request.Context(), uid, bookID,
			receipt.PaidConsumedMinor+receipt.BonusConsumedMinor)
		d.bumpTaste(c, uid, bookID, recommend.SignalPurchase)
	}
	httpx.OK(c, gin.H{"receipt": receipt}, "已解锁")
}

// UnlockBatch 批量解锁（后 10 章 / 后 50 章 / 剩余全部）。
//
// POST /api/v1/user/novels/:id/unlock/batch  {scope, after_no}
//
// scope 取值见 paywall.ValidScope（next10 / next50 / rest）。
func (d *Deps) UnlockBatch(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	if d.Purchases == nil {
		httpx.Fail(c, httpx.New(503, "purchase_unavailable", "购买服务暂不可用", nil))
		return
	}
	if _, ok := d.novelBookOf(c, bookID); !ok {
		return
	}
	var body struct {
		Scope   string `json:"scope"`
		AfterNo int    `json:"after_no"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if body.Scope == "" {
		body.Scope = "rest"
	}
	key, ok := requireIdempotencyKey(c)
	if !ok {
		return
	}
	receipt, err := d.Purchases.BuyBatch(c.Request.Context(), purchase.BatchRequest{
		UserID: uid, OperationKey: key, SeriesID: bookID,
		AfterNo: body.AfterNo, Scope: body.Scope,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if receipt != nil {
		d.addFanExp(c.Request.Context(), uid, bookID,
			receipt.PaidConsumedMinor+receipt.BonusConsumedMinor)
		d.bumpTaste(c, uid, bookID, recommend.SignalPurchase)
	}
	httpx.OK(c, gin.H{"receipt": receipt}, "已解锁")
}

// UnlockFullBook 整本买断。
//
// POST /api/v1/user/novels/:id/unlock/full
func (d *Deps) UnlockFullBook(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	if d.Purchases == nil {
		httpx.Fail(c, httpx.New(503, "purchase_unavailable", "购买服务暂不可用", nil))
		return
	}
	if _, ok := d.novelBookOf(c, bookID); !ok {
		return
	}
	key, ok := requireIdempotencyKey(c)
	if !ok {
		return
	}
	receipt, err := d.Purchases.Buy(c.Request.Context(), purchase.Request{
		UserID: uid, OperationKey: key, Kind: purchase.KindSeries,
		MediaType: purchase.MediaNovel, SeriesID: bookID,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if receipt != nil {
		d.addFanExp(c.Request.Context(), uid, bookID,
			receipt.PaidConsumedMinor+receipt.BonusConsumedMinor)
		d.bumpTaste(c, uid, bookID, recommend.SignalPurchase)
	}
	httpx.OK(c, gin.H{"receipt": receipt}, "已买断本书")
}

// CreateUrgeStake 发起催更悬赏。
//
// POST /api/v1/user/novels/:id/urges  {target_words, days, coins}
//
// 真金书币进托管池，达标后按投入比例分给作者，未达标原路退回。
func (d *Deps) CreateUrgeStake(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	book, ok := d.novelBookOf(c, bookID)
	if !ok {
		return
	}
	if !d.participationOpen(c, book) {
		return
	}
	var body struct {
		TargetWords int64 `json:"target_words"`
		Days        int   `json:"days"`
		Coins       int64 `json:"coins"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	key, ok := requireIdempotencyKey(c)
	if !ok {
		return
	}
	stake, err := d.Novel.CreateUrgeStake(c.Request.Context(), novel.UrgeStakeInput{
		BookID: bookID, UserID: uid, TargetWords: body.TargetWords,
		DeadlineDays: body.Days, Coins: body.Coins, OperationKey: key,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.addFanExp(c.Request.Context(), uid, bookID, body.Coins)
	httpx.OK(c, gin.H{"stake": stake}, "悬赏已发起")
}

// ContributeUrge 向进行中的悬赏追加投入。
//
// POST /api/v1/user/novels/:id/urges/:sid/contribute  {coins}
func (d *Deps) ContributeUrge(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok1 := pathID(c, "id")
	stakeID, ok2 := pathID(c, "sid")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("悬赏不存在"))
		return
	}
	book, ok := d.novelBookOf(c, bookID)
	if !ok {
		return
	}
	if !d.participationOpen(c, book) {
		return
	}
	var body struct {
		Coins int64 `json:"coins"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	key, ok := requireIdempotencyKey(c)
	if !ok {
		return
	}
	contribution, err := d.Novel.ContributeUrge(c.Request.Context(), novel.UrgeContributeInput{
		StakeID: stakeID, BookID: bookID, UserID: uid, Coins: body.Coins, OperationKey: key,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.addFanExp(c.Request.Context(), uid, bookID, body.Coins)
	httpx.OK(c, gin.H{"contribution": contribution}, "已追加投入")
}

// TipBook 真金打赏：读者 coins_paid → 作者 royalty_cash。
//
// POST /api/v1/user/novels/:id/tip  {coins}
func (d *Deps) TipBook(c *gin.Context) {
	uid, ok := d.requireNovelUser(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	if d.Ledger == nil {
		httpx.Fail(c, httpx.New(503, "ledger_unavailable", "账本服务不可用", nil))
		return
	}
	book, ok := d.novelBookOf(c, bookID)
	if !ok {
		return
	}
	if book.AuthorID == uid {
		httpx.Fail(c, httpx.Forbidden("self_tip", "不能给自己的作品打赏"))
		return
	}
	if !d.participationOpen(c, book) {
		return
	}
	var body struct {
		Coins int64 `json:"coins"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if body.Coins <= 0 || body.Coins > 100_000 {
		httpx.Fail(c, httpx.BadRequest("invalid_amount", "打赏金额无效"))
		return
	}
	key, ok := requireIdempotencyKey(c)
	if !ok {
		return
	}
	if _, err := d.Ledger.Post(c.Request.Context(), &ledger.Command{
		OperationKey: "novel-tip:" + key,
		Reason:       "novel_tip",
		Entries: []ledger.Entry{
			{
				UserID: uid, Asset: string(money.AssetCoinsPaid), DeltaMinor: -body.Coins,
				EntryType: "coins_debit", CounterpartyUserID: book.AuthorID,
				Remark: "打赏《" + book.Title + "》",
			},
			{
				UserID: book.AuthorID, Asset: string(money.AssetRoyaltyCash), DeltaMinor: body.Coins,
				EntryType: "royalty_cash", CounterpartyUserID: uid, Remark: "读者打赏",
			},
		},
		RefType: "novel_book", RefKey: strconv.FormatInt(bookID, 10),
		ActorUserID: uid,
		Metadata:    map[string]any{"book_id": bookID, "coins": body.Coins},
	}, ledger.Options{}); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.addFanExp(c.Request.Context(), uid, bookID, body.Coins)
	httpx.OK(c, gin.H{"tipped_coins": body.Coins}, "打赏成功")
}
