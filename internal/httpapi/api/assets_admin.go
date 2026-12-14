package api

import (
	"context"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// AdminListAccounts 余额/积分账户列表。
func (d *Deps) AdminListAccounts(c *gin.Context) {
	page, size := httpx.Paginate(c)
	asset := c.Query("asset")
	if asset == "" {
		// 读者侧的主资产是真金书币；balance 是创作者与服务商的收益科目。
		asset = string(money.AssetCoinsPaid)
	}
	q := d.DB.WithContext(c.Request.Context()).Table("ledger_accounts").
		Select("ledger_accounts.user_id, ledger_accounts.asset, ledger_accounts.balance_minor, ledger_accounts.version, ledger_accounts.updated_at, users.username, users.display_name").
		Joins("LEFT JOIN users ON users.id = ledger_accounts.user_id").
		Where("ledger_accounts.asset = ?", asset)
	if kw := c.Query("keyword"); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("users.username ILIKE ? OR users.display_name ILIKE ?", like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	var rows []struct {
		UserID       int64  `json:"user_id"`
		Asset        string `json:"asset"`
		BalanceMinor int64  `json:"balance_minor"`
		Version      int64  `json:"version"`
		Username     string `json:"username"`
		DisplayName  string `json:"display_name"`
	}
	if err := q.Order("ledger_accounts.balance_minor DESC").Offset((page - 1) * size).Limit(size).Scan(&rows).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	items := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		items = append(items, gin.H{
			"user_id": r.UserID, "username": r.Username, "display_name": r.DisplayName,
			"asset": r.Asset, "balance_minor": r.BalanceMinor,
			"balance": money.FormatAssetMust(money.AssetType(r.Asset), r.BalanceMinor),
			"version": r.Version,
		})
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// AdminAdjustAsset 后台调整用户余额/积分（正数入账，负数扣减）。
//
// POST /admin/assets/accounts/:user_id/adjust  {asset, delta_minor, remark}
func (d *Deps) AdminAdjustAsset(c *gin.Context) {
	userID, ok := parseID(c.Param("user_id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	var body struct {
		Asset      string `json:"asset"`
		DeltaMinor int64  `json:"delta_minor"`
		Delta      string `json:"delta"` // 兼容十进制输入
		Remark     string `json:"remark"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	asset := money.AssetType(body.Asset)
	if !asset.Valid() {
		httpx.Fail(c, httpx.BadRequest("invalid_asset", "资产类型无效"))
		return
	}
	// 赠币余额由 user_bonus_coin_lots 批次背书，手工调整会立刻破坏
	// 「账户余额 == SUM(active 批次 remaining_coins)」不变量。
	// 发放必须走 ledger.GrantBonusCoins（带 expires_at），扣减必须走 FIFO 消费或过期冲正。
	if asset.IsLotBacked() {
		httpx.Fail(c, httpx.BadRequest("bonus_asset_requires_grant", "赠币不支持手工调整，请通过活动发奖发放"))
		return
	}
	delta := body.DeltaMinor
	if delta == 0 && body.Delta != "" {
		parsed, err := money.ParseAsset(asset, body.Delta)
		if err != nil {
			httpx.Fail(c, httpx.BadRequest("invalid_amount", "金额格式无效"))
			return
		}
		delta = parsed
	}
	if delta == 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_amount", "调整金额不能为 0"))
		return
	}
	actor := middleware.UserID(c)
	entryType := "credit"
	if delta < 0 {
		entryType = "admin_debit"
	} else {
		entryType = "admin_credit"
	}
	opKey := ledgerKeyForAdjust(actor, userID, asset, delta)
	res, err := d.Ledger.Post(c.Request.Context(), &ledger.Command{
		OperationKey: opKey,
		Reason:       "admin_adjustment",
		Entries: []ledger.Entry{{
			UserID: userID, Asset: string(asset), DeltaMinor: delta, EntryType: entryType,
			Remark: body.Remark,
		}},
		ActorUserID: actor,
	}, ledger.Options{ActorIP: c.ClientIP(), ActorUA: c.Request.UserAgent()})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"user_id": userID, "asset": string(asset),
		"balance_minor": res.Balance(userID, string(asset)),
		"balance":       money.FormatAssetMust(asset, res.Balance(userID, string(asset))),
		"flow_number":   res.FlowNumber,
	}, "调整成功")
}

// AdminListLedger 资金流水列表。
func (d *Deps) AdminListLedger(c *gin.Context) {
	page, size := httpx.Paginate(c)
	q := d.DB.WithContext(c.Request.Context()).Table("ledger_transactions")
	if reason := c.Query("reason"); reason != "" {
		q = q.Where("reason = ?", reason)
	}
	if kw := c.Query("keyword"); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("operation_key ILIKE ? OR ref_key ILIKE ?", like, like)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	rows := []map[string]any{}
	if err := q.Order("id DESC").Offset((page - 1) * size).Limit(size).Find(&rows).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(rows, total, page, size), "")
}

// AdminReconcile 账本对账：账户余额必须等于该资产最后一条分录快照。
func (d *Deps) AdminReconcile(c *gin.Context) {
	type diff struct {
		UserID       int64  `json:"user_id"`
		Asset        string `json:"asset"`
		BalanceMinor int64  `json:"balance_minor"`
		LastAfter    int64  `json:"last_after"`
	}
	var diffs []diff
	err := d.DB.WithContext(context.Background()).Raw(`
		SELECT a.user_id, a.asset, a.balance_minor, last.balance_after_minor AS last_after
		FROM ledger_accounts a
		JOIN LATERAL (
			SELECT balance_after_minor FROM ledger_entries e
			WHERE e.user_id = a.user_id AND e.asset = a.asset
			ORDER BY e.id DESC LIMIT 1
		) last ON true
		WHERE a.balance_minor <> last.balance_after_minor`).Scan(&diffs).Error
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"differences": len(diffs), "items": diffs}, "对账已完成")
}

func ledgerKeyForAdjust(actor, userID int64, asset money.AssetType, delta int64) string {
	// 后台调整使用唯一键，避免把两次不同金额的调整误判为重放。
	return "admin-adjust:" + money.NewNumber(nowUTC(), nil)
}

func nowUTC() time.Time { return time.Now().UTC() }
