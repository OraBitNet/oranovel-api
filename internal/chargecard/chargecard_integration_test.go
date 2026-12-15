//go:build integration

package chargecard_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/chargecard"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

func newService(t *testing.T, db *gorm.DB) *chargecard.Service {
	t.Helper()
	led := ledger.NewService(db, time.UTC, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return chargecard.NewService(db, led)
}

// cleanup 清空本测试涉及的表（testdb 的默认 truncate 列表不含它们）。
func cleanup(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Exec("TRUNCATE TABLE charge_cards, user_memberships, membership_events RESTART IDENTITY CASCADE").Error; err != nil {
		t.Fatalf("清理历史数据失败: %v", err)
	}
}

func assertCode(t *testing.T, err error, code string) {
	t.Helper()
	var ae *httpx.APIError
	if !errors.As(err, &ae) || ae.Code != code {
		t.Fatalf("错误码 = %v, want %s", err, code)
	}
}

func accountBalance(t *testing.T, db *gorm.DB, userID int64, asset string) int64 {
	t.Helper()
	var bal int64
	if err := db.Raw("SELECT COALESCE(SUM(balance_minor),0) FROM ledger_accounts WHERE user_id = ? AND asset = ?",
		userID, asset).Scan(&bal).Error; err != nil {
		t.Fatalf("读取余额失败: %v", err)
	}
	return bal
}

func getCard(t *testing.T, db *gorm.DB, cardNo string) payment.ChargeCard {
	t.Helper()
	var c payment.ChargeCard
	if err := db.Where("card_no = ?", cardNo).Take(&c).Error; err != nil {
		t.Fatalf("读取卡密失败: %v", err)
	}
	return c
}

// TestGenerateAndRedeemCoins 覆盖生成→兑换书币→重复兑换幂等→他人兑换被拒。
func TestGenerateAndRedeemCoins(t *testing.T) {
	db := testdb.Start(t)
	cleanup(t, db)
	svc := newService(t, db)
	ctx := context.Background()

	res, err := svc.Generate(ctx, chargecard.GenerateInput{Type: chargecard.TypeCoins, Count: 2, AmountMinor: 500, CreatedBy: 1})
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	if res.BatchID == "" || len(res.Cards) != 2 {
		t.Fatalf("生成结果异常: %+v", res)
	}

	// 落库检查：卡号唯一、密码以 SHA-256 存储（64 位小写 hex），状态 active。
	first := res.Cards[0]
	if first.CardNo == res.Cards[1].CardNo {
		t.Fatalf("同批次卡号重复")
	}
	card := getCard(t, db, first.CardNo)
	want := sha256.Sum256([]byte(first.Password))
	if card.PasswordHash != hex.EncodeToString(want[:]) {
		t.Fatalf("password_hash 与明文哈希不一致")
	}
	if card.Status != chargecard.StatusActive || card.AmountMinor != 500 {
		t.Fatalf("落库字段异常: %+v", card)
	}

	rr, err := svc.Redeem(ctx, 10, first.CardNo, first.Password)
	if err != nil {
		t.Fatalf("兑换失败: %v", err)
	}
	if rr.Type != chargecard.TypeCoins || rr.AmountMinor != 500 || rr.Replayed {
		t.Fatalf("兑换结果异常: %+v", rr)
	}
	if bal := accountBalance(t, db, 10, "coins_paid"); bal != 500 {
		t.Fatalf("coins_paid 余额 = %d, want 500", bal)
	}
	if got := getCard(t, db, first.CardNo); got.Status != chargecard.StatusUsed || got.UsedBy != 10 {
		t.Fatalf("卡密未置为已使用: %+v", got)
	}

	// 同一用户重复兑换：幂等成功，不重复入账。
	r2, err := svc.Redeem(ctx, 10, first.CardNo, first.Password)
	if err != nil {
		t.Fatalf("重复兑换应成功: %v", err)
	}
	if !r2.Replayed {
		t.Fatalf("重复兑换应标记 Replayed")
	}
	if bal := accountBalance(t, db, 10, "coins_paid"); bal != 500 {
		t.Fatalf("重复兑换后 coins_paid = %d, want 500", bal)
	}

	// 他人兑换：拒绝。
	_, err = svc.Redeem(ctx, 11, first.CardNo, first.Password)
	assertCode(t, err, "card_used")
}

// TestRedeemPoints 覆盖积分卡入账。
func TestRedeemPoints(t *testing.T) {
	db := testdb.Start(t)
	cleanup(t, db)
	svc := newService(t, db)
	ctx := context.Background()

	res, err := svc.Generate(ctx, chargecard.GenerateInput{Type: chargecard.TypePoints, Count: 1, Points: 100, CreatedBy: 1})
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	c := res.Cards[0]
	rr, err := svc.Redeem(ctx, 20, c.CardNo, c.Password)
	if err != nil {
		t.Fatalf("兑换失败: %v", err)
	}
	if rr.Type != chargecard.TypePoints || rr.Points != 100 {
		t.Fatalf("兑换结果异常: %+v", rr)
	}
	if bal := accountBalance(t, db, 20, "points"); bal != 100 {
		t.Fatalf("points 余额 = %d, want 100", bal)
	}
}

// TestRedeemVIP 覆盖会员卡授予。
func TestRedeemVIP(t *testing.T) {
	db := testdb.Start(t)
	cleanup(t, db)
	svc := newService(t, db)
	ctx := context.Background()

	res, err := svc.Generate(ctx, chargecard.GenerateInput{
		Type: chargecard.TypeVIP, Count: 1, VIPLevel: 1, VIPDays: 30, CreatedBy: 1,
	})
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	c := res.Cards[0]
	rr, err := svc.Redeem(ctx, 30, c.CardNo, c.Password)
	if err != nil {
		t.Fatalf("兑换失败: %v", err)
	}
	if rr.Type != chargecard.TypeVIP || rr.VIPLevel != 1 || rr.VIPDays != 30 {
		t.Fatalf("兑换结果异常: %+v", rr)
	}
	var level int
	if err := db.Raw("SELECT level FROM user_memberships WHERE user_id = ?", 30).Scan(&level).Error; err != nil {
		t.Fatalf("查询会员失败: %v", err)
	}
	if level != 1 {
		t.Fatalf("会员等级 = %d, want 1", level)
	}
}

// TestWrongPassword 覆盖错误卡密：统一 card_invalid 且不消耗卡。
func TestWrongPassword(t *testing.T) {
	db := testdb.Start(t)
	cleanup(t, db)
	svc := newService(t, db)
	ctx := context.Background()

	res, err := svc.Generate(ctx, chargecard.GenerateInput{Type: chargecard.TypeCoins, Count: 1, AmountMinor: 100, CreatedBy: 1})
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	c := res.Cards[0]
	_, err = svc.Redeem(ctx, 40, c.CardNo, "WRONGPASSWORD000")
	assertCode(t, err, "card_invalid")
	if got := getCard(t, db, c.CardNo); got.Status != chargecard.StatusActive {
		t.Fatalf("错误卡密后卡状态应仍为 active, got %s", got.Status)
	}

	// 卡号不存在也返回同一错误。
	_, err = svc.Redeem(ctx, 40, "NOSUCHCARD000000", "whatever")
	assertCode(t, err, "card_invalid")
}

// TestDisabledAndUsedCannotDisable 覆盖停用卡兑换被拒、已使用卡不可停用。
func TestDisabledAndUsedCannotDisable(t *testing.T) {
	db := testdb.Start(t)
	cleanup(t, db)
	svc := newService(t, db)
	ctx := context.Background()

	res, err := svc.Generate(ctx, chargecard.GenerateInput{Type: chargecard.TypeCoins, Count: 2, AmountMinor: 100, CreatedBy: 1})
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	toDisable := getCard(t, db, res.Cards[0].CardNo)
	if _, err := svc.Disable(ctx, toDisable.ID); err != nil {
		t.Fatalf("停用失败: %v", err)
	}
	_, err = svc.Redeem(ctx, 50, res.Cards[0].CardNo, res.Cards[0].Password)
	assertCode(t, err, "card_disabled")

	// 已使用的卡不能停用。
	used := res.Cards[1]
	if _, err := svc.Redeem(ctx, 50, used.CardNo, used.Password); err != nil {
		t.Fatalf("兑换失败: %v", err)
	}
	usedCard := getCard(t, db, used.CardNo)
	_, err = svc.Disable(ctx, usedCard.ID)
	assertCode(t, err, "card_used")
}

// TestExpired 覆盖过期卡兑换被拒。
func TestExpired(t *testing.T) {
	db := testdb.Start(t)
	cleanup(t, db)
	svc := newService(t, db)
	ctx := context.Background()

	past := time.Now().Add(-time.Hour)
	res, err := svc.Generate(ctx, chargecard.GenerateInput{
		Type: chargecard.TypeCoins, Count: 1, AmountMinor: 100, ExpiresAt: &past, CreatedBy: 1,
	})
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	c := res.Cards[0]
	_, err = svc.Redeem(ctx, 60, c.CardNo, c.Password)
	assertCode(t, err, "card_expired")
}
