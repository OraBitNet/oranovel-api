//go:build integration

package forum_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/level"
	"git.orabit.net/orabit/oranovel-api/internal/module/forum"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/notify"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

type fixture struct {
	db     *gorm.DB
	led    *ledger.Service
	orders *payment.Service
	svc    *forum.Service
	level  *level.Service
	loc    *time.Location
	ctx    context.Context
}

func setup(t *testing.T) *fixture {
	t.Helper()
	db := testdb.Start(t)
	for _, stmt := range []string{
		"TRUNCATE TABLE payment_attempts, refunds, orders, entitlements RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE users RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE ledger_entries, ledger_transactions, ledger_accounts RESTART IDENTITY CASCADE",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("准备数据失败: %v", err)
		}
	}
	loc, _ := time.LoadLocation("Asia/Shanghai")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	led := ledger.NewService(db, loc, log)
	orders := payment.NewService(payment.Options{DB: db, Loc: loc, Log: log})
	notifySvc := notify.NewService(db)
	levelSvc := level.NewService(level.Options{
		DB: db, Ledger: led, Notify: notifySvc, Log: log, Loc: loc,
	})
	svc := forum.NewService(forum.Options{
		DB: db, Ledger: led, Orders: orders,
		Notify: notifySvc, Levels: levelSvc, Log: log, Loc: loc,
	})
	orders.RegisterProduct(payment.ProductForumTopic,
		func(c context.Context, tx *gorm.DB, o *payment.Order) error { return svc.FulfillTopicOrder(tx, o) },
		func(c context.Context, tx *gorm.DB, o *payment.Order) error { return svc.ReverseTopicOrder(tx, o) })
	orders.RegisterProduct(payment.ProductForumPlate,
		func(c context.Context, tx *gorm.DB, o *payment.Order) error { return svc.FulfillPlateOrder(tx, o) },
		func(c context.Context, tx *gorm.DB, o *payment.Order) error { return svc.ReversePlateOrder(tx, o) })
	levelSvc.RegisterMetric("topics", func(c context.Context, uid int64) (int64, error) {
		var n int64
		err := db.WithContext(c).Raw(
			"SELECT COUNT(*) FROM forum_topics WHERE user_id = ? AND status = 'published' AND deleted_at IS NULL",
			uid).Scan(&n).Error
		return n, err
	})
	return &fixture{db: db, led: led, orders: orders, svc: svc, level: levelSvc, loc: loc, ctx: context.Background()}
}

func (f *fixture) user(t *testing.T, name string) int64 {
	t.Helper()
	var id int64
	err := f.db.Raw(`INSERT INTO users (username, email, display_name, password_hash, status, created_at, updated_at)
		VALUES (?, ?, ?, 'x', 'active', now(), now()) RETURNING id`, name, name+"@example.com", name).Scan(&id).Error
	if err != nil {
		t.Fatalf("创建用户失败: %v", err)
	}
	return id
}

func (f *fixture) wallet(t *testing.T, uid, amount int64) {
	t.Helper()
	_, err := f.led.Post(f.ctx, &ledger.Command{
		OperationKey: money.NewNumber(time.Now(), f.loc),
		Reason:       "test_seed",
		Entries:      []ledger.Entry{{UserID: uid, Asset: string(money.AssetBalance), DeltaMinor: amount, EntryType: "credit"}},
		ActorUserID:  uid,
	}, ledger.Options{})
	if err != nil {
		t.Fatalf("充值失败: %v", err)
	}
}

func (f *fixture) plate(t *testing.T, owner int64, policy string) *forum.Plate {
	t.Helper()
	p, err := f.svc.CreatePlate(f.ctx, forum.PlateInput{
		OwnerID: owner, Name: "测试版块", Slug: "test-" + time.Now().Format("150405.000000"),
		ViewPolicy: policy, PostPolicy: forum.PolicyLogin, FollowMode: forum.FollowFree,
		AllowGuestRead: true,
	})
	if err != nil {
		t.Fatalf("创建版块失败: %v", err)
	}
	return p
}

// TestForumFlows 覆盖版块/主题/回复、楼层唯一、审核、付费解锁与退款。
func TestForumFlows(t *testing.T) {
	f := setup(t)
	author := f.user(t, "author")
	reader := f.user(t, "reader")
	mod := f.user(t, "mod")
	plate := f.plate(t, author, forum.PolicyAll)
	if err := f.svc.AddModerator(f.ctx, plate.ID, mod, author); err != nil {
		t.Fatalf("委任版主失败: %v", err)
	}

	authorViewer := forum.Viewer{UserID: author}
	topic, err := f.svc.CreateTopic(f.ctx, author, forum.TopicInput{
		PlateID: plate.ID, Type: forum.TypeNormal, Title: "第一个主题",
		Content: "<p>正文内容</p>", ViewPolicy: forum.PolicyAll,
	}, authorViewer)
	if err != nil {
		t.Fatalf("发帖失败: %v", err)
	}
	if topic.Status != forum.StatusPublished {
		t.Fatalf("主题状态 = %s", topic.Status)
	}

	// 楼层号连续且唯一。
	for i := 1; i <= 3; i++ {
		r, err := f.svc.CreateReply(f.ctx, topic.ID, reader, forum.ReplyInput{
			Content: "回复内容 " + string(rune('0'+i)),
		}, forum.Viewer{UserID: reader})
		if err != nil {
			t.Fatalf("回复失败: %v", err)
		}
		if r.FloorNo != i {
			t.Fatalf("floor = %d, want %d", r.FloorNo, i)
		}
	}
	detail, err := f.svc.TopicDetail(f.ctx, topic.ID, forum.Viewer{UserID: reader}, 1, 20)
	if err != nil {
		t.Fatalf("读取主题失败: %v", err)
	}
	if len(detail.Replies) != 3 || detail.Total != 3 {
		t.Fatalf("replies = %d total = %d", len(detail.Replies), detail.Total)
	}

	// 版主锁定后普通用户不能回复。
	if err := f.svc.SetTopicFlag(f.ctx, topic.ID, "locked", true); err != nil {
		t.Fatalf("锁定失败: %v", err)
	}
	if _, err := f.svc.CreateReply(f.ctx, topic.ID, reader, forum.ReplyInput{Content: "再来一发"},
		forum.Viewer{UserID: reader}); err == nil {
		t.Fatal("锁定后仍能回复")
	}

	// 审核流转：待审 → 发布。
	pending, err := f.svc.CreateTopic(f.ctx, reader, forum.TopicInput{
		PlateID: plate.ID, Title: "待审主题", Content: "<p>hi</p>", ViewPolicy: forum.PolicyAll,
	}, forum.Viewer{UserID: reader})
	if err != nil {
		t.Fatalf("发帖失败: %v", err)
	}
	if err := f.svc.SetTopicStatus(f.ctx, pending.ID, forum.StatusHidden); err != nil {
		t.Fatalf("隐藏失败: %v", err)
	}
	if err := f.svc.SetTopicStatus(f.ctx, pending.ID, forum.StatusPublished); err != nil {
		t.Fatalf("发布失败: %v", err)
	}
}

// TestPaidTopic 付费主题：余额支付 → 可见 → 退款 → 收回。
func TestPaidTopic(t *testing.T) {
	f := setup(t)
	author := f.user(t, "author")
	reader := f.user(t, "reader")
	f.wallet(t, reader, 10000)
	plate := f.plate(t, author, forum.PolicyAll)

	topic, err := f.svc.CreateTopic(f.ctx, author, forum.TopicInput{
		PlateID: plate.ID, Title: "付费主题", Content: "<p>付费正文</p>",
		ViewPolicy: forum.PolicyPay, PriceMinor: 500,
	}, forum.Viewer{UserID: author})
	if err != nil {
		t.Fatalf("发帖失败: %v", err)
	}

	readerViewer := forum.Viewer{UserID: reader}
	if dec := f.svc.CanViewTopic(f.ctx, topic, plate, readerViewer); dec.Allowed {
		t.Fatal("未购买不应可见")
	}
	res, err := f.svc.BuyTopic(f.ctx, reader, topic.ID, payment.MethodBalance,
		"req-paid-topic", readerViewer, nil)
	if err != nil {
		t.Fatalf("购买失败: %v", err)
	}
	if !res.Paid {
		t.Fatal("余额支付应同步完成")
	}
	fresh, _ := f.svc.TopicByID(f.ctx, topic.ID)
	if dec := f.svc.CanViewTopic(f.ctx, fresh, plate, readerViewer); !dec.Allowed {
		t.Fatalf("购买后应可见: %+v", dec)
	}

	// 退款收回权益。
	if _, err := f.orders.Refund(f.ctx, res.Order.OrderNumber, 1, "测试退款", ""); err != nil {
		t.Fatalf("退款失败: %v", err)
	}
	if dec := f.svc.CanViewTopic(f.ctx, fresh, plate, readerViewer); dec.Allowed {
		t.Fatal("退款后应不可见")
	}
}

// TestPaidPlate 付费关注：关注关系 + 关注策略放行。
func TestPaidPlate(t *testing.T) {
	f := setup(t)
	author := f.user(t, "owner")
	reader := f.user(t, "buyer")
	f.wallet(t, reader, 5000)
	p, err := f.svc.CreatePlate(f.ctx, forum.PlateInput{
		OwnerID: author, Name: "付费版块", Slug: "paid-plate",
		ViewPolicy: forum.PolicyFollow, PostPolicy: forum.PolicyLogin,
		FollowMode: forum.FollowPay, FollowPriceMinor: 300,
		AllowGuestRead: true,
	})
	if err != nil {
		t.Fatalf("创建版块失败: %v", err)
	}
	if dec := f.svc.CanViewPlate(f.ctx, p, forum.Viewer{UserID: reader}); dec.Allowed {
		t.Fatal("未关注不应可见")
	}
	res, err := f.svc.BuyPlate(f.ctx, reader, p.ID, payment.MethodBalance, "req-paid-plate", nil)
	if err != nil {
		t.Fatalf("购买失败: %v", err)
	}
	if !res.Paid {
		t.Fatal("余额支付应同步完成")
	}
	if !f.svc.IsFollowing(f.ctx, p.ID, reader) {
		t.Fatal("付费后应自动关注")
	}
	if dec := f.svc.CanViewPlate(f.ctx, p, forum.Viewer{UserID: reader}); !dec.Allowed {
		t.Fatalf("关注后应可见: %+v", dec)
	}
}

// TestVoteFlow 投票：单选、覆盖、结果统计。
func TestVoteFlow(t *testing.T) {
	f := setup(t)
	author := f.user(t, "voter-author")
	reader := f.user(t, "voter-reader")
	plate := f.plate(t, author, forum.PolicyAll)
	topic, err := f.svc.CreateTopic(f.ctx, author, forum.TopicInput{
		PlateID: plate.ID, Type: forum.TypeVote, Title: "投票主题", Content: "<p>请投票</p>",
		ViewPolicy: forum.PolicyAll, VoteQuestion: "你选谁", VoteType: forum.VoteSingle,
		VoteOptions: []string{"A", "B"},
	}, forum.Viewer{UserID: author})
	if err != nil {
		t.Fatalf("创建投票失败: %v", err)
	}
	if _, err := f.svc.CastVote(f.ctx, topic.ID, reader, []int{0}); err != nil {
		t.Fatalf("投票失败: %v", err)
	}
	if _, err := f.svc.CastVote(f.ctx, topic.ID, reader, []int{1}); err != nil {
		t.Fatalf("改票失败: %v", err)
	}
	fresh, _ := f.svc.TopicByID(f.ctx, topic.ID)
	if fresh.VoteTotal != 1 {
		t.Fatalf("vote_total = %d, want 1", fresh.VoteTotal)
	}
	results := f.svc.VoteResults(fresh)
	if results[0].Count != 0 || results[1].Count != 1 {
		t.Fatalf("results = %+v", results)
	}
	if _, err := f.svc.CastVote(f.ctx, topic.ID, reader, []int{0, 1}); err == nil {
		t.Fatal("单选多选应失败")
	}
}

// TestRewardIdempotent 发帖奖励幂等，重复事件不重复发放。
func TestRewardIdempotent(t *testing.T) {
	f := setup(t)
	author := f.user(t, "rewards")
	plate := f.plate(t, author, forum.PolicyAll)
	if _, err := f.svc.CreateTopic(f.ctx, author, forum.TopicInput{
		PlateID: plate.ID, Title: "奖励主题", Content: "<p>x</p>", ViewPolicy: forum.PolicyAll,
	}, forum.Viewer{UserID: author}); err != nil {
		t.Fatalf("发帖失败: %v", err)
	}
	first := f.level.Exp(f.ctx, author)
	if first <= 0 {
		t.Fatalf("发帖应获得经验，got %d", first)
	}
	// 直接重复发同一 ref_key 不应增加经验。
	res, err := f.level.Award(f.ctx, level.AwardInput{
		UserID: author, Reason: "forum_topic", RefType: "forum_topic", RefID: 1,
		RefKey: "forum-topic:1", Exp: 10, Points: 5,
	})
	if err != nil {
		t.Fatalf("奖励失败: %v", err)
	}
	if res.Awarded {
		t.Fatal("重复 ref_key 不应再次发放")
	}
	if f.level.Exp(f.ctx, author) != first {
		t.Fatal("重复奖励不应改变经验")
	}
}

// TestModeratorApplication 版主申请与处理。
func TestModeratorApplication(t *testing.T) {
	f := setup(t)
	owner := f.user(t, "plate-owner")
	applicant := f.user(t, "applicant")
	plate := f.plate(t, owner, forum.PolicyAll)
	app, err := f.svc.ApplyModerator(f.ctx, plate.ID, applicant, "我想帮忙")
	if err != nil {
		t.Fatalf("申请失败: %v", err)
	}
	if err := f.svc.ProcessApplication(f.ctx, app.ID, owner, true); err != nil {
		t.Fatalf("处理失败: %v", err)
	}
	if !f.svc.IsModerator(f.ctx, plate, applicant) {
		t.Fatal("通过后应成为版主")
	}
	// 重复处理应失败。
	if err := f.svc.ProcessApplication(f.ctx, app.ID, owner, false); err == nil {
		t.Fatal("重复处理应失败")
	}
}
