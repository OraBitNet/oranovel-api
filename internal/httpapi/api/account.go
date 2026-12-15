package api

import (
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/user"
)

// 账号、通知、书架与钱包的读接口。
//
// 这些数据都因用户而异，因此一律 no-store：前端调用它们时不带缓存，
// 服务端也不依赖任何共享缓存。

// UpdateMyProfile 更新当前用户的昵称与扩展资料。
//
// PATCH /api/v1/user/me  {display_name?, bio?, website?, gender?, signature?, location?}
//
// 只接受这几个字段：邮箱与用户名是身份的一部分，改它们要走各自的校验流程，
// 不能顺手在一个通用资料接口里放过。
func (d *Deps) UpdateMyProfile(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	var body struct {
		DisplayName *string `json:"display_name"`
		Bio         *string `json:"bio"`
		Website     *string `json:"website"`
		Gender      *string `json:"gender"`
		Signature   *string `json:"signature"`
		Location    *string `json:"location"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	u, err := d.Users.UpdateProfile(c.Request.Context(), uid, user.ProfileInput{
		DisplayName: body.DisplayName, Bio: body.Bio, Website: body.Website,
		Gender: body.Gender, Signature: body.Signature, Location: body.Location,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	view := userView(u)
	view["avatar_url"] = d.AvatarURL(c.Request.Context(), u.AvatarAttachment)
	httpx.OK(c, gin.H{"user": view}, "资料已更新")
}

// ChangeMyPassword 修改密码。
//
// POST /api/v1/user/me/password  {old_password, new_password}
func (d *Deps) ChangeMyPassword(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	var body struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Users.ChangePassword(c.Request.Context(), uid, body.OldPassword, body.NewPassword); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"changed": true}, "密码已更新")
}

// MyWallet 返回当前用户各科目余额。
//
// GET /api/v1/user/me/wallet
//
// 书币的最小单位就是「1 书币」：coins_paid / coins_bonus 直接是整数，
// 不能再除以 100，否则余额会显示成实际的百分之一。
func (d *Deps) MyWallet(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	if d.DB == nil {
		httpx.OK(c, gin.H{"coins_paid": 0, "coins_bonus": 0, "points": 0, "royalty_cash": 0}, "")
		return
	}
	balances := map[string]int64{}
	var rows []struct {
		Asset        string `gorm:"column:asset"`
		BalanceMinor int64  `gorm:"column:balance_minor"`
	}
	if err := d.DB.WithContext(c.Request.Context()).
		Table("ledger_accounts").
		Select("asset, COALESCE(balance_minor, 0) AS balance_minor").
		Where("user_id = ?", uid).Scan(&rows).Error; err == nil {
		for _, r := range rows {
			balances[r.Asset] = r.BalanceMinor
		}
	}
	httpx.OK(c, gin.H{
		"coins_paid":   balances[string(money.AssetCoinsPaid)],
		"coins_bonus":  balances[string(money.AssetCoinsBonus)],
		"points":       balances[string(money.AssetPoints)],
		"royalty_cash": balances[string(money.AssetRoyaltyCash)],
	}, "")
}

// MyRechargeOrder 查一笔充值订单的当前状态。
//
// GET /api/v1/user/me/recharge/orders/:number
//
// 支付网关把用户送回 /recharge?paid=1&order=xxx 时，页面用这里确认「到底
// 到账没有」：网关的回跳只代表用户回来了，不代表支付成功，真正可信的信号
// 是订单状态——它由异步回调推进。
func (d *Deps) MyRechargeOrder(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	if d.Orders == nil {
		httpx.Fail(c, httpx.Internal("订单服务不可用"))
		return
	}
	number := strings.TrimSpace(c.Param("number"))
	if number == "" {
		httpx.Fail(c, httpx.BadRequest("missing_order", "缺少订单号"))
		return
	}
	order, err := d.Orders.GetForUser(c.Request.Context(), number, uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"order_number": order.OrderNumber,
		"status":       order.Status,
		"paid":         order.Status == "paid",
		"amount_minor": order.AmountMinor,
	}, "")
}

// MyNotificationList 站内信列表。
//
// GET /api/v1/user/me/notifications?page=1&page_size=20
func (d *Deps) MyNotificationList(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	if d.Notifications == nil {
		httpx.OK(c, httpx.NewPage([]any{}, 0, 1, 20), "")
		return
	}
	page, size := httpx.Paginate(c)
	items, total, err := d.Notifications.List(c.Request.Context(), uid, page, size)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// MarkNotificationsRead 全部标记已读。
//
// POST /api/v1/user/me/notifications/read-all
func (d *Deps) MarkNotificationsRead(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	if d.Notifications == nil {
		httpx.OK(c, gin.H{"updated": 0}, "")
		return
	}
	n, err := d.Notifications.MarkAllRead(c.Request.Context(), uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"updated": n}, "已全部标记为已读")
}

// NotificationBadge 未读数（供顶栏红点）。
//
// GET /api/v1/user/me/notifications/badge
func (d *Deps) NotificationBadge(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	unread := 0
	if d.Notifications != nil {
		unread = d.Notifications.UnreadCount(c.Request.Context(), uid)
	}
	httpx.OK(c, gin.H{"unread": unread}, "")
}

// MyBookshelf 书架列表（只含主动收藏，不含「只读过一章」的进度行）。
//
// GET /api/v1/user/me/bookshelf
func (d *Deps) MyBookshelf(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	if d.DB == nil || d.Novel == nil {
		httpx.OK(c, gin.H{"items": []any{}}, "")
		return
	}
	type shelfRow struct {
		BookID        int64  `gorm:"column:book_id" json:"book_id"`
		Title         string `gorm:"column:title" json:"title"`
		CoverURL      string `gorm:"column:cover_url" json:"cover_url"`
		Status        string `gorm:"column:status" json:"status"`
		TotalChapters int    `gorm:"column:total_chapters" json:"total_chapters"`
		LatestChapter int    `gorm:"column:latest_chapter_no" json:"latest_chapter_no"`
		LastChapterID int64  `gorm:"column:last_chapter_id" json:"last_chapter_id"`
		LastChapterNo int    `gorm:"column:last_chapter_no" json:"last_chapter_no"`
		HasUnread     bool   `gorm:"column:has_unread_update" json:"has_unread_update"`
		AutoSubscribe bool   `gorm:"column:auto_subscribe" json:"auto_subscribe"`
		BookmarkedAt  string `gorm:"column:bookmarked_at" json:"bookmarked_at"`
	}
	var items []shelfRow
	if err := d.DB.WithContext(c.Request.Context()).Raw(`
		SELECT s.book_id, b.title, b.cover_url, b.status, b.total_chapters, b.latest_chapter_no,
		       s.last_chapter_id, s.last_chapter_no, s.has_unread_update, s.auto_subscribe,
		       to_char(s.bookmarked_at, 'YYYY-MM-DD"T"HH24:MI:SSOF') AS bookmarked_at
		FROM novel_bookshelves s
		JOIN novel_books b ON b.id = s.book_id AND b.deleted_at IS NULL
		WHERE s.user_id = ? AND s.bookmarked
		ORDER BY s.bookmarked_at DESC NULLS LAST
		LIMIT 200`, uid).Scan(&items).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	if items == nil {
		items = []shelfRow{}
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// ContinueReading 继续阅读（最近阅读的若干本，含进度）。
//
// GET /api/v1/user/me/continue-reading?limit=10
func (d *Deps) ContinueReading(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	if d.Engagement == nil {
		httpx.OK(c, gin.H{"items": []any{}}, "")
		return
	}
	limit := queryInt(c, "limit", 10)
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	rows, err := d.Engagement.ContinueReading(c.Request.Context(), uid, limit)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if rows == nil {
		rows = nil
	}
	httpx.OK(c, gin.H{"items": rows}, "")
}

// MyReadingActivity 当前用户的阅读热力图与阅读统计。
//
// GET /api/v1/user/me/reading-activity?days=365
//
// 个人中心的「近一年阅读」热力图唯一数据来源：days 是 [from,to] 内每一天的
// 分钟数（没有阅读的日期由调用方补零，见 novel.UserReadDaily 的注释），stats
// 是累计章节、读过的书、总时长与连续阅读天数。
//
// 时区必须用站点时区（d.Loc）而不是 UTC：SQL 只按 DATE 比较，用 UTC 会把
// 亚洲用户的「今天」算到昨天，热力图最后一天永远是空的。
func (d *Deps) MyReadingActivity(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	if d.Novel == nil {
		httpx.OK(c, gin.H{"days": []any{}, "stats": novel.UserReadingStats{}}, "")
		return
	}
	days := queryInt(c, "days", 365)
	if days <= 0 || days > 730 {
		days = 365
	}
	loc := d.Loc
	if loc == nil {
		loc = time.Local
	}
	now := time.Now().In(loc)
	from := now.AddDate(0, 0, -(days - 1))
	list, err := d.Novel.UserReadDaily(c.Request.Context(), uid, from, now)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	stats, err := d.Novel.UserReadingStats(c.Request.Context(), uid, now)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if list == nil {
		list = []novel.ReadActivityDay{}
	}
	httpx.OK(c, gin.H{"days": list, "stats": stats}, "")
}

// MyRechargeOptions 充值页配置：档位、自定义区间与可用支付方式。
//
// GET /api/v1/user/me/recharge/options
//
// 金额一律用最小单位（分）输出，同时给出展示用的两位小数文本，
// 前端不需要自己猜单位。
func (d *Deps) MyRechargeOptions(c *gin.Context) {
	ctx := c.Request.Context()
	resp := gin.H{
		"enabled":           false,
		"tiers":             []any{},
		"custom_min":        "1.00",
		"custom_max":        "9999.00",
		"allow_custom":      true,
		"methods":           []string{},
		"card_pass_enabled": true,
	}
	if d.Setting != nil {
		if v, ok := d.Setting.Get(ctx, "payment", "recharge", "enabled", true).(bool); ok {
			resp["enabled"] = v
		}
		if v, ok := d.Setting.Get(ctx, "payment", "recharge", "card_pass_enabled", true).(bool); ok {
			resp["card_pass_enabled"] = v
		}
	}
	if d.Gateways != nil {
		resp["methods"] = d.Gateways.Enabled()
	}
	tiers := d.rechargeTiers(c)
	resp["tiers"] = tiers
	minMinor, maxMinor := d.customRange(c)
	resp["custom_min"] = money.FormatDecimal(minMinor)
	resp["custom_max"] = money.FormatDecimal(maxMinor)
	httpx.OK(c, resp, "")
}

// rechargeTier 是一个充值档位（金额已归一成最小单位）。
type rechargeTier struct {
	Title      string `json:"title"`
	PayMinor   int64  `json:"pay_minor"`
	BonusMinor int64  `json:"bonus_minor"`
	Pay        string `json:"pay"`
	Bonus      string `json:"bonus"`
	Coins      int64  `json:"coins"`
}

// rechargeTiers 读取并归一化后台配置的充值档位。
//
// 金额字段由后台的 MoneyField 写成十进制字符串（"50.00"），历史数据可能是
// 数字，两种都接受。
func (d *Deps) rechargeTiers(c *gin.Context) []rechargeTier {
	out := []rechargeTier{}
	if d.Setting == nil {
		return out
	}
	raw := d.Setting.Get(c.Request.Context(), "payment", "recharge", "tiers", []any{})
	entries, ok := raw.([]any)
	if !ok {
		return out
	}
	for _, entry := range entries {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if enabled, _ := m["enabled"].(bool); !enabled {
			continue
		}
		pay := moneyFromValue(m["pay_minor"])
		bonus := moneyFromValue(m["bonus_minor"])
		if pay <= 0 {
			continue
		}
		title, _ := m["title"].(string)
		if strings.TrimSpace(title) == "" {
			title = "充值 " + money.FormatDecimal(pay) + " 元"
		}
		t := rechargeTier{
			Title: title, PayMinor: pay, BonusMinor: bonus,
			Pay: "¥" + money.FormatDecimal(pay), Coins: pay + bonus,
		}
		if bonus > 0 {
			t.Bonus = "+" + strconv.FormatInt(bonus, 10) + " 书币"
		}
		out = append(out, t)
	}
	return out
}

// customRange 返回自定义金额的上下限（最小单位）。
func (d *Deps) customRange(c *gin.Context) (int64, int64) {
	minMinor := int64(100)
	maxMinor := int64(999900)
	if d.Setting != nil {
		if v := moneyFromValue(d.Setting.Get(c.Request.Context(), "payment", "recharge", "custom_min", nil)); v > 0 {
			minMinor = v
		}
		if v := moneyFromValue(d.Setting.Get(c.Request.Context(), "payment", "recharge", "custom_max", nil)); v > 0 {
			maxMinor = v
		}
	}
	if maxMinor < minMinor {
		maxMinor = minMinor
	}
	return minMinor, maxMinor
}

// moneyFromValue 把设置里的金额（字符串 "50.00" 或数字）归一成最小单位。
func moneyFromValue(v any) int64 {
	switch t := v.(type) {
	case string:
		if n, err := money.ParseBalance(strings.TrimSpace(t)); err == nil {
			return n
		}
		return 0
	case float64:
		return int64(t*100 + 0.5)
	case int64:
		return t
	case int:
		return int64(t)
	}
	return 0
}

// CreateRechargeOrder 创建充值订单并返回支付信息。
//
// POST /api/v1/user/me/recharge  {tier_index, amount, payment_method, coupon_code}
//
// 只接受「档位」或「自定义金额」二选一：同时给出时以档位为准，
// 避免用户改了金额却忘了取消档位。
func (d *Deps) CreateRechargeOrder(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	if d.Orders == nil {
		httpx.Fail(c, httpx.New(503, "payment_unavailable", "支付服务暂不可用", nil))
		return
	}
	var body struct {
		TierIndex     *int   `json:"tier_index"`
		Amount        string `json:"amount"`
		PaymentMethod string `json:"payment_method"`
		CouponCode    string `json:"coupon_code"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	method := strings.TrimSpace(body.PaymentMethod)
	if method == "" {
		method = payment.MethodMock
	}
	if !isCashMethod(method) {
		httpx.Fail(c, httpx.BadRequest("invalid_method", "请选择微信、支付宝或模拟支付"))
		return
	}
	var gw payment.Gateway
	if d.Gateways != nil {
		gw, _ = d.Gateways.Get(method)
	}
	if gw == nil || !gw.Configured() {
		httpx.Fail(c, httpx.BadRequest("method_unavailable", "当前支付方式不可用"))
		return
	}
	key, ok := requireIdempotencyKey(c)
	if !ok {
		return
	}

	title := "自定义充值"
	var payMinor, bonusMinor int64
	if body.TierIndex != nil {
		tiers := d.rechargeTiers(c)
		if *body.TierIndex < 0 || *body.TierIndex >= len(tiers) {
			httpx.Fail(c, httpx.BadRequest("invalid_tier", "充值档位无效，请重新选择"))
			return
		}
		t := tiers[*body.TierIndex]
		payMinor, bonusMinor, title = t.PayMinor, t.BonusMinor, t.Title
	} else {
		amount, err := money.ParseBalance(strings.TrimSpace(body.Amount))
		if err != nil || amount <= 0 {
			httpx.Fail(c, httpx.BadRequest("invalid_amount", "请填写有效的充值金额"))
			return
		}
		minMinor, maxMinor := d.customRange(c)
		if amount < minMinor || amount > maxMinor {
			httpx.Fail(c, httpx.BadRequest("amount_out_of_range",
				"自定义金额需在 "+money.FormatDecimal(minMinor)+" 与 "+
					money.FormatDecimal(maxMinor)+" 之间"))
			return
		}
		payMinor = amount
	}
	if payMinor <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_amount", "充值金额无效"))
		return
	}

	ctx := c.Request.Context()
	order, err := d.Orders.Create(ctx, payment.CreateInput{
		UserID: uid, ProductType: payment.ProductRecharge, AmountMinor: payMinor,
		Currency: "CNY", PaymentMethod: method,
		Note: map[string]any{
			"title": title, "paid_minor": payMinor, "bonus_minor": bonusMinor,
		},
		RequestKey: identRequestKey(key),
		CouponCode: body.CouponCode,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if order.Status == payment.StatusPaid {
		httpx.OK(c, gin.H{"order": orderView(order), "paid": true}, "已支付")
		return
	}
	res, err := gw.Create(ctx, payment.CreateRequest{
		Order: order, OutTradeNo: order.OrderNumber,
		Subject: "充值书币：" + title, Mode: "redirect", ClientIP: c.ClientIP(),
		// 网页支付完成后网关会把用户送回这里；必须是绝对地址。
		ReturnURL: d.returnURL("/recharge?paid=1&order=" + order.OrderNumber),
	})
	if err != nil {
		d.Log.Error("拉起支付失败", "order", order.OrderNumber, "err", err)
		httpx.Fail(c, httpx.Internal("拉起支付失败，请稍后重试"))
		return
	}
	if res.Paid {
		paid, _, err := d.Orders.MarkPaid(ctx, order.OrderNumber, method, "sync:"+gw.ID(), gw.ID())
		if err != nil {
			httpx.Fail(c, httpx.Internal("支付确认失败，请联系客服"))
			return
		}
		d.Orders.RunAfterPaid(ctx, paid)
		httpx.OK(c, gin.H{"order": orderView(paid), "paid": true}, "充值成功")
		return
	}
	httpx.OK(c, gin.H{
		"order":       orderView(order),
		"paid":        false,
		"mode":        res.Mode,
		"payment_url": res.PaymentURL,
		"code_url":    res.CodeURL,
	}, "订单已创建")
}

// identRequestKey 把请求头幂等键收敛成 orders.request_key 可接受的形态。
func identRequestKey(key string) string { return "recharge:" + key }

// isCashMethod 判断是否为可走网关的真金支付方式（余额/积分是同步扣款，
// 不用于充值）。
func isCashMethod(method string) bool {
	switch method {
	case payment.MethodWechat, payment.MethodAlipay, payment.MethodMock:
		return true
	}
	return false
}

// userView 是账号资料的对外投影。
//
// 与 public 包里的 publicUser 保持同一组字段：前端两个入口拿到同样的形状，
// 不必为「改资料后返回的用户」写第二套类型。
func userView(u *user.User) gin.H {
	if u == nil {
		return gin.H{}
	}
	return gin.H{
		"id": u.ID, "username": u.Username, "email": u.Email,
		"display_name": u.DisplayName, "avatar_attachment": u.AvatarAttachment,
		"bio": u.Bio, "website": u.Website, "created_at": u.CreatedAt,
		"email_verified": u.EmailVerifiedAt != nil,
	}
}
