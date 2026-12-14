package api

import (
	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/withdraw"
)

// MyReferral 返回当前用户的推广码与归因统计。
//
// 推广功能关闭时直接 403：佣金记录器此时已经不记账，返回一个可用的推广码
// 会让用户看到一个「有码但永远没佣金」的界面，不如明说没开。
func (d *Deps) MyReferral(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	ctx := c.Request.Context()
	if !d.affiliateSettings(ctx).Enabled {
		httpx.Fail(c, httpx.Forbidden("affiliate_disabled", "推广功能未开启"))
		return
	}
	code, err := d.Affiliate.CodeFor(ctx, uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	var invited int64
	var commissionTotal int64
	_ = d.DB.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM affiliate_relations WHERE promoter_id = ? AND status = 'bound'", uid).Scan(&invited).Error
	_ = d.DB.WithContext(ctx).Raw(
		"SELECT COALESCE(SUM(original_amount_minor),0) FROM commissions WHERE promoter_id = ? AND status = 'credited'", uid).
		Scan(&commissionTotal).Error
	var pool int64
	_ = d.DB.WithContext(ctx).Raw(
		"SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = ? AND asset = 'commission'", uid).Scan(&pool).Error
	var debt int64
	_ = d.DB.WithContext(ctx).Raw(
		"SELECT COALESCE(debt_minor,0) FROM commission_debts WHERE user_id = ?", uid).Scan(&debt).Error
	// 链接必须是可直接发给好友的绝对地址：前端拿不到站点域名，拼一个
	// "/sign?ref=…" 出去，用户复制到聊天窗口里是打不开的。站点地址没配
	// （例如本地开发）时保留相对路径，前端按当前站点补齐。
	// 直接指向 /signup：老链接绕道 /sign?tab=signup，而那条重定向只搬 next、
	// 不搬 ref，推广码会在跳转里丢掉。
	link := "/signup?ref=" + code
	if base := d.siteURL(); base != "" {
		link = base + link
	}
	httpx.OK(c, gin.H{
		"code":             code,
		"link":             link,
		"invited":          invited,
		"commission_total": money.FormatDecimal(commissionTotal),
		"commission_pool":  money.FormatDecimal(pool),
		"commission_debt":  money.FormatDecimal(debt),
	}, "")
}

// MyCommissions 当前用户的佣金明细。
func (d *Deps) MyCommissions(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	page, size := httpx.Paginate(c)
	items := []map[string]any{}
	q := d.DB.WithContext(c.Request.Context()).Table("commissions").
		Where("promoter_id = ?", uid)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	if err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&items).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// MyWithdrawals 当前用户的提现记录。
func (d *Deps) MyWithdrawals(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	page, size := httpx.Paginate(c)
	items, total, err := d.Withdrawals.List(c.Request.Context(), withdraw.ListFilter{
		UserID: uid, Status: c.Query("status"), Page: page, PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// CreateWithdrawal 用户申请提现。
func (d *Deps) CreateWithdrawal(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	var body struct {
		Source       string         `json:"source"`
		Amount       string         `json:"amount"`
		Method       string         `json:"method"`
		Account      map[string]any `json:"account"`
		OperationKey string         `json:"operation_key"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	gross, err := money.ParseBalance(body.Amount)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_amount", "金额格式无效"))
		return
	}
	if body.OperationKey == "" {
		body.OperationKey = c.GetHeader("Idempotency-Key")
	}
	res, err := d.Withdrawals.Create(c.Request.Context(), withdraw.CreateInput{
		UserID: uid, Source: body.Source, GrossMinor: gross,
		Method: body.Method, Account: body.Account, OperationKey: body.OperationKey,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"withdrawal": res.Withdrawal,
		"replayed":   res.Replayed,
		"net":        money.FormatDecimal(res.Withdrawal.NetMinor),
		"fee":        money.FormatDecimal(res.Withdrawal.FeeMinor),
	}, "提现申请已提交")
}

// AdminListWithdrawals 后台提现列表。
func (d *Deps) AdminListWithdrawals(c *gin.Context) {
	page, size := httpx.Paginate(c)
	items, total, err := d.Withdrawals.List(c.Request.Context(), withdraw.ListFilter{
		Status: c.Query("status"), Source: c.Query("source"), Page: page, PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	views := make([]gin.H, 0, len(items))
	for i := range items {
		views = append(views, withdrawalView(&items[i]))
	}
	httpx.OK(c, httpx.NewPage(views, total, page, size), "")
}

// AdminSetWithdrawalStatus 后台处理提现。
func (d *Deps) AdminSetWithdrawalStatus(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var body struct {
		Status       string `json:"status"`
		Note         string `json:"note"`
		OperationKey string `json:"operation_key"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if body.OperationKey == "" {
		body.OperationKey = c.GetHeader("Idempotency-Key")
	}
	w, err := d.Withdrawals.ChangeStatus(c.Request.Context(), id, body.Status, body.Note, body.OperationKey)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"withdrawal": withdrawalView(w)}, "已更新")
}

// AdminListCommissions 后台佣金列表。
func (d *Deps) AdminListCommissions(c *gin.Context) {
	page, size := httpx.Paginate(c)
	q := d.DB.WithContext(c.Request.Context()).Table("commissions")
	if s := c.Query("status"); s != "" {
		q = q.Where("status = ?", s)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	items := []map[string]any{}
	if err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&items).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

func withdrawalView(w *withdraw.Withdrawal) gin.H {
	return gin.H{
		"id": w.ID, "withdrawal_number": w.WithdrawalNumber, "user_id": w.UserID,
		"source": w.Source, "status": w.Status, "method": w.Method,
		"gross": money.FormatDecimal(w.GrossMinor), "fee": money.FormatDecimal(w.FeeMinor),
		"net":          money.FormatDecimal(w.NetMinor),
		"account_info": w.AccountInfo, "note": w.Note,
		"created_at": w.CreatedAt, "processed_at": w.ProcessedAt,
	}
}
