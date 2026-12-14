package forum

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/htmlx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// TopicInput 主题写入参数。
type TopicInput struct {
	PlateID         int64         `json:"plate_id"`
	Type            string        `json:"type"`
	Title           string        `json:"title"`
	Content         string        `json:"content"`
	CoverAttachment int64         `json:"cover_attachment"`
	ViewPolicy      string        `json:"view_policy"`
	ViewMinVIP      int16         `json:"view_min_vip"`
	ViewMinLevel    int16         `json:"view_min_level"`
	ViewPlanID      int64         `json:"view_plan_id"`
	PriceMinor      int64         `json:"price_minor"`
	PricePoints     int64         `json:"price_points"`
	VIP1PriceMinor  int64         `json:"vip1_price_minor"`
	VIP2PriceMinor  int64         `json:"vip2_price_minor"`
	FreePreview     string        `json:"free_preview"`
	HiddenBlocks    []HiddenBlock `json:"hidden_blocks"`
	Tags            []string      `json:"tags"`
	Topics          []string      `json:"topics"`
	// 投票。
	VoteQuestion string   `json:"vote_question"`
	VoteType     string   `json:"vote_type"`
	VoteOptions  []string `json:"vote_options"`
	VoteDays     int      `json:"vote_days"`
	// CircleID 是书友圈 id（0 = 普通主题）。
	CircleID int64 `json:"circle_id"`
	// 状态（管理员/草稿）。
	Draft bool `json:"draft"`
}

// HiddenBlock 是正文中的隐藏块。
type HiddenBlock struct {
	Visibility string `json:"visibility"`
	HTML       string `json:"html"`
}

// TopicView 是主题详情视图（含答复与资源）。
type TopicView struct {
	Topic   *Topic  `json:"topic"`
	Plate   *Plate  `json:"plate"`
	Replies []Reply `json:"replies"`
	Total   int64   `json:"total"`
	Page    int     `json:"page"`
	Size    int     `json:"size"`
	// 未解锁时的可见内容。
	Preview       string             `json:"preview,omitempty"`
	HiddenHTML    []string           `json:"hidden_html,omitempty"`
	Decision      Decision           `json:"decision"`
	CanReply      bool               `json:"can_reply"`
	CanModerate   bool               `json:"can_moderate"`
	CanAdopt      bool               `json:"can_adopt"`
	VoteCounts    []VoteOptionResult `json:"vote_counts,omitempty"`
	MyVoteOptions []int              `json:"my_vote_options,omitempty"`
}

// VoteOptionResult 单个投票选项的结果。
type VoteOptionResult struct {
	Index int    `json:"index"`
	Label string `json:"label"`
	Count int    `json:"count"`
}

// CreateTopic 发布主题。
func (s *Service) CreateTopic(ctx context.Context, userID int64, in TopicInput, v Viewer) (*Topic, error) {
	if s == nil || s.db == nil {
		return nil, errNilDB
	}
	st := s.Settings(ctx)
	if !st.Enabled {
		return nil, errNotEnabled()
	}
	p, err := s.PlateByID(ctx, in.PlateID)
	if err != nil {
		return nil, err
	}
	d := s.CanPublish(ctx, p, v)
	if !d.Allowed {
		return nil, decisionError(d)
	}
	if err := s.normalizeTopicInput(&in, st); err != nil {
		return nil, err
	}
	if st.DailyTopicLimit > 0 && !v.IsAdmin && !v.IsModerator {
		var n int64
		start := startOfDay(time.Now().In(s.loc))
		_ = s.db.WithContext(ctx).Raw(
			"SELECT COUNT(*) FROM forum_topics WHERE user_id = ? AND created_at >= ?", userID, start).Scan(&n).Error
		if n >= int64(st.DailyTopicLimit) {
			return nil, httpx.TooMany("你今天发帖已达上限")
		}
	}

	status := StatusPublished
	if !v.IsAdmin && !v.IsModerator && st.TopicReview {
		status = StatusPending
	}
	if in.Draft {
		status = StatusDraft
	}
	now := time.Now().UTC()
	t := &Topic{
		PlateID: p.ID, UserID: userID, Type: in.Type, Title: in.Title,
		Excerpt: excerptOf(in.Content), Content: htmlx.SanitizeHTML(in.Content),
		CoverAttachment: in.CoverAttachment, Status: status,
		ViewPolicy: in.ViewPolicy, ViewMinVIP: in.ViewMinVIP, ViewMinLevel: in.ViewMinLevel,
		ViewPlanID: in.ViewPlanID, PriceMinor: in.PriceMinor, PricePoints: in.PricePoints,
		VIP1PriceMinor: in.VIP1PriceMinor, VIP2PriceMinor: in.VIP2PriceMinor,
		FreePreview:  htmlx.SanitizeHTML(in.FreePreview),
		HiddenBlocks: blocksToJSON(in.HiddenBlocks),
		CircleID:     in.CircleID,
		CreatedAt:    now, UpdatedAt: now,
	}
	if in.Type == TypeVote {
		t.VoteQuestion, t.VoteType = in.VoteQuestion, in.VoteType
		t.VoteOptions = StringList(in.VoteOptions)
		if in.VoteDays > 0 {
			ends := now.AddDate(0, 0, in.VoteDays)
			t.VoteEndsAt = &ends
		}
		t.VoteCounts = JSONMap{}
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(t).Error; err != nil {
			return err
		}
		if err := syncTags(tx, t.ID, in.Topics, in.Tags); err != nil {
			return err
		}
		if status == StatusPublished {
			return tx.Exec(`UPDATE forum_plates SET topic_count = topic_count + 1,
				last_topic_id = ?, last_topic_at = now() WHERE id = ?`, t.ID, p.ID).Error
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// 副作用（奖励、通知、事件、搜索索引）在事务提交之后执行，失败不影响发帖。
	s.afterTopicCreated(ctx, t, p, st)
	s.indexTopic(ctx, t.ID)
	return t, nil
}

// UpdateTopic 编辑主题（作者或版主）。
func (s *Service) UpdateTopic(ctx context.Context, topicID, userID int64, in TopicInput, v Viewer) (*Topic, error) {
	t, err := s.topicByID(ctx, topicID)
	if err != nil {
		return nil, err
	}
	if t.UserID != userID && !v.IsModerator && !v.IsAdmin {
		return nil, httpx.Forbidden("forbidden", "无权编辑该主题")
	}
	st := s.Settings(ctx)
	if err := s.normalizeTopicInput(&in, st); err != nil {
		return nil, err
	}
	// 已有投票的主题不允许改选项/类型。
	if t.Type == TypeVote && (t.VoteTotal > 0 || (in.Type != TypeVote)) {
		in.Type, in.VoteQuestion, in.VoteType, in.VoteOptions = t.Type, t.VoteQuestion, t.VoteType, []string(t.VoteOptions)
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&Topic{}).Where("id = ?", t.ID).Updates(map[string]any{
			"type": in.Type, "title": in.Title, "content": htmlx.SanitizeHTML(in.Content),
			"excerpt": excerptOf(in.Content), "cover_attachment": in.CoverAttachment,
			"view_policy": in.ViewPolicy, "view_min_vip": in.ViewMinVIP, "view_min_level": in.ViewMinLevel,
			"view_plan_id": in.ViewPlanID, "price_minor": in.PriceMinor, "price_points": in.PricePoints,
			"vip1_price_minor": in.VIP1PriceMinor, "vip2_price_minor": in.VIP2PriceMinor,
			"free_preview":  htmlx.SanitizeHTML(in.FreePreview),
			"hidden_blocks": blocksToJSON(in.HiddenBlocks),
			"vote_question": in.VoteQuestion, "vote_type": in.VoteType,
			"vote_options": StringList(in.VoteOptions),
		}).Error; err != nil {
			return err
		}
		if len(in.Topics) > 0 || len(in.Tags) > 0 {
			if err := tx.Exec("DELETE FROM forum_topic_tags WHERE topic_id = ?", t.ID).Error; err != nil {
				return err
			}
			if err := syncTags(tx, t.ID, in.Topics, in.Tags); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if s.events != nil {
		s.events.Publish(ctx, event.TopicForumTopicUpdated, t)
	}
	s.indexTopic(ctx, topicID)
	return s.topicByID(ctx, topicID)
}

// normalizeTopicInput 校验与清洗主题输入。
func (s *Service) normalizeTopicInput(in *TopicInput, st Settings) error {
	in.Title = strings.TrimSpace(in.Title)
	titleLen := len([]rune(in.Title))
	if titleLen < st.TitleMin || titleLen > st.TitleMax {
		return httpx.BadRequest("invalid_title", fmt.Sprintf("标题长度需在 %d-%d 字之间", st.TitleMin, st.TitleMax))
	}
	if strings.TrimSpace(htmlx.StripTags(in.Content)) == "" {
		return httpx.BadRequest("empty_content", "正文不能为空")
	}
	if len([]rune(in.Content)) > st.ContentMax {
		return httpx.BadRequest("content_too_long", "正文超过长度限制")
	}
	switch in.Type {
	case "":
		in.Type = TypeNormal
	case TypeNormal:
	case TypeQuestion:
		if !st.QuestionEnabled {
			return httpx.BadRequest("question_disabled", "问答主题已关闭")
		}
	case TypeVote:
		if !st.VoteEnabled {
			return httpx.BadRequest("vote_disabled", "投票主题已关闭")
		}
		if err := normalizeVote(in, st); err != nil {
			return err
		}
	default:
		return httpx.BadRequest("invalid_type", "主题类型无效")
	}
	switch in.ViewPolicy {
	case "":
		in.ViewPolicy = PolicyInherit
	case PolicyInherit, PolicyAll, PolicyLogin, PolicyVIP, PolicyLevels, PolicySubscription, PolicyFollow, PolicyPay:
	default:
		return httpx.BadRequest("invalid_policy", "查看策略无效")
	}
	if in.ViewMinVIP < 0 || in.ViewMinVIP > 2 || in.ViewMinLevel < 0 {
		return httpx.BadRequest("invalid_policy", "等级阈值无效")
	}
	if in.PriceMinor < 0 || in.PricePoints < 0 || in.VIP1PriceMinor < 0 || in.VIP2PriceMinor < 0 {
		return httpx.BadRequest("invalid_price", "价格不能为负")
	}
	if in.ViewPolicy == PolicyPay && in.PriceMinor <= 0 && in.PricePoints <= 0 {
		return httpx.BadRequest("invalid_price", "付费查看主题必须设置价格")
	}
	if in.PriceMinor > 0 && in.VIP1PriceMinor > 0 && in.VIP1PriceMinor > in.PriceMinor {
		in.VIP1PriceMinor = in.PriceMinor
	}
	if in.PriceMinor > 0 && in.VIP2PriceMinor > 0 && in.VIP2PriceMinor > in.VIP1PriceMinor && in.VIP1PriceMinor > 0 {
		in.VIP2PriceMinor = in.VIP1PriceMinor
	}
	return nil
}

func normalizeVote(in *TopicInput, st Settings) error {
	in.VoteQuestion = strings.TrimSpace(in.VoteQuestion)
	if in.VoteQuestion == "" {
		in.VoteQuestion = in.Title
	}
	in.VoteQuestion = truncateRunes(in.VoteQuestion, 120)
	switch in.VoteType {
	case "":
		in.VoteType = VoteSingle
	case VoteSingle, VoteMultiple, VotePK:
	default:
		return httpx.BadRequest("invalid_vote_type", "投票类型无效")
	}
	opts := make([]string, 0, len(in.VoteOptions))
	for _, o := range in.VoteOptions {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		opts = append(opts, truncateRunes(o, 80))
	}
	if len(opts) > st.VoteMaxOptions {
		opts = opts[:st.VoteMaxOptions]
	}
	if len(opts) < 2 {
		return httpx.BadRequest("invalid_vote_options", "投票至少需要 2 个选项")
	}
	if in.VoteType == VotePK && len(opts) != 2 {
		return httpx.BadRequest("invalid_vote_options", "二选一投票必须恰好 2 个选项")
	}
	in.VoteOptions = opts
	return nil
}

// afterTopicCreated 执行发帖后的副作用。
func (s *Service) afterTopicCreated(ctx context.Context, t *Topic, p *Plate, st Settings) {
	if s.events != nil {
		s.events.Publish(ctx, event.TopicForumTopicCreated, t)
	}
	// 奖励：作者本人获得积分与经验（幂等键绑定主题）。
	if st.RewardEnabled && t.Status == StatusPublished && s.levels != nil && t.UserID > 0 {
		if _, err := s.levels.Award(ctx, levelAwardInput(t.UserID, "forum_topic",
			t.ID, "forum-topic:"+itoa64(t.ID), st.TopicExp, st.TopicPoints)); err != nil {
			s.log.Warn("发帖奖励失败", "topic", t.ID, "err", err)
		}
		s.maybeCheckBadges(ctx, t.UserID)
	}
	// 通知：@提及。
	if s.notify != nil {
		exclude := map[int64]bool{t.UserID: true}
		_ = s.notify.NotifyMentions(ctx, t.Content, exclude, notifySendInput(0, "", "有人提到了你",
			"在主题「"+t.Title+"」中提到了你", topicURL(t)))
	}
	if t.Status == StatusPending && s.notify != nil && p != nil {
		mods, _ := s.ModeratorIDs(ctx, p.ID)
		for _, uid := range mods {
			_ = s.notify.Send(ctx, notifySendInput(uid, "forum_moderation", "有新主题待审核",
				"版块「"+p.Name+"」有主题等待审核", "/admin"))
		}
	}
}

// topicByID 读取主题。
func (s *Service) topicByID(ctx context.Context, id int64) (*Topic, error) {
	if s == nil || s.db == nil {
		return nil, errNilDB
	}
	var t Topic
	if err := s.db.WithContext(ctx).Take(&t, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("主题不存在")
		}
		return nil, err
	}
	return &t, nil
}

// TopicByID 对外读取主题。
func (s *Service) TopicByID(ctx context.Context, id int64) (*Topic, error) {
	return s.topicByID(ctx, id)
}

// TopicDetail 组装主题详情页（含楼层、资源、投票结果）。
func (s *Service) TopicDetail(ctx context.Context, id int64, v Viewer, page, size int) (*TopicView, error) {
	st := s.Settings(ctx)
	page, size = clampPage(page, size, st.ReplyPageSize)
	t, err := s.topicByID(ctx, id)
	if err != nil {
		return nil, err
	}
	p, err := s.PlateByID(ctx, t.PlateID)
	if err != nil {
		return nil, err
	}
	dec := s.CanViewTopic(ctx, t, p, v)
	view := &TopicView{Topic: t, Plate: p, Page: page, Size: size, Decision: dec}
	if !dec.Allowed {
		if t.FreePreview != "" {
			view.Preview = t.FreePreview
		}
		s.fillTopicDisplayNames(ctx, []*Topic{t}, true)
		return view, nil
	}
	replies, total, err := s.ListReplies(ctx, t, page, size, v)
	if err != nil {
		return nil, err
	}
	view.Replies = replies
	view.Total = total
	view.CanReply = s.CanReply(ctx, t, p, v).Allowed
	view.CanModerate = s.CanModerate(v) || s.IsModerator(ctx, p, v.UserID)
	view.CanAdopt = s.CanAdopt(t, v)
	view.HiddenHTML = s.visibleHiddenBlocks(ctx, t, p, v)
	if t.Type == TypeVote {
		view.VoteCounts = s.voteResults(t)
		view.MyVoteOptions = s.myBallots(ctx, t.ID, v.UserID)
	}
	if v.UserID > 0 {
		t.IsFavorited = s.IsFavorited(ctx, t.ID, v.UserID)
		t.MyVote = s.myTopicScore(ctx, t.ID, v.UserID)
	}
	s.fillTopicDisplayNames(ctx, []*Topic{t}, true)
	view.Topic = t
	return view, nil
}

// ListTopics 分页列出主题（前台）。
type TopicFilter struct {
	PlateID int64
	// CircleID 过滤某本书的书友圈主题（0 = 不限）。
	CircleID int64
	UserID   int64
	Keyword  string
	Tab      string // latest|essence|favorite|my
	Status   string
	Sort     string
}

// ListTopics 返回主题列表与总数。
func (s *Service) ListTopics(ctx context.Context, f TopicFilter, page, size int) ([]Topic, int64, error) {
	st := s.Settings(ctx)
	page, size = clampPage(page, size, st.TopicPageSize)
	q := s.db.WithContext(ctx).Model(&Topic{}).Where("deleted_at IS NULL")
	switch f.Status {
	case "":
		if f.Tab != "my" {
			q = q.Where("status = ?", StatusPublished)
		}
	case "any":
		// 个人中心：显示全部状态（含草稿/待审/隐藏）。
	default:
		q = q.Where("status = ?", f.Status)
	}
	if f.PlateID > 0 {
		q = q.Where("plate_id = ?", f.PlateID)
	}
	if f.CircleID > 0 {
		q = q.Where("circle_id = ?", f.CircleID)
	}
	if f.UserID > 0 {
		q = q.Where("user_id = ?", f.UserID)
	}
	if f.Tab == "essence" {
		q = q.Where("is_essence = true")
	}
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("(title ILIKE ? OR to_tsvector('simple', title || ' ' || content) @@ plainto_tsquery('simple', ?))", like, kw)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	order := "is_pinned DESC, COALESCE(last_reply_at, created_at) DESC, id DESC"
	switch f.Sort {
	case "new":
		order = "is_pinned DESC, created_at DESC, id DESC"
	case "hot":
		order = "is_pinned DESC, (reply_count * 2 + view_count) DESC, id DESC"
	case "essence":
		order = "is_pinned DESC, is_essence DESC, created_at DESC"
	}
	var items []Topic
	if err := q.Order(order).Offset((page - 1) * size).Limit(size).Find(&items).Error; err != nil {
		return nil, 0, err
	}
	if len(items) > 0 {
		s.fillTopicDisplayNames(ctx, topicsRef(items), false)
	}
	return items, total, nil
}

// SearchTopics 搜索主题：优先走 MeiliSearch，未配置或失败时回落 PostgreSQL 全文。
func (s *Service) SearchTopics(ctx context.Context, keyword string, page, size int) ([]Topic, int64, error) {
	if ids, total, ok, err := s.SearchTopicsByIndex(ctx, keyword, page, size); err == nil && ok {
		if len(ids) == 0 {
			return nil, total, nil
		}
		var items []Topic
		if err := s.db.WithContext(ctx).
			Where("id IN ? AND status = ? AND deleted_at IS NULL", ids, StatusPublished).
			Find(&items).Error; err != nil {
			return nil, 0, err
		}
		// 保持 MeiliSearch 的相关度/排序顺序。
		byID := make(map[int64]Topic, len(items))
		for _, t := range items {
			byID[t.ID] = t
		}
		ordered := make([]Topic, 0, len(items))
		for _, id := range ids {
			if t, ok := byID[id]; ok {
				ordered = append(ordered, t)
			}
		}
		s.fillTopicDisplayNames(ctx, topicsRef(ordered), false)
		return ordered, total, nil
	}
	return s.ListTopics(ctx, TopicFilter{Keyword: keyword, Sort: "new"}, page, size)
}

// fillTopicDisplayNames 批量填充作者名、版块名与最后回复人。
func (s *Service) fillTopicDisplayNames(ctx context.Context, items []*Topic, withContentUsers bool) {
	if len(items) == 0 || s.db == nil {
		return
	}
	userIDs := map[int64]bool{}
	plateIDs := map[int64]bool{}
	for _, t := range items {
		if t.UserID > 0 {
			userIDs[t.UserID] = true
		}
		if t.LastReplyUserID > 0 {
			userIDs[t.LastReplyUserID] = true
		}
		if t.PlateID > 0 {
			plateIDs[t.PlateID] = true
		}
	}
	names := lookupUserNames(ctx, s.db, userIDs)
	plates := s.lookupPlates(ctx, plateIDs)
	for _, t := range items {
		t.AuthorName = names[t.UserID]
		t.LastReplyName = names[t.LastReplyUserID]
		if p, ok := plates[t.PlateID]; ok {
			t.PlateName, t.PlateSlug = p.Name, p.Slug
		}
	}
}

func topicsRef(items []Topic) []*Topic {
	out := make([]*Topic, len(items))
	for i := range items {
		out[i] = &items[i]
	}
	return out
}

func (s *Service) lookupPlates(ctx context.Context, ids map[int64]bool) map[int64]*Plate {
	out := map[int64]*Plate{}
	if len(ids) == 0 {
		return out
	}
	list := make([]int64, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	var rows []Plate
	if err := s.db.WithContext(ctx).Where("id IN ?", list).Find(&rows).Error; err != nil {
		return out
	}
	for i := range rows {
		out[rows[i].ID] = &rows[i]
	}
	return out
}

// ---------- 版务操作 ----------

// SetTopicStatus 修改主题状态（审核/隐藏/恢复）。
func (s *Service) SetTopicStatus(ctx context.Context, id int64, status string) error {
	err := s.setTopicStatus(ctx, id, status)
	if err == nil {
		s.indexTopic(ctx, id)
	}
	return err
}

func (s *Service) setTopicStatus(ctx context.Context, id int64, status string) error {
	switch status {
	case StatusDraft, StatusPending, StatusPublished, StatusHidden, StatusDeleted:
	default:
		return httpx.BadRequest("invalid_status", "状态无效")
	}
	now := time.Now().UTC()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var t Topic
		if err := tx.Clauses().Take(&t, id).Error; err != nil {
			return httpx.NotFound("主题不存在")
		}
		updates := map[string]any{"status": status, "updated_at": now}
		if status == StatusDeleted {
			updates["deleted_at"] = now
		} else if t.Status == StatusDeleted {
			updates["deleted_at"] = nil
		}
		res := tx.Model(&Topic{}).Where("id = ?", id).Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		// 首次进入 published 时维护版块计数。
		if status == StatusPublished && t.Status != StatusPublished {
			return tx.Exec("UPDATE forum_plates SET topic_count = topic_count + 1 WHERE id = ?", t.PlateID).Error
		}
		if status != StatusPublished && t.Status == StatusPublished {
			return tx.Exec("UPDATE forum_plates SET topic_count = GREATEST(topic_count - 1, 0) WHERE id = ?", t.PlateID).Error
		}
		return nil
	})
}

// SetTopicFlag 置顶/精华/锁定/热门。
func (s *Service) SetTopicFlag(ctx context.Context, id int64, field string, value bool) error {
	var col string
	switch field {
	case "pinned":
		col = "is_pinned"
	case "essence":
		col = "is_essence"
	case "locked":
		col = "is_locked"
	case "hot":
		col = "is_hot"
	default:
		return httpx.BadRequest("invalid_field", "标记无效")
	}
	t, err := s.topicByID(ctx, id)
	if err != nil {
		return err
	}
	if err := s.db.WithContext(ctx).Model(&Topic{}).Where("id = ?", id).
		Update(col, value).Error; err != nil {
		return err
	}
	if field == "essence" && value && s.levels != nil && s.events != nil {
		st := s.Settings(ctx)
		if st.RewardEnabled && st.EssenceBonus > 0 {
			if _, err := s.levels.Award(ctx, levelAwardInput(t.UserID, "forum_essence", t.ID,
				"forum-essence:"+itoa64(t.ID), st.EssenceBonus, 0)); err != nil {
				s.log.Warn("精华奖励失败", "topic", t.ID, "err", err)
			}
		}
	}
	if s.events != nil {
		s.events.Publish(ctx, event.TopicForumTopicFlagged, map[string]any{"topic_id": id, "field": field, "value": value})
	}
	return nil
}

// MoveTopic 移动主题到另一版块。
func (s *Service) MoveTopic(ctx context.Context, id, targetPlateID int64) error {
	err := s.moveTopic(ctx, id, targetPlateID)
	if err == nil {
		s.indexTopic(ctx, id)
	}
	return err
}

func (s *Service) moveTopic(ctx context.Context, id, targetPlateID int64) error {
	if targetPlateID <= 0 {
		return httpx.BadRequest("invalid_plate", "目标版块无效")
	}
	t, err := s.topicByID(ctx, id)
	if err != nil {
		return err
	}
	target, err := s.PlateByID(ctx, targetPlateID)
	if err != nil {
		return err
	}
	if target.Status != StatusPublished {
		return httpx.BadRequest("invalid_plate", "目标版块不可用")
	}
	if target.ID == t.PlateID {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&Topic{}).Where("id = ?", id).Update("plate_id", target.ID).Error; err != nil {
			return err
		}
		if t.Status == StatusPublished {
			if err := tx.Exec("UPDATE forum_plates SET topic_count = GREATEST(topic_count - 1, 0) WHERE id = ?", t.PlateID).Error; err != nil {
				return err
			}
			return tx.Exec("UPDATE forum_plates SET topic_count = topic_count + 1 WHERE id = ?", target.ID).Error
		}
		return nil
	})
}

// DeleteTopic 软删除主题。
func (s *Service) DeleteTopic(ctx context.Context, id int64) error {
	return s.SetTopicStatus(ctx, id, StatusDeleted)
}

// IncrementView 增加浏览计数（不阻塞主流程）。
func (s *Service) IncrementView(ctx context.Context, id int64) {
	if s == nil || s.db == nil || id <= 0 {
		return
	}
	_ = s.db.WithContext(ctx).Exec(
		"UPDATE forum_topics SET view_count = view_count + 1 WHERE id = ?", id).Error
}

// ---------- 工具 ----------

func excerptOf(htmlText string) string {
	plain := htmlx.StripTags(htmlText)
	return truncateRunes(plain, 200)
}

func blocksToJSON(in []HiddenBlock) JSONList {
	out := make(JSONList, 0, len(in))
	for _, b := range in {
		vis := b.Visibility
		if vis == "" {
			vis = HiddenLogin
		}
		if strings.TrimSpace(b.HTML) == "" {
			continue
		}
		out = append(out, map[string]any{"visibility": vis, "html": htmlx.SanitizeHTML(b.HTML)})
	}
	return out
}

// syncTags 写入话题与标签（kind 区分）。
func syncTags(tx *gorm.DB, topicID int64, topics, tags []string) error {
	write := func(names []string, kind string) error {
		for _, name := range names {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			slug := slugify(name)
			tag := Tag{Name: truncateRunes(name, 80), Slug: slug, Kind: kind}
			if err := tx.Where("slug = ?", slug).FirstOrCreate(&tag).Error; err != nil {
				return err
			}
			if err := tx.Exec("INSERT INTO forum_topic_tags (topic_id, tag_id) VALUES (?, ?) ON CONFLICT DO NOTHING",
				topicID, tag.ID).Error; err != nil {
				return err
			}
		}
		return nil
	}
	if err := write(topics, "topic"); err != nil {
		return err
	}
	return write(tags, "tag")
}

func startOfDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

func topicURL(t *Topic) string {
	if t == nil {
		return "/forum"
	}
	return "/forum/t/" + itoa64(t.ID)
}

func formatMinor(minor int64) string {
	whole := minor / 100
	frac := minor % 100
	if frac == 0 {
		return itoa64(whole)
	}
	f := itoa64(frac)
	if len(f) == 1 {
		f = "0" + f
	}
	return itoa64(whole) + "." + f
}
