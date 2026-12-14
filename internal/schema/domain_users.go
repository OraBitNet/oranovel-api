package schema

// usersDomain：注册登录、第三方登录、用户功能、通知、短信与认证。
func usersDomain() *Domain {
	return &Domain{
		Key:   "users",
		Title: "用户&互动",
		Sections: map[string]*Section{
			"auth": {
				Key: "auth", Title: "注册登录", Version: "1.0.0",
				Groups: []Group{
					{Key: "register", Title: "注册设置", Fields: []Field{
						switchField("registration_enabled", "开放注册", true, ""),
						switchField("close_signin", "关闭账号登录", false, "只剩第三方登录时使用。"),
						selectField("verify_type", "注册验证方式", "none", []Option{
							{Label: "无需验证", Value: "none"},
							{Label: "邮箱验证", Value: "email"},
							{Label: "手机验证", Value: "phone"},
							{Label: "邮箱或手机", Value: "email_phone"},
						}, "开启后新用户需先完成验证。"),
						switchField("omit_password_confirm", "省略确认密码", false, ""),
						numberField("password_min", "密码最短长度", 6, 6, 64, ""),
						numberField("password_max", "密码最长长度", 128, 32, 256, ""),
						// 默认开启：站点已有 /terms 与 /privacy，且「付费 + UGC」
						// 的合规基线要求注册时取得同意。关掉后注册不再要求勾选，
						// 也不会写入同意留痕——这是管理员的显式选择。
						switchField("agreement_required", "必须同意用户协议", true, ""),
						inputField("agreement_url", "用户协议链接", "", "留空时指向站内 /terms；需要指向外部托管页时填完整地址。"),
						inputField("privacy_url", "隐私政策链接", "", "留空时指向站内 /privacy。"),
					}},
					{Key: "login", Title: "登录与安全", Fields: []Field{
						switchField("phone_login", "允许手机号登录", false,
							"开启后登录页出现手机号入口，前提是「短信接口」已配好服务商。"),
						// 默认开启：登录页主路径是验证码，关掉时前端自动
						// 落到密码登录，不会出现两个入口都空的情况。
						// 这一项同时管邮箱与手机号两条验证码路径。
						switchField("passwordless", "验证码免密登录", true,
							"关闭后邮箱与手机号的验证码登录都不再出现。"),
						numberField("login_fail_limit", "登录失败次数上限", 10, 0, 100, "0 表示不限。"),
						numberField("login_lock_minutes", "锁定时长（分钟）", 15, 1, 1440, ""),
						numberField("session_days", "前台登录保持（天）", 30, 1, 365, ""),
					}},
					{Key: "referral", Title: "推广注册", Fields: []Field{
						switchField("referral_enabled", "启用推广码注册", false,
							"关闭时注册页不显示推广码，任何提交上来的推广码一律忽略。"),
						withDepends(selectField("register_field", "注册页推广码", "hidden", []Option{
							{Label: "隐藏", Value: "hidden"},
							{Label: "可选", Value: "optional"},
							{Label: "必填", Value: "required"},
						}, "「隐藏」时读者仍可通过带 ?ref= 的推广链接注册，归因照常生效。"),
							"referral_enabled", true),
						withDepends(switchField("invite_required", "注册必须填写邀请码", false,
							"与推广码是两回事：邀请码由后台批量生成、可带奖励与次数上限；推广码是每位读者自己的分佣码。"),
							"referral_enabled", true),
					}},
				},
			},
			"oauth": {
				Key: "oauth", Title: "第三方登录", Version: "1.0.0", Secret: true,
				Groups: []Group{
					{Key: "github", Title: "GitHub", Fields: []Field{
						switchField("github_enabled", "启用 GitHub 登录", false, ""),
						inputField("github_client_id", "Client ID", "", ""),
						Field{Key: "github_client_secret", Label: "Client Secret", Type: "input", Secret: true},
					}},
					{Key: "gitee", Title: "Gitee", Fields: []Field{
						switchField("gitee_enabled", "启用 Gitee 登录", false, ""),
						inputField("gitee_client_id", "Client ID", "", ""),
						Field{Key: "gitee_client_secret", Label: "Client Secret", Type: "input", Secret: true},
					}},
					{Key: "qq", Title: "QQ", Fields: []Field{
						switchField("qq_enabled", "启用 QQ 登录", false, ""),
						inputField("qq_app_id", "App ID", "", ""),
						Field{Key: "qq_app_key", Label: "App Key", Type: "input", Secret: true},
					}},
					{Key: "google", Title: "Google", Fields: []Field{
						switchField("google_enabled", "启用 Google 登录", false, ""),
						inputField("google_client_id", "Client ID", "", ""),
						Field{Key: "google_client_secret", Label: "Client Secret", Type: "input", Secret: true},
					}},
				},
			},
			"passkey": {
				Key: "passkey", Title: "通行密钥", Version: "1.0.0",
				Groups: []Group{
					{Key: "basic", Title: "基本设置", Fields: []Field{
						switchField("enabled", "启用通行密钥", false,
							"关闭后登录页不显示通行密钥入口，已绑定的钥匙仍然保留。"),
						inputField("rp_display_name", "显示名称", "",
							"浏览器弹出的对话框里显示的站点名，留空用站点名称。"),
						inputField("rp_id", "RP ID", "",
							"浏览器据此判断凭据归属的域名，必须是站点域名，不带协议与端口，例如 oranovel.example.com。留空则按前端地址自动推导。"),
						inputField("origins", "允许的来源", "",
							"允许发起通行密钥的 Origin，多个用英文逗号分隔，例如 https://oranovel.example.com,https://www.oranovel.example.com。留空则按前端地址自动推导。"),
						switchField("allow_insecure_origin", "允许 http 来源", false,
							"仅本地开发需要。生产环境开启会让任意 http 站点都能发起通行密钥请求。"),
						selectField("user_verification", "用户验证", "preferred", []Option{
							{Label: "首选（有指纹/面容就要求）", Value: "preferred"},
							{Label: "必须", Value: "required"},
							{Label: "不建议", Value: "discouraged"},
						}, "推荐「首选」：设备支持时要求生物识别，老设备仍可登录。"),
						selectField("attachment_preference", "认证器类型", "", []Option{
							{Label: "不限", Value: ""},
							{Label: "仅本机（平台认证器）", Value: "platform"},
							{Label: "仅跨设备（安全密钥/手机）", Value: "cross-platform"},
						}, ""),
					}},
				},
			},
			"features": {
				Key: "features", Title: "用户功能", Version: "1.0.0",
				Groups: []Group{
					{Key: "profile", Title: "资料", Fields: []Field{
						switchField("allow_avatar", "允许修改头像", true, ""),
						switchField("allow_cover", "允许修改封面", true, ""),
						switchField("allow_signature", "允许个性签名", true, ""),
						textareaField("default_signature", "默认签名", "", 2, ""),
					}},
					{Key: "social", Title: "互动", Fields: []Field{
						switchField("follows_enabled", "启用关注", true, ""),
						switchField("comments_enabled", "启用评论", true, ""),
					}},
				},
			},
			"credits": {
				Key: "credits", Title: "积分规则", Version: "1.0.0",
				Groups: []Group{
					{Key: "basic", Title: "积分基础", Fields: []Field{
						switchField("enabled", "启用积分", true, ""),
						inputField("name", "积分名称", "积分", ""),
						switchField("transfer_enabled", "允许积分转账", false, ""),
						numberField("transfer_min", "最低转账积分", 1, 0, 1000000, ""),
						numberField("transfer_fee", "转账手续费率(%)", 0, 0, 50, "向下取整。"),
					}},
					{Key: "earn", Title: "获取积分", Fields: []Field{
						numberField("sign_in", "每日签到", 1, 0, 1000, ""),
						numberField("sign_up", "注册奖励", 10, 0, 1000, ""),
						numberField("daily_limit", "每日获取上限", 50, 0, 100000, "0 表示不限。"),
					}},
					{Key: "signin", Title: "签到", Fields: []Field{
						switchField("signin_enabled", "启用签到", true, ""),
						textareaField("streak_bonus", "连签奖励", "3:2\n7:5\n30:30", 3, "格式：天数:额外积分，每行一条。"),
					}},
				},
			},
			"verify": {
				Key: "verify", Title: "身份认证", Version: "1.0.0",
				Groups: []Group{
					{Key: "basic", Title: "认证规则", Fields: []Field{
						switchField("enabled", "启用实名认证", true, "V1 仅人工审核。"),
						switchField("allow_apply", "允许用户提交申请", true, ""),
						numberField("minimum_level", "最低等级要求", 0, 0, 10, "0 表示不限。"),
						textareaField("notice", "申请须知", "请上传清晰的证件照，审核一般在 1-3 个工作日内完成。", 4, ""),
					}},
				},
			},
			"notifications": {
				Key: "notifications", Title: "消息通知", Version: "1.0.0",
				Groups: []Group{
					{Key: "basic", Title: "通知设置", Fields: []Field{
						switchField("inbox_enabled", "启用站内信", true, ""),
						switchField("email_enabled", "启用邮件通知", false, ""),
						numberField("read_retention_days", "已读保留（天）", 30, 1, 3650, ""),
						numberField("unread_retention_days", "未读保留（天）", 180, 1, 3650, ""),
						numberField("keep_per_user", "每用户最多保留", 200, 10, 10000, ""),
					}},
					{Key: "events", Title: "通知事件", Fields: []Field{
						switchField("notify_order_paid", "订单支付通知", true, ""),
						switchField("notify_withdraw", "提现结果通知", true, ""),
						switchField("notify_ticket", "工单回复通知", true, ""),
						switchField("notify_refund", "退款通知", true, ""),
					}},
				},
			},
			"sms": {
				Key: "sms", Title: "短信接口", Version: "1.0.0", Secret: true,
				Groups: []Group{
					{Key: "provider", Title: "服务商", Fields: []Field{
						selectField("provider", "短信服务商", "none", []Option{
							{Label: "不启用", Value: "none"},
							{Label: "阿里云", Value: "aliyun"},
							{Label: "腾讯云", Value: "tencent"},
						}, "启用后登录页才会出现手机号验证码入口。"),
						inputField("sign_name", "短信签名", "", ""),
						inputField("template_code", "验证码模板", "",
							"阿里云填模板 CODE，腾讯云填模板 ID；模板变量名固定为 code。"),
						inputField("app_id", "应用 ID", "",
							"腾讯云的 SmsSdkAppId；阿里云留空。"),
						inputField("region", "地域", "ap-guangzhou",
							"腾讯云短信地域，例如 ap-guangzhou；阿里云固定 cn-hangzhou。"),
						Field{Key: "access_key", Label: "AccessKey", Type: "input", Secret: true},
						Field{Key: "access_secret", Label: "AccessSecret", Type: "input", Secret: true},
						numberField("code_ttl_minutes", "验证码有效期（分钟）", 5, 1, 60, ""),
					}},
				},
			},
			"report": {
				Key: "report", Title: "禁封/举报", Version: "1.0.0",
				Groups: []Group{
					{Key: "report", Title: "举报", Fields: []Field{
						switchField("report_enabled", "启用举报", true, ""),
						textareaField("reasons", "预置理由", "广告推广\n违规内容\n侵权\n其他", 4, "每行一条。"),
					}},
					{Key: "restrict", Title: "限制与封禁", Fields: []Field{
						switchField("ban_enabled", "启用封禁", true, ""),
						switchField("appeal_enabled", "允许申诉", true, ""),
					}},
				},
			},
			"level": {
				Key: "level", Title: "用户等级", Version: "1.0.0",
				Groups: []Group{
					{Key: "basic", Title: "等级规则", Fields: []Field{
						switchField("enabled", "启用用户等级", true, ""),
						numberField("max_level", "最高等级", 10, 1, 30, ""),
						switchField("auto_upgrade", "自动升级", true, "关闭后经验照常累加，但等级只能由后台调整。"),
						numberField("daily_exp_cap", "每日经验上限", 100, 0, 1000000, "0 表示不限。"),
						numberField("daily_points_cap", "每日积分上限", 100, 0, 1000000, "0 表示不限。"),
						textareaField("thresholds", "等级经验阈值", "2:500\n3:1500\n4:3000\n5:5000",
							4, "格式：等级:累计经验，每行一条；留空使用默认阈值 (N-1)×500×N。后台「等级与勋章」页有可视化编辑器。"),
					}},
				},
			},
		},
	}
}
