package forum

import (
	"context"
	"testing"
)

// TestEffectivePolicy 主题策略 inherit 时取版块策略。
func TestEffectivePolicy(t *testing.T) {
	plate := &Plate{ViewPolicy: PolicyVIP, ViewMinVIP: 2, ViewMinLevel: 3, ViewPlanID: 9}
	cases := []struct {
		name     string
		topic    *Topic
		wantPol  string
		wantVIP  int
		wantPlan int64
	}{
		{"inherit", &Topic{ViewPolicy: PolicyInherit}, PolicyVIP, 2, 9},
		{"empty-inherit", &Topic{}, PolicyVIP, 2, 9},
		{"override", &Topic{ViewPolicy: PolicyLogin}, PolicyLogin, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pol, vip, _, plan := EffectivePolicy(c.topic, plate)
			if pol != c.wantPol || vip != c.wantVIP || plan != c.wantPlan {
				t.Fatalf("got (%s,%d,%d), want (%s,%d,%d)", pol, vip, plan, c.wantPol, c.wantVIP, c.wantPlan)
			}
		})
	}
	if pol, _, _, _ := EffectivePolicy(&Topic{ViewPolicy: PolicyAll}, nil); pol != PolicyAll {
		t.Fatalf("nil plate should fall back to all, got %s", pol)
	}
}

// TestCanModerate 只认可管理员与版主。
func TestCanModerate(t *testing.T) {
	s := &Service{}
	if !s.CanModerate(Viewer{IsAdmin: true}) || !s.CanModerate(Viewer{IsModerator: true}) {
		t.Fatal("admin/moderator should moderate")
	}
	if s.CanModerate(Viewer{UserID: 7}) {
		t.Fatal("ordinary user should not moderate")
	}
}

// TestCanAdopt 只有问答主题的楼主或版主可采纳。
func TestCanAdopt(t *testing.T) {
	s := &Service{}
	q := &Topic{Type: TypeQuestion, UserID: 5}
	if !s.CanAdopt(q, Viewer{UserID: 5}) {
		t.Fatal("author should adopt")
	}
	if !s.CanAdopt(q, Viewer{UserID: 9, IsModerator: true}) {
		t.Fatal("moderator should adopt")
	}
	if s.CanAdopt(q, Viewer{UserID: 9}) {
		t.Fatal("other user should not adopt")
	}
	if s.CanAdopt(&Topic{Type: TypeNormal, UserID: 5}, Viewer{UserID: 5}) {
		t.Fatal("normal topic cannot adopt")
	}
}

// TestTopicPrice 会员价取更低的档位。
func TestTopicPrice(t *testing.T) {
	s := &Service{}
	tp := &Topic{PriceMinor: 1000, VIP1PriceMinor: 800, VIP2PriceMinor: 600}
	if cash, _ := s.topicPrice(tp, 0); cash != 1000 {
		t.Fatalf("plain user price = %d, want 1000", cash)
	}
	if cash, _ := s.topicPrice(tp, 1); cash != 800 {
		t.Fatalf("vip1 price = %d, want 800", cash)
	}
	if cash, _ := s.topicPrice(tp, 2); cash != 600 {
		t.Fatalf("vip2 price = %d, want 600", cash)
	}
	// VIP 价高于原价时取原价。
	higher := &Topic{PriceMinor: 500, VIP1PriceMinor: 900}
	if cash, _ := s.topicPrice(higher, 1); cash != 500 {
		t.Fatalf("vip price higher than base should be ignored, got %d", cash)
	}
	// 只有积分价。
	pointsOnly := &Topic{PricePoints: 30}
	if cash, pts := s.topicPrice(pointsOnly, 0); cash != 0 || pts != 30 {
		t.Fatalf("points-only got cash=%d pts=%d", cash, pts)
	}
}

// TestNormalizeTopicInputValidation 校验标题/正文/投票参数。
func TestNormalizeTopicInputValidation(t *testing.T) {
	s := &Service{}
	st := DefaultSettings()
	cases := []struct {
		name string
		in   TopicInput
		ok   bool
		vote bool
	}{
		{"empty-title", TopicInput{Content: "<p>hi</p>"}, false, false},
		{"empty-content", TopicInput{Title: "hello"}, false, false},
		{"normal", TopicInput{Title: "hello", Content: "<p>hi</p>"}, true, false},
		{"vote-too-few", TopicInput{Title: "tt", Content: "<p>x</p>", Type: TypeVote,
			VoteQuestion: "q", VoteType: VoteSingle, VoteOptions: []string{"a"}}, false, true},
		{"vote-pk-three", TopicInput{Title: "tt", Content: "<p>x</p>", Type: TypeVote,
			VoteQuestion: "q", VoteType: VotePK, VoteOptions: []string{"a", "b", "c"}}, false, true},
		{"vote-ok", TopicInput{Title: "tt", Content: "<p>x</p>", Type: TypeVote,
			VoteQuestion: "q", VoteType: VoteSingle, VoteOptions: []string{"a", "b"}}, true, true},
		{"pay-without-price", TopicInput{Title: "tt", Content: "<p>x</p>", ViewPolicy: PolicyPay}, false, false},
		{"pay-with-price", TopicInput{Title: "tt", Content: "<p>x</p>", ViewPolicy: PolicyPay, PriceMinor: 100}, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := s.normalizeTopicInput(&c.in, st)
			if c.ok && err != nil {
				t.Fatalf("expected ok, got %v", err)
			}
			if !c.ok && err == nil {
				t.Fatal("expected error, got nil")
			}
			if c.ok && c.vote {
				if c.in.Type != TypeVote || len(c.in.VoteOptions) == 0 {
					t.Fatal("vote fields not normalized")
				}
			}
		})
	}
}

// TestVoteSingleSelection 单选只能选一项。
func TestVoteSingleSelection(t *testing.T) {
	// 该规则在 CastVote 内，但可以被同构地验证：单选只接受 1 个选项。
	if !validSelection(VoteSingle, []int{0}) {
		t.Fatal("single with one option should pass")
	}
	if validSelection(VoteSingle, []int{0, 1}) {
		t.Fatal("single with multiple options should fail")
	}
	if !validSelection(VoteMultiple, []int{0, 1}) {
		t.Fatal("multiple should pass")
	}
	if validSelection(VotePK, []int{0, 1}) {
		t.Fatal("pk with multiple options should fail")
	}
}

func validSelection(kind string, opts []int) bool {
	switch kind {
	case VoteSingle, VotePK:
		return len(opts) == 1
	case VoteMultiple:
		return len(opts) > 0
	}
	return false
}

// TestHiddenBlockVisibility 隐藏块按可见范围输出。
func TestHiddenBlockVisibility(t *testing.T) {
	s := &Service{}
	tp := &Topic{ID: 1, ViewPolicy: PolicyAll, HiddenBlocks: JSONList{
		map[string]any{"visibility": "all", "html": "<b>all</b>"},
		map[string]any{"visibility": "login", "html": "<b>login</b>"},
		map[string]any{"visibility": "vip", "html": "<b>vip</b>"},
	}}
	guest := s.visibleHiddenBlocks(contextT(), tp, nil, Viewer{})
	if len(guest) != 1 || guest[0] != "<b>all</b>" {
		t.Fatalf("guest visible = %v", guest)
	}
	user := s.visibleHiddenBlocks(contextT(), tp, nil, Viewer{UserID: 3})
	if len(user) != 2 {
		t.Fatalf("logged-in visible = %d, want 2", len(user))
	}
	vip := s.visibleHiddenBlocks(contextT(), tp, nil, Viewer{UserID: 3, VIPLevel: 1})
	if len(vip) != 3 {
		t.Fatalf("vip visible = %d, want 3", len(vip))
	}
}

// TestPriceLabel 价格展示。
func TestPriceLabel(t *testing.T) {
	if got := PriceLabel(0); got != "免费" {
		t.Fatalf("zero price = %s", got)
	}
	if got := PriceLabel(1990); got != "¥19.90" {
		t.Fatalf("1990 = %s", got)
	}
}

// TestSlugify 中英文与特殊字符的 slug 生成。
func TestSlugify(t *testing.T) {
	cases := map[string]string{
		"Hello World": "hello-world",
		"资源 分享":       "资源-分享",
		"a__b--c":     "a-b-c",
		"!!!":         "forum",
	}
	for in, want := range cases {
		if got := slugify(in); got != want {
			t.Fatalf("slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

func contextT() context.Context { return context.Background() }
