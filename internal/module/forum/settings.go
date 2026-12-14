package forum

import "git.orabit.net/orabit/oranovel-api/internal/schema"

// SettingsDomain 返回论坛设置域。
//
// 论坛现在只服务「书友圈」：每本书 1:1 绑定一个由系统懒创建的版块，
// 没有公共论坛首页、没有用户建版块、没有版主申请与付费主题。
// 因此这里只保留书圈帖子流真正读取的项：
//   - 版块/主题称呼；
//   - 发帖与回复审核、每日发帖上限、标题与正文长度；
//   - 主题/回复列表分页、发帖需先关注；
//   - 评分、收藏、投票、问答、回复点赞开关；
//   - 发帖与回复的积分/经验奖励。
//
// 每个字段都对应 service.go 里的一次读取；不读取的开关不放出来，
// 避免后台出现「拨了没反应」的配置。
func SettingsDomain() *schema.Domain {
	return &schema.Domain{
		Key:   "forum",
		Title: "书友圈",
		Sections: map[string]*schema.Section{
			"publishing": {
				Key: "publishing", Title: "版块与发布", Version: "1.0.0",
				Groups: []schema.Group{
					{Key: "basic", Title: "文案", Fields: []schema.Field{
						{Key: "plate_name", Label: "版块称呼", Type: "input", Default: "版块"},
						{Key: "topic_name", Label: "主题称呼", Type: "input", Default: "主题"},
					}},
					{Key: "moderation", Title: "审核与限制", Fields: []schema.Field{
						{Key: "topic_review", Label: "发帖需审核", Type: "switch", Default: false,
							Help: "开启后普通用户发帖进入待审核队列。"},
						{Key: "reply_review", Label: "回复需审核", Type: "switch", Default: false},
						{Key: "daily_topic_limit", Label: "每人每日发帖上限", Type: "number", Default: int64(20),
							Min: i64(0), Max: i64(500), Help: "0 表示不限。"},
						{Key: "title_min", Label: "标题最短长度", Type: "number", Default: int64(2), Min: i64(1), Max: i64(50)},
						{Key: "title_max", Label: "标题最长长度", Type: "number", Default: int64(120), Min: i64(10), Max: i64(255)},
						{Key: "content_max", Label: "正文最长长度", Type: "number", Default: int64(50000), Min: i64(1000), Max: i64(200000)},
					}},
				},
			},
			"engagement": {
				Key: "engagement", Title: "互动", Version: "1.0.0",
				Groups: []schema.Group{
					{Key: "feature", Title: "功能开关", Fields: []schema.Field{
						{Key: "score_enabled", Label: "启用评分", Type: "switch", Default: true},
						{Key: "favorite_enabled", Label: "启用收藏", Type: "switch", Default: true},
						{Key: "vote_enabled", Label: "启用投票主题", Type: "switch", Default: true},
						{Key: "question_enabled", Label: "启用问答主题", Type: "switch", Default: true},
						{Key: "reply_like_enabled", Label: "启用回复点赞", Type: "switch", Default: true},
					}},
					{Key: "vote", Title: "投票", Fields: []schema.Field{
						{Key: "vote_max_options", Label: "最多选项数", Type: "number", Default: int64(10), Min: i64(2), Max: i64(20)},
					}},
					{Key: "reply", Title: "回复", Fields: []schema.Field{
						{Key: "reply_page_size", Label: "每页回复数", Type: "number", Default: int64(20), Min: i64(5), Max: i64(100)},
						{Key: "reply_min", Label: "回复最短字数", Type: "number", Default: int64(2), Min: i64(1), Max: i64(50)},
						{Key: "reply_max", Label: "回复最长字数", Type: "number", Default: int64(10000), Min: i64(100), Max: i64(50000)},
					}},
				},
			},
			"reward": {
				Key: "reward", Title: "积分与等级", Version: "1.0.0",
				Groups: []schema.Group{
					{Key: "points", Title: "积分奖励", Fields: []schema.Field{
						{Key: "reward_enabled", Label: "启用发帖/回复奖励", Type: "switch", Default: true},
						{Key: "topic_points", Label: "发主题得积分", Type: "number", Default: int64(5), Min: i64(0), Max: i64(1000)},
						{Key: "topic_exp", Label: "发主题得经验", Type: "number", Default: int64(10), Min: i64(0), Max: i64(10000)},
						{Key: "reply_points", Label: "回复得积分", Type: "number", Default: int64(2), Min: i64(0), Max: i64(1000)},
						{Key: "reply_exp", Label: "回复得经验", Type: "number", Default: int64(3), Min: i64(0), Max: i64(10000)},
						{Key: "essence_bonus", Label: "精华帖额外经验", Type: "number", Default: int64(20), Min: i64(0), Max: i64(10000)},
						{Key: "adopt_bonus", Label: "回答被采纳额外积分", Type: "number", Default: int64(10), Min: i64(0), Max: i64(1000)},
					}},
				},
			},
			"display": {
				Key: "display", Title: "显示", Version: "1.0.0",
				Groups: []schema.Group{
					{Key: "list", Title: "列表", Fields: []schema.Field{
						{Key: "topic_page_size", Label: "主题每页数量", Type: "number", Default: int64(20), Min: i64(5), Max: i64(100)},
					}},
					{Key: "access", Title: "访问", Fields: []schema.Field{
						{Key: "following_required_to_post", Label: "发帖需先关注版块", Type: "switch", Default: false},
					}},
				},
			},
		},
	}
}

func i64(v int64) *int64 { return &v }
