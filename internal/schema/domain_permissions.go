package schema

// permissionsDomain：前台能力矩阵、人机验证与上传限制。
//
// 「评论审核」一节已移除：其中的 comment_policy / hourly_limit / blocked_words
// 等字段从未被任何代码读取，真正生效的审核链路由 internal/moderation
// （moderation_words 词库 + L1 自动机）驱动，对应后台「推荐与审核」分组。
// 保留一份不生效的开关只会误导管理员。
func permissionsDomain() *Domain {
	return &Domain{
		Key:   "permissions",
		Title: "功能&权限",
		Sections: map[string]*Section{
			"capabilities": {
				Key: "capabilities", Title: "基本权限", Version: "1.0.0",
				Groups: []Group{
					{Key: "notice", Title: "说明", Fields: []Field{
						Field{Key: "_capabilities_notice", Label: "", Type: "alert", Help: "能力矩阵通过 /api/v1/admin/permissions/capabilities 读写，不使用此表单。"},
					}},
				},
			},
			"login": {
				Key: "login", Title: "人机验证", Version: "1.0.0", Secret: true,
				Groups: []Group{
					{Key: "captcha", Title: "验证码", Fields: []Field{
						switchField("enabled", "启用验证码", false, ""),
						selectField("provider", "服务商", "none", []Option{
							{Label: "不启用", Value: "none"},
							{Label: "腾讯云", Value: "tencent"},
							{Label: "阿里云", Value: "aliyun"},
							{Label: "Cloudflare Turnstile", Value: "cloudflare"},
							{Label: "极验", Value: "geetest"},
						}, ""),
						Field{Key: "site_key", Label: "Site Key", Type: "input", Secret: true},
						Field{Key: "secret_key", Label: "Secret Key", Type: "input", Secret: true},
					}},
					{Key: "scenes", Title: "启用场景", Fields: []Field{
						switchField("scene_login", "登录", false, ""),
						switchField("scene_register", "注册", true, ""),
						switchField("scene_comment", "评论", true, ""),
						switchField("scene_download", "下载", false, ""),
						switchField("scene_signin", "签到", false, ""),
					}},
				},
			},
			"attachment": {
				Key: "attachment", Title: "附件配置", Version: "1.0.0",
				Groups: []Group{
					{Key: "upload", Title: "上传限制", Fields: []Field{
						numberField("image_max_mb", "图片上限 (MB)", 5, 1, 200, ""),
						numberField("file_max_mb", "文件上限 (MB)", 30, 1, 4096, ""),
						inputField("allowed_ext", "允许的扩展名", "jpg,jpeg,png,gif,webp,zip,rar,7z,pdf", "逗号分隔。"),
						switchField("image_compress", "上传后压缩图片", true, ""),
					}},
					{Key: "avatar", Title: "头像与封面", Fields: []Field{
						numberField("avatar_size", "头像尺寸 (px)", 200, 64, 1024, ""),
						// 作品封面是 3:4 竖版：默认 600×800 与前台书籍卡片的
						// 72×96 容器同比例，上传后由服务端居中裁剪。
						numberField("cover_width", "作品封面宽 (px)", 600, 300, 4096, ""),
						numberField("cover_height", "作品封面高 (px)", 800, 100, 2048, ""),
					}},
				},
			},
		},
	}
}
