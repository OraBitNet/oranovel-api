package schema

// paymentDomain：余额充值、会员、创作分成、推广返佣、收款接口、提现。
func paymentDomain() *Domain {
	return &Domain{
		Key:   "payment",
		Title: "支付&付费",
		Sections: map[string]*Section{
			"recharge": {
				Key: "recharge", Title: "余额充值", Version: "1.0.0",
				Groups: []Group{
					{Key: "balance", Title: "余额功能", Fields: []Field{
						switchField("enabled", "启用余额", true, ""),
						switchField("transfer_enabled", "允许余额转账", false, ""),
						numberField("transfer_fee", "转账手续费率(%)", 0, 0, 50, "向下取整。"),
						switchField("point_exchange", "允许余额兑换积分", true, ""),
						numberField("exchange_rate", "积分兑换比例", 1, 1, 1000, "充 1 元得到多少积分。"),
					}},
					{Key: "packages", Title: "充值选项", Fields: []Field{
						Field{Key: "tiers", Label: "充值套餐", Type: "list", Default: []any{}, Fields: []Field{
							inputField("title", "标题", "", "例如「入门包」。"),
							Field{Key: "pay_minor", Label: "支付金额（元）", Type: "money"},
							Field{Key: "bonus_minor", Label: "赠送余额（元）", Type: "money", Help: "到账 = 支付金额 + 赠送余额。"},
							switchField("enabled", "启用", true, ""),
						}},
						numberField("custom_min", "自定义最低 (元)", 1, 1, 100000, ""),
						numberField("custom_max", "自定义最高 (元)", 9999, 1, 1000000, ""),
						switchField("card_pass_enabled", "启用卡密充值", true, ""),
					}},
				},
			},
			"vip": {
				Key: "vip", Title: "VIP会员", Version: "1.0.0",
				Groups: []Group{
					{Key: "levels", Title: "会员等级", Fields: []Field{
						switchField("vip1_enabled", "启用一级会员", true, ""),
						inputField("vip1_name", "一级会员名称", "黄金会员", ""),
						switchField("vip2_enabled", "启用二级会员", true, ""),
						inputField("vip2_name", "二级会员名称", "钻石会员", ""),
						textareaField("vip1_equity", "一级权益", "全站资源折扣购买\n部分内容免费阅读", 3, "每行一条。"),
						textareaField("vip2_equity", "二级权益", "全站资源五折\n专属客服", 3, "每行一条。"),
					}},
					{Key: "renew", Title: "续费与兑换", Fields: []Field{
						switchField("points_exchange", "允许积分兑换会员", true, ""),
						numberField("points_vip1", "兑换一级所需积分", 5000, 0, 10000000, ""),
						numberField("points_vip2", "兑换二级所需积分", 10000, 0, 10000000, ""),
					}},
				},
			},
			"revenue": {
				Key: "revenue", Title: "创作分成", Version: "1.0.0",
				Groups: []Group{
					{Key: "basic", Title: "分成设置", Fields: []Field{
						switchField("enabled", "启用创作分成", true, ""),
						numberField("ordinary_ratio", "普通作者分成(%)", 50, 0, 100, ""),
						numberField("vip1_ratio", "一级会员作者分成(%)", 60, 0, 100, ""),
						numberField("vip2_ratio", "二级会员作者分成(%)", 70, 0, 100, ""),
						numberField("cycle_days", "结算周期（天）", 30, 0, 365, "0 表示即时结算。"),
					}},
				},
			},
			"affiliate": {
				Key: "affiliate", Title: "推广返佣", Version: "1.0.0",
				Groups: []Group{
					{Key: "basic", Title: "推广设置", Fields: []Field{
						switchField("enabled", "启用推广返佣", true, ""),
						selectField("attribution", "归因模式", "first_touch", []Option{
							{Label: "首次点击", Value: "first_touch"},
							{Label: "最后点击", Value: "last_touch"},
						}, ""),
						numberField("cookie_days", "推广 Cookie 有效期（天）", 30, 1, 365, ""),
						numberField("hold_days", "佣金观察期（天）", 0, 0, 90, "V1 即时入账，0 表示无观察期。"),
					}},
					{Key: "ratios", Title: "返佣比例", Fields: []Field{
						numberField("ratio_user", "普通推广人比例(%)", 10, 0, 100, ""),
						numberField("ratio_vip1", "一级会员推广人比例(%)", 15, 0, 100, ""),
						numberField("ratio_vip2", "二级会员推广人比例(%)", 20, 0, 100, ""),
						switchField("self_rebate", "允许自购返佣", false, ""),
					}},
				},
			},
			"gateway": {
				Key: "gateway", Title: "收款接口", Version: "1.0.0", Secret: true,
				Groups: []Group{
					{Key: "order", Title: "支付方式顺序", Desc: "收银台按这里的顺序展示已启用的支付方式。拖动调整，展开可改显示名称。", Fields: []Field{
						{Key: "method_order", Label: "支付方式", Type: "list", Default: []any{}, Fields: []Field{
							Field{Key: "key", Label: "标识", Type: "input", Help: "固定值：balance、points、wechat、alipay、mock。", Placeholder: "wechat"},
							inputField("label", "显示名称", "", "留空则用默认名称。"),
							switchField("enabled", "在收银台显示", true, ""),
						}},
					}},
					{Key: "enabled", Title: "启用接口", Fields: []Field{
						switchField("mock_enabled", "模拟支付（仅开发）", true, "生产环境请关闭。"),
						switchField("balance_enabled", "余额支付", true, ""),
						switchField("alipay_enabled", "支付宝", false, ""),
						switchField("wechat_enabled", "微信支付", false, ""),
						selectField("currency", "结算货币", "CNY", []Option{
							{Label: "人民币 CNY", Value: "CNY"},
						}, ""),
						switchField("auto_refund", "自动退款", false,
							"开启后后台退款会同时调用网关退款接口；微信退款仍需在商户平台手工发起。"),
					}},
					{Key: "alipay", Title: "支付宝", Fields: []Field{
						inputField("alipay_app_id", "App ID", "", "支付宝开放平台 → 应用详情。"),
						Field{Key: "alipay_private_key", Label: "应用私钥", Type: "textarea", Secret: true, Rows: 4,
							Help: "应用私钥（PKCS#8，含 BEGIN/END 行）。"},
						Field{Key: "alipay_public_key", Label: "支付宝公钥", Type: "textarea", Secret: true, Rows: 4,
							Help: "开放平台 → 应用公钥证书 → 支付宝公钥。用于回调验签，必填。"},
						inputField("alipay_notify_url", "回调地址", "",
							"留空则使用 站点地址/api/v1/user/payment/alipay/notify；必须是备案域名下的 HTTPS 地址。"),
						selectField("alipay_product", "支付方式", "page", []Option{
							{Label: "电脑网站支付（跳转）", Value: "page"},
							{Label: "手机网站支付（移动端）", Value: "wap"},
						}, "电脑网站支付需在开放平台签约「电脑网站支付」产品。"),
						switchField("alipay_sandbox", "使用沙箱", false, "仅联调使用，生产环境务必关闭。"),
					}},
					{Key: "wechat", Title: "微信支付", Fields: []Field{
						inputField("wechat_mch_id", "商户号", "", "微信支付商户平台 → 账户中心 → 商户信息。"),
						inputField("wechat_app_id", "AppID", "", "已与商户号绑定的公众号 / 开放平台 AppID。"),
						Field{Key: "wechat_api_v3_key", Label: "APIv3 密钥", Type: "input", Secret: true,
							Help: "商户平台 → 账户中心 → API 安全 → 设置 APIv3 密钥（32 位）。"},
						inputField("wechat_serial_no", "商户证书序列号", "", "商户 API 证书的序列号（40 位十六进制）。"),
						Field{Key: "wechat_private_key", Label: "商户私钥", Type: "textarea", Secret: true, Rows: 4,
							Help: "apiclient_key.pem 的完整内容（含 BEGIN/END 行）。"},
						inputField("wechat_notify_url", "回调地址", "",
							"留空则使用 站点地址/api/v1/user/payment/wechat/notify；必须是备案域名下的 HTTPS 地址。"),
						selectField("wechat_trade_type", "支付方式", "native", []Option{
							{Label: "Native 扫码（PC 端）", Value: "native"},
							{Label: "H5 网页支付（手机浏览器）", Value: "h5"},
						}, "Native 生成二维码扫码付款；H5 需在微信支付商户平台单独开通。"),
					}},
				},
			},
			"withdrawal": {
				Key: "withdrawal", Title: "提现策略", Version: "1.0.0",
				Groups: []Group{
					{Key: "basic", Title: "提现设置", Fields: []Field{
						switchField("enabled", "启用提现", true, ""),
						moneyField("min_amount", "最低提现金额", "50.00", ""),
						numberField("fee_rate", "手续费率(%)", 5, 0, 50, "向下取整，上限 50%。"),
						numberField("daily_count", "每日最多笔数", 3, 0, 100, "0 表示不限。"),
						moneyField("daily_limit", "每日提现上限", "500.00", ""),
						inputField("reset_time", "每日重置时间", "00:00", "HH:MM，按站点时区。"),
					}},
					{Key: "channels", Title: "收款渠道", Fields: []Field{
						switchField("channel_alipay", "支付宝", true, ""),
						switchField("channel_wechat", "微信", true, ""),
						switchField("channel_bank", "银行卡", false, ""),
					}},
				},
			},
		},
	}
}
