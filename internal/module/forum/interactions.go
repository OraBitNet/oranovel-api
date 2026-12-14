package forum

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/level"
)

// levelAwardInput 构造一次论坛奖励。
func levelAwardInput(userID int64, refType string, refID int64, refKey string, exp, points int64) level.AwardInput {
	return level.AwardInput{
		UserID: userID, Reason: refType, RefType: refType, RefID: refID,
		RefKey: refKey, Exp: exp, Points: points,
	}
}

// maybeCheckBadges 在奖励发放后顺带检查勋章。
//
// 同步调用：CheckBadges 自带 10 分钟节流，命中窗口时只有一条 SELECT，
// 代价可以忽略；起 goroutine 会丢掉请求 context，反而更容易出问题。
func (s *Service) maybeCheckBadges(ctx context.Context, userID int64) {
	if s == nil || s.levels == nil || userID <= 0 {
		return
	}
	if _, err := s.levels.CheckBadges(ctx, userID); err != nil {
		s.log.Warn("勋章检查失败", "user_id", userID, "err", err)
	}
}

// lookupUserNames 批量查询用户名（展示用显示名优先）。
func lookupUserNames(ctx context.Context, db *gorm.DB, ids map[int64]bool) map[int64]string {
	out := map[int64]string{}
	if len(ids) == 0 || db == nil {
		return out
	}
	list := make([]int64, 0, len(ids))
	for id := range ids {
		if id > 0 {
			list = append(list, id)
		}
	}
	if len(list) == 0 {
		return out
	}
	var rows []struct {
		ID          int64
		Username    string
		DisplayName string
	}
	if err := db.WithContext(ctx).Raw(
		"SELECT id, username, display_name FROM users WHERE id IN ? AND deleted_at IS NULL", list).
		Scan(&rows).Error; err != nil {
		return out
	}
	for _, r := range rows {
		name := r.DisplayName
		if strings.TrimSpace(name) == "" {
			name = r.Username
		}
		out[r.ID] = name
	}
	return out
}

// ScoreTopic 评分（-1/0/1 切换）。返回最新分数与本人选择。
func (s *Service) ScoreTopic(ctx context.Context, topicID, userID int64, value int16) (score int64, mine int16, err error) {
	if userID <= 0 {
		return 0, 0, httpx.Unauthorized("请先登录")
	}
	if !s.Settings(ctx).ScoreEnabled {
		return 0, 0, httpx.Forbidden("score_disabled", "评分功能已关闭")
	}
	if value != 1 && value != -1 && value != 0 {
		return 0, 0, httpx.BadRequest("invalid_value", "评分值无效")
	}
	t, err := s.topicByID(ctx, topicID)
	if err != nil {
		return 0, 0, err
	}
	if t.UserID == userID {
		return 0, 0, httpx.BadRequest("self_score", "不能给自己的主题评分")
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var old int16
		row := tx.Raw("SELECT value FROM forum_topic_votes WHERE topic_id = ? AND user_id = ?", topicID, userID).
			Row()
		var scanVal *int16
		if err := row.Scan(&scanVal); err == nil && scanVal != nil {
			old = *scanVal
		}
		delta := int64(value) - int64(old)
		if value == 0 {
			if err := tx.Exec("DELETE FROM forum_topic_votes WHERE topic_id = ? AND user_id = ?", topicID, userID).Error; err != nil {
				return err
			}
		} else {
			if err := tx.Exec(`
				INSERT INTO forum_topic_votes (topic_id, user_id, value) VALUES (?, ?, ?)
				ON CONFLICT (topic_id, user_id) DO UPDATE SET value = EXCLUDED.value`,
				topicID, userID, value).Error; err != nil {
				return err
			}
		}
		if delta != 0 {
			if err := tx.Exec("UPDATE forum_topics SET score = score + ? WHERE id = ?", delta, topicID).Error; err != nil {
				return err
			}
		}
		mine = value
		return tx.Raw("SELECT score FROM forum_topics WHERE id = ?", topicID).Scan(&score).Error
	})
	if err == nil && s.events != nil {
		s.events.Publish(ctx, event.TopicForumTopicScored, map[string]any{
			"topic_id": topicID, "user_id": userID, "value": value,
		})
	}
	return score, mine, err
}

// myTopicScore 读取本人对主题的评分。
func (s *Service) myTopicScore(ctx context.Context, topicID, userID int64) int16 {
	if userID <= 0 {
		return 0
	}
	var v int16
	_ = s.db.WithContext(ctx).Raw(
		"SELECT value FROM forum_topic_votes WHERE topic_id = ? AND user_id = ?", topicID, userID).Scan(&v).Error
	return v
}

// FavoriteTopic 收藏/取消收藏（幂等切换）。
func (s *Service) FavoriteTopic(ctx context.Context, topicID, userID int64) (favorited bool, count int64, err error) {
	if userID <= 0 {
		return false, 0, httpx.Unauthorized("请先登录")
	}
	if !s.Settings(ctx).FavoriteEnabled {
		return false, 0, httpx.Forbidden("favorite_disabled", "收藏功能已关闭")
	}
	if _, err := s.topicByID(ctx, topicID); err != nil {
		return false, 0, err
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var exists int64
		_ = tx.Raw("SELECT COUNT(*) FROM forum_topic_favorites WHERE topic_id = ? AND user_id = ?",
			topicID, userID).Scan(&exists).Error
		if exists > 0 {
			if err := tx.Exec("DELETE FROM forum_topic_favorites WHERE topic_id = ? AND user_id = ?",
				topicID, userID).Error; err != nil {
				return err
			}
			if err := tx.Exec("UPDATE forum_topics SET favorite_count = GREATEST(favorite_count - 1, 0) WHERE id = ?",
				topicID).Error; err != nil {
				return err
			}
			favorited = false
		} else {
			if err := tx.Exec("INSERT INTO forum_topic_favorites (topic_id, user_id) VALUES (?, ?) ON CONFLICT DO NOTHING",
				topicID, userID).Error; err != nil {
				return err
			}
			if err := tx.Exec("UPDATE forum_topics SET favorite_count = favorite_count + 1 WHERE id = ?",
				topicID).Error; err != nil {
				return err
			}
			favorited = true
		}
		return tx.Raw("SELECT favorite_count FROM forum_topics WHERE id = ?", topicID).Scan(&count).Error
	})
	if err == nil && favorited && s.events != nil {
		s.events.Publish(ctx, event.TopicForumTopicFavorite, map[string]any{"topic_id": topicID, "user_id": userID})
	}
	return favorited, count, err
}

// IsFavorited 判断是否已收藏。
func (s *Service) IsFavorited(ctx context.Context, topicID, userID int64) bool {
	if topicID <= 0 || userID <= 0 || s.db == nil {
		return false
	}
	var n int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM forum_topic_favorites WHERE topic_id = ? AND user_id = ?", topicID, userID).Scan(&n).Error
	return err == nil && n > 0
}

// VoteInput 投票参数。
type VoteInput struct {
	Options []int `json:"options"`
}

// CastVote 投票（单选/多选/二选一）。重复投票覆盖上次选择。
func (s *Service) CastVote(ctx context.Context, topicID, userID int64, options []int) ([]VoteOptionResult, error) {
	if userID <= 0 {
		return nil, httpx.Unauthorized("请先登录")
	}
	t, err := s.topicByID(ctx, topicID)
	if err != nil {
		return nil, err
	}
	if t.Type != TypeVote {
		return nil, httpx.BadRequest("not_vote", "该主题不是投票主题")
	}
	if !s.Settings(ctx).VoteEnabled {
		return nil, httpx.Forbidden("vote_disabled", "投票已关闭")
	}
	if t.VoteEndsAt != nil && t.VoteEndsAt.Before(nowUTC()) {
		return nil, httpx.BadRequest("vote_ended", "投票已截止")
	}
	if d := s.CanViewTopic(ctx, t, nil, Viewer{UserID: userID}); !d.Allowed {
		return nil, decisionError(d)
	}
	// 规范化选项：去重、范围校验。
	seen := map[int]bool{}
	cleaned := make([]int, 0, len(options))
	for _, idx := range options {
		if idx < 0 || idx >= len(t.VoteOptions) || seen[idx] {
			continue
		}
		seen[idx] = true
		cleaned = append(cleaned, idx)
	}
	if len(cleaned) == 0 {
		return nil, httpx.BadRequest("invalid_option", "请选择投票选项")
	}
	switch t.VoteType {
	case VoteSingle, VotePK:
		if len(cleaned) != 1 {
			return nil, httpx.BadRequest("invalid_option", "该投票只能选择一项")
		}
	case VoteMultiple:
	default:
		return nil, httpx.BadRequest("invalid_vote", "投票类型无效")
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 删除旧选择并按「唯一投票人」维护 vote_total。
		var hadVote int64
		_ = tx.Raw("SELECT COUNT(*) FROM forum_topic_ballots WHERE topic_id = ? AND user_id = ?", topicID, userID).
			Scan(&hadVote).Error
		if err := tx.Exec("DELETE FROM forum_topic_ballots WHERE topic_id = ? AND user_id = ?", topicID, userID).Error; err != nil {
			return err
		}
		for _, idx := range cleaned {
			if err := tx.Exec("INSERT INTO forum_topic_ballots (topic_id, user_id, option_index) VALUES (?, ?, ?)",
				topicID, userID, idx).Error; err != nil {
				return err
			}
		}
		if hadVote == 0 {
			if err := tx.Exec("UPDATE forum_topics SET vote_total = vote_total + 1 WHERE id = ?", topicID).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// 重算计数（数据量小，直接逐选项统计保证准确）。
	t, err = s.topicByID(ctx, topicID)
	if err != nil {
		return nil, err
	}
	results := s.voteResults(t)
	counts := JSONMap{}
	for _, r := range results {
		counts[itoa64(int64(r.Index))] = r.Count
	}
	if err := s.db.WithContext(ctx).Model(&Topic{}).Where("id = ?", topicID).
		Update("vote_counts", counts).Error; err != nil {
		s.log.Warn("投票计数写入失败", "topic", topicID, "err", err)
	}
	return results, nil
}

// voteResults 计算每个选项的票数。
func (s *Service) voteResults(t *Topic) []VoteOptionResult {
	out := make([]VoteOptionResult, 0, len(t.VoteOptions))
	if len(t.VoteOptions) == 0 {
		return out
	}
	var rows []struct {
		OptionIndex int
		N           int
	}
	_ = s.db.WithContext(context.Background()).Raw(
		"SELECT option_index, COUNT(*) AS n FROM forum_topic_ballots WHERE topic_id = ? GROUP BY option_index",
		t.ID).Scan(&rows).Error
	byIdx := map[int]int{}
	for _, r := range rows {
		byIdx[r.OptionIndex] = r.N
	}
	for i, label := range t.VoteOptions {
		out = append(out, VoteOptionResult{Index: i, Label: label, Count: byIdx[i]})
	}
	return out
}

// myBallots 读取本人投过的选项。
func (s *Service) myBallots(ctx context.Context, topicID, userID int64) []int {
	if userID <= 0 {
		return nil
	}
	var idx []int
	_ = s.db.WithContext(ctx).Raw(
		"SELECT option_index FROM forum_topic_ballots WHERE topic_id = ? AND user_id = ? ORDER BY option_index",
		topicID, userID).Scan(&idx).Error
	return idx
}

// MyTopics 我的主题/回复/收藏（个人中心）。
type MyOverview struct {
	Topics    []Topic `json:"topics"`
	Replies   []Reply `json:"replies"`
	Favorites []Topic `json:"favorites"`
	Following []Plate `json:"following"`
}

// MyOverview 汇总个人中心数据。
func (s *Service) MyOverview(ctx context.Context, userID int64) (*MyOverview, error) {
	if userID <= 0 {
		return nil, httpx.Unauthorized("请先登录")
	}
	out := &MyOverview{}
	topics, _, err := s.ListTopics(ctx, TopicFilter{UserID: userID, Tab: "my", Status: "any"}, 1, 10)
	if err != nil {
		return nil, err
	}
	out.Topics = topics

	var replies []Reply
	_ = s.db.WithContext(ctx).Where("user_id = ? AND deleted_at IS NULL", userID).
		Order("id DESC").Limit(10).Find(&replies).Error
	if len(replies) > 0 {
		ids := make([]int64, 0, len(replies))
		topicIDs := map[int64]bool{}
		for _, r := range replies {
			topicIDs[r.TopicID] = true
			ids = append(ids, r.TopicID)
		}
		var topicsByID []Topic
		_ = s.db.WithContext(ctx).Where("id IN ?", ids).Find(&topicsByID).Error
		titleByID := map[int64]string{}
		slugByID := map[int64]string{}
		for _, t := range topicsByID {
			titleByID[t.ID] = t.Title
			slugByID[t.ID] = itoa64(t.ID)
		}
		for i := range replies {
			replies[i].QuoteAuthor = titleByID[replies[i].TopicID]
			replies[i].QuoteBody = "/forum/t/" + slugByID[replies[i].TopicID]
		}
		_ = topicIDs
	}
	out.Replies = replies

	var favTopicIDs []int64
	_ = s.db.WithContext(ctx).Raw(
		"SELECT topic_id FROM forum_topic_favorites WHERE user_id = ? ORDER BY created_at DESC LIMIT 10", userID).
		Scan(&favTopicIDs).Error
	if len(favTopicIDs) > 0 {
		var favs []Topic
		_ = s.db.WithContext(ctx).Where("id IN ? AND status = ?", favTopicIDs, StatusPublished).Find(&favs).Error
		s.fillTopicDisplayNames(ctx, topicsRef(favs), false)
		out.Favorites = favs
	}

	var plateIDs []int64
	_ = s.db.WithContext(ctx).Raw(
		"SELECT plate_id FROM forum_plate_follows WHERE user_id = ? ORDER BY created_at DESC LIMIT 20", userID).
		Scan(&plateIDs).Error
	if len(plateIDs) > 0 {
		var plates []Plate
		_ = s.db.WithContext(ctx).Where("id IN ?", plateIDs).Find(&plates).Error
		s.attachPlateCategoryNames(ctx, plates)
		out.Following = plates
	}
	return out, nil
}

func nowUTC() time.Time { return time.Now().UTC() }
