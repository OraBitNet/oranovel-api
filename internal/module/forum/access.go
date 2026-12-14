package forum

import (
	"context"
	"strings"

	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// Viewer 是访问判定所需的当前用户信息。
type Viewer struct {
	UserID      int64
	VIPLevel    int
	UserLevel   int
	IsAdmin     bool
	IsModerator bool
}

// Decision 是一次访问判定的结果。
type Decision struct {
	Allowed          bool
	NeedLogin        bool
	NeedVIP          bool
	NeedLevel        bool
	NeedSubscription bool
	NeedFollow       bool
	NeedPurchase     bool
	PriceMinor       int64
	PricePoints      int64
	Reason           string
}

// Allowed 直接放行。
func allow() Decision { return Decision{Allowed: true} }

// deny 拒绝并给出原因。
func deny(reason string) Decision { return Decision{Reason: reason} }

// EffectivePolicy 计算主题生效的查看策略：主题 inherit 时取版块策略。
func EffectivePolicy(t *Topic, p *Plate) (policy string, minVIP int, minLevel int, planID int64) {
	policy, minVIP, minLevel, planID = t.ViewPolicy, int(t.ViewMinVIP), int(t.ViewMinLevel), t.ViewPlanID
	if policy == "" || policy == PolicyInherit {
		if p == nil {
			return PolicyAll, 0, 0, 0
		}
		return p.ViewPolicy, int(p.ViewMinVIP), int(p.ViewMinLevel), p.ViewPlanID
	}
	return policy, minVIP, minLevel, planID
}

// CanViewPlate 判断当前用户能否浏览版块（列表与详情入口）。
func (s *Service) CanViewPlate(ctx context.Context, p *Plate, v Viewer) Decision {
	if p == nil {
		return deny("版块不存在")
	}
	if p.Status != StatusPublished && !v.IsAdmin && !v.IsModerator {
		return deny("版块不可见")
	}
	return s.checkPolicy(ctx, p.ViewPolicy, int(p.ViewMinVIP), int(p.ViewMinLevel), p.ViewPlanID, p.OwnerID, 0, v, p)
}

// CanViewTopic 判断当前用户能否查看主题正文。
//
// 判定顺序对齐旧版 Access::can_view：
//  1. 主题状态：作者/版主可看草稿与待审；
//  2. 游客与允许游客浏览；
//  3. 作者/版主/管理员直通；
//  4. 主题策略（inherit 取版块）；
//  5. 付费主题的已购权益在策略为 pay 时判定。
func (s *Service) CanViewTopic(ctx context.Context, t *Topic, p *Plate, v Viewer) Decision {
	if t == nil {
		return deny("主题不存在")
	}
	isAuthor := v.UserID > 0 && t.UserID == v.UserID
	if (t.Status == StatusDraft || t.Status == StatusPending) && !isAuthor && !v.IsModerator && !v.IsAdmin {
		return deny("主题尚未发布")
	}
	if t.Status == StatusHidden || t.Status == StatusDeleted {
		if !v.IsAdmin && !v.IsModerator && !isAuthor {
			return deny("主题已隐藏")
		}
	}
	if isAuthor || v.IsAdmin || v.IsModerator {
		return allow()
	}
	if v.UserID <= 0 && p != nil && !p.AllowGuestRead {
		return Decision{NeedLogin: true, Reason: "版块不允许游客浏览"}
	}
	policy, minVIP, minLevel, planID := EffectivePolicy(t, p)
	if policy == PolicyInherit || policy == "" {
		policy = PolicyAll
	}
	d := s.checkPolicy(ctx, policy, minVIP, minLevel, planID, t.UserID, t.ID, v, p)
	if d.Allowed {
		return d
	}
	// 付费主题：已购权益优先于价格提示。
	if policy == PolicyPay {
		if s.hasTopicEntitlement(ctx, t.ID, v.UserID) {
			return allow()
		}
		d.NeedPurchase = true
		d.PriceMinor, d.PricePoints = s.topicPrice(t, v.VIPLevel)
	}
	return d
}

// checkPolicy 是策略判定核心，供版块与主题共用。
//
// authorID 用于订阅策略；topicID 用于付费策略；priceMinor 由调用方在 pay 分支补齐。
func (s *Service) checkPolicy(ctx context.Context, policy string, minVIP, minLevel int, planID int64,
	authorID, topicID int64, v Viewer, p *Plate) Decision {
	switch policy {
	case "", PolicyAll:
		return allow()
	case PolicyLogin:
		if v.UserID <= 0 {
			return Decision{NeedLogin: true, Reason: "请先登录"}
		}
		return allow()
	case PolicyVIP:
		need := minVIP
		if need < 1 {
			need = 1
		}
		if v.UserID <= 0 {
			return Decision{NeedLogin: true, NeedVIP: true, Reason: "需要会员"}
		}
		if v.VIPLevel < need {
			return Decision{NeedVIP: true, Reason: "需要更高等级会员"}
		}
		return allow()
	case PolicyLevels:
		need := minLevel
		if need < 1 {
			need = 1
		}
		if v.UserID <= 0 {
			return Decision{NeedLogin: true, NeedLevel: true, Reason: "需要达到指定等级"}
		}
		if v.UserLevel < need {
			return Decision{NeedLevel: true, Reason: "等级不足"}
		}
		return allow()
	case PolicySubscription:
		if v.UserID <= 0 {
			return Decision{NeedLogin: true, NeedSubscription: true, Reason: "需要订阅"}
		}
		if s.hasSubscription(ctx, v.UserID, authorID, planID) {
			return allow()
		}
		return Decision{NeedSubscription: true, Reason: "需要订阅该作者内容"}
	case PolicyFollow:
		if v.UserID <= 0 {
			return Decision{NeedLogin: true, Reason: "请先登录"}
		}
		// 关注策略：版块付费加入权益或关注关系任一满足。
		if p != nil && s.hasPlateEntitlement(ctx, p.ID, v.UserID) {
			return allow()
		}
		if p != nil && s.IsFollowing(ctx, p.ID, v.UserID) {
			return allow()
		}
		return Decision{NeedFollow: true, Reason: "需要关注版块"}
	case PolicyPay:
		if v.UserID <= 0 {
			return Decision{NeedLogin: true, NeedPurchase: true, Reason: "请先登录后购买"}
		}
		if topicID > 0 && s.hasTopicEntitlement(ctx, topicID, v.UserID) {
			return allow()
		}
		if topicID <= 0 && p != nil && s.hasPlateEntitlement(ctx, p.ID, v.UserID) {
			return allow()
		}
		return Decision{NeedPurchase: true, Reason: "需要购买后查看"}
	}
	return allow()
}

// CanPublish 判断用户能否在版块发帖。
func (s *Service) CanPublish(ctx context.Context, p *Plate, v Viewer) Decision {
	if p == nil {
		return deny("版块不存在")
	}
	if !v.IsAdmin && !v.IsModerator {
		if p.Status != StatusPublished {
			return deny("版块不可发帖")
		}
	}
	if v.IsAdmin || v.IsModerator {
		return allow()
	}
	if v.UserID <= 0 {
		return Decision{NeedLogin: true, Reason: "请先登录"}
	}
	if s.isMuted(ctx, v.UserID) {
		return deny("你已被禁言，暂时无法发帖")
	}
	st := s.Settings(ctx)
	if st.FollowingRequired && !s.IsFollowing(ctx, p.ID, v.UserID) {
		return Decision{NeedFollow: true, Reason: "需先关注版块才能发帖"}
	}
	switch p.PostPolicy {
	case "", PolicyAll, PolicyLogin:
		return allow()
	case PolicyVIP:
		need := int(p.PostMinVIP)
		if need < 1 {
			need = 1
		}
		if v.VIPLevel < need {
			return Decision{NeedVIP: true, Reason: "需要更高等级会员才能发帖"}
		}
		return allow()
	case PolicyLevels:
		need := int(p.PostMinLevel)
		if need < 1 {
			need = 1
		}
		if v.UserLevel < need {
			return Decision{NeedLevel: true, Reason: "等级不足"}
		}
		return allow()
	case PolicySubscription:
		if s.hasSubscription(ctx, v.UserID, p.OwnerID, p.PostPlanID) {
			return allow()
		}
		return Decision{NeedSubscription: true, Reason: "需要订阅后才能发帖"}
	case PolicyFollow:
		if s.IsFollowing(ctx, p.ID, v.UserID) || s.hasPlateEntitlement(ctx, p.ID, v.UserID) {
			return allow()
		}
		return Decision{NeedFollow: true, Reason: "需先关注版块才能发帖"}
	}
	return allow()
}

// CanReply 判断用户能否回复主题。
func (s *Service) CanReply(ctx context.Context, t *Topic, p *Plate, v Viewer) Decision {
	if t == nil {
		return deny("主题不存在")
	}
	if t.IsLocked && !v.IsAdmin && !v.IsModerator {
		return deny("主题已锁定")
	}
	if t.Status != StatusPublished && !v.IsAdmin && !v.IsModerator {
		return deny("主题不可回复")
	}
	view := s.CanViewTopic(ctx, t, p, v)
	if !view.Allowed {
		return view
	}
	if v.UserID <= 0 {
		return Decision{NeedLogin: true, Reason: "请先登录"}
	}
	if s.isMuted(ctx, v.UserID) {
		return deny("你已被禁言，暂时无法回复")
	}
	return allow()
}

// isMuted 判断用户在论坛作用域内是否被禁言/封禁。
func (s *Service) isMuted(ctx context.Context, userID int64) bool {
	if s.moderate == nil || userID <= 0 {
		return false
	}
	return s.moderate.IsMuted(ctx, userID, "forum")
}

// CanAdopt 判断能否采纳答案（楼主或版主）。
func (s *Service) CanAdopt(t *Topic, v Viewer) bool {
	if t == nil || t.Type != TypeQuestion {
		return false
	}
	return v.UserID == t.UserID || v.IsModerator || v.IsAdmin
}

// CanModerate 判断能否执行版务操作。
func (s *Service) CanModerate(v Viewer) bool { return v.IsAdmin || v.IsModerator }

// ---------- 权益与价格 ----------

func (s *Service) hasTopicEntitlement(ctx context.Context, topicID, userID int64) bool {
	if topicID <= 0 || userID <= 0 || s.db == nil {
		return false
	}
	var n int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM forum_topic_entitlements WHERE topic_id = ? AND user_id = ? AND revoked_at IS NULL",
		topicID, userID).Scan(&n).Error
	return err == nil && n > 0
}

func (s *Service) hasPlateEntitlement(ctx context.Context, plateID, userID int64) bool {
	if plateID <= 0 || userID <= 0 || s.db == nil {
		return false
	}
	var n int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM forum_plate_entitlements WHERE plate_id = ? AND user_id = ? AND revoked_at IS NULL",
		plateID, userID).Scan(&n).Error
	return err == nil && n > 0
}

// topicPrice 按会员等级取有效价格（现金优先于积分规则：有现金价则现金，否则积分）。
//
// 与 V1 UserPrice 语义一致：高等级单价更低时向下取。
func (s *Service) topicPrice(t *Topic, vipLevel int) (int64, int64) {
	if t.PriceMinor <= 0 && t.PricePoints <= 0 {
		return 0, 0
	}
	cash := t.PriceMinor
	if vipLevel >= 1 && t.VIP1PriceMinor > 0 && (cash == 0 || t.VIP1PriceMinor < cash) {
		cash = t.VIP1PriceMinor
	}
	if vipLevel >= 2 && t.VIP2PriceMinor > 0 && (cash == 0 || t.VIP2PriceMinor < cash) {
		cash = t.VIP2PriceMinor
	}
	if t.PriceMinor <= 0 {
		cash = 0
	}
	return cash, t.PricePoints
}

// visibleHiddenBlocks 按查看者返回可见的隐藏块 HTML。
func (s *Service) visibleHiddenBlocks(ctx context.Context, t *Topic, p *Plate, v Viewer) []string {
	if t == nil || len(t.HiddenBlocks) == 0 {
		return nil
	}
	var out []string
	for _, raw := range t.HiddenBlocks {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		vis, _ := m["visibility"].(string)
		html, _ := m["html"].(string)
		if html == "" {
			continue
		}
		if s.hiddenVisible(ctx, vis, t, p, v) {
			out = append(out, html)
		}
	}
	return out
}

func (s *Service) hiddenVisible(ctx context.Context, vis string, t *Topic, p *Plate, v Viewer) bool {
	switch strings.ToLower(vis) {
	case "", "all":
		return true
	case HiddenLogin:
		return v.UserID > 0
	case HiddenReply:
		if v.UserID <= 0 || s.db == nil {
			return false
		}
		var n int64
		_ = s.db.WithContext(ctx).Raw(
			"SELECT COUNT(*) FROM forum_replies WHERE topic_id = ? AND user_id = ? AND status IN ('published','pending')",
			t.ID, v.UserID).Scan(&n).Error
		return n > 0
	case HiddenVIP:
		return v.VIPLevel >= 1
	case HiddenPaid:
		if v.UserID <= 0 {
			return false
		}
		if t.ViewPolicy == PolicyPay || (t.ViewPolicy == PolicyInherit && p != nil && p.ViewPolicy == PolicyPay) {
			return s.hasTopicEntitlement(ctx, t.ID, v.UserID)
		}
		return true
	}
	return false
}

// VoteResults 返回主题各投票选项的票数（供页面与测试使用）。
func (s *Service) VoteResults(t *Topic) []VoteOptionResult { return s.voteResults(t) }

// PriceLabel 把 minor 金额格式化为展示文本。
func PriceLabel(minor int64) string {
	return moneyFormat(minor)
}

func moneyFormat(minor int64) string {
	if minor <= 0 {
		return "免费"
	}
	return "¥" + money.FormatDecimal(minor)
}

// hasSubscription 查询用户的订阅权益（由装配层注入的判定函数）。
func (s *Service) hasSubscription(ctx context.Context, userID, authorID, planID int64) bool {
	if s == nil || s.subscription == nil || userID <= 0 {
		return false
	}
	return s.subscription(ctx, userID, authorID, planID)
}
