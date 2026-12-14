package ledger

import (
	"testing"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/money"
)

func TestRoundBasisPointsHalfUp(t *testing.T) {
	cases := []struct {
		amount int64
		bp     int
		want   int64
	}{
		{0, 5000, 0},
		{100, 5000, 50},
		{101, 5000, 51},   // 50.5 向上
		{1, 5000, 1},      // 0.5 向上
		{1, 4999, 0},      // 0.4999 向下
		{999, 10000, 999}, // 100%
		{999, 0, 0},       // 0%
		{-5, 5000, 0},     // 负数直接 0
	}
	for _, c := range cases {
		if got := roundBasisPoints(c.amount, c.bp); got != c.want {
			t.Errorf("roundBasisPoints(%d, %d) = %d，期望 %d", c.amount, c.bp, got, c.want)
		}
	}
}

func TestMin64(t *testing.T) {
	if min64(3, 5) != 3 || min64(5, 3) != 3 || min64(4, 4) != 4 || min64(-1, 2) != -1 {
		t.Error("min64 结果错误")
	}
}

func TestDualPayloadHashIsStableAndSensitive(t *testing.T) {
	base := &DualConsumeRequest{
		OperationKey: "buy:1", UserID: 7, AmountMinor: 100, AuthorID: 9,
		AuthorShareBP: 5000, Reason: "chapter_purchase", RefType: "chapter", RefKey: "42",
		ActorUserID: 7, Metadata: map[string]any{"a": 1, "b": 2},
	}
	h1, err := dualPayloadHash(base)
	if err != nil {
		t.Fatal(err)
	}

	// metadata 键序无关。
	reordered := *base
	reordered.Metadata = map[string]any{"b": 2, "a": 1}
	h2, _ := dualPayloadHash(&reordered)
	if h1 != h2 {
		t.Error("metadata 键序不应影响双轨哈希")
	}

	// 任一业务字段变化都必须改变哈希。
	for name, mutate := range map[string]func(*DualConsumeRequest){
		"amount":   func(r *DualConsumeRequest) { r.AmountMinor = 101 },
		"author":   func(r *DualConsumeRequest) { r.AuthorID = 10 },
		"share":    func(r *DualConsumeRequest) { r.AuthorShareBP = 6000 },
		"ref_key":  func(r *DualConsumeRequest) { r.RefKey = "43" },
		"metadata": func(r *DualConsumeRequest) { r.Metadata = map[string]any{"a": 1, "b": 3} },
	} {
		r := *base
		r.Metadata = map[string]any{"a": 1, "b": 2}
		mutate(&r)
		h, err := dualPayloadHash(&r)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if h == h1 {
			t.Errorf("字段 %s 变化后哈希未变", name)
		}
	}
}

func TestDualPayloadHashRejectsFloats(t *testing.T) {
	req := &DualConsumeRequest{
		OperationKey: "buy:1", UserID: 1, AmountMinor: 10, Reason: "chapter_purchase",
		Metadata: map[string]any{"ratio": 0.8},
	}
	if _, err := dualPayloadHash(req); err == nil {
		t.Fatal("metadata 含浮点应被拒绝")
	}
}

func TestValidateDual(t *testing.T) {
	valid := DualConsumeRequest{
		OperationKey: "buy:1", UserID: 1, AmountMinor: 100, AuthorID: 2,
		AuthorShareBP: 5000, Reason: "chapter_purchase",
	}
	if err := validateDual(&valid); err != nil {
		t.Fatalf("合法请求被拒绝: %v", err)
	}

	cases := map[string]struct {
		mutate func(*DualConsumeRequest)
		code   string
	}{
		"零金额":  {func(r *DualConsumeRequest) { r.AmountMinor = 0 }, CodeAmount},
		"负金额":  {func(r *DualConsumeRequest) { r.AmountMinor = -1 }, CodeAmount},
		"负用户":  {func(r *DualConsumeRequest) { r.UserID = 0 }, CodeEntry},
		"负作者":  {func(r *DualConsumeRequest) { r.AuthorID = -1 }, CodeEntry},
		"自购":   {func(r *DualConsumeRequest) { r.AuthorID = r.UserID }, CodeTransfer},
		"分成过大": {func(r *DualConsumeRequest) { r.AuthorShareBP = 10001 }, CodeAmount},
		"分成负":  {func(r *DualConsumeRequest) { r.AuthorShareBP = -1 }, CodeAmount},
		"空操作键": {func(r *DualConsumeRequest) { r.OperationKey = "" }, CodeOperationKey},
		"坏原因":  {func(r *DualConsumeRequest) { r.Reason = "Bad Reason" }, CodeReason},
	}
	for name, c := range cases {
		r := valid
		c.mutate(&r)
		e, ok := IsError(validateDual(&r))
		if !ok || e.Code != c.code {
			t.Errorf("%s: 期望 %s，实际 %#v", name, c.code, validateDual(&r))
		}
	}
}

func TestValidateDualAllowsZeroAuthor(t *testing.T) {
	r := &DualConsumeRequest{
		OperationKey: "renew:1", UserID: 1, AmountMinor: 100, AuthorID: 0,
		Reason: "instance_renew",
	}
	if err := validateDual(r); err != nil {
		t.Fatalf("无作者消费应被允许: %v", err)
	}
}

func TestValidateGrant(t *testing.T) {
	future := time.Now().Add(time.Hour)
	valid := GrantBonusRequest{
		UserID: 1, SourceOpKey: "campaign:2026:w1", InitialCoins: 100, ExpiresAt: future,
	}
	if err := validateGrant(&valid); err != nil {
		t.Fatalf("合法发放被拒绝: %v", err)
	}
	if err := validateGrant(nil); err == nil {
		t.Error("nil 请求应被拒绝")
	}

	cases := map[string]struct {
		mutate func(*GrantBonusRequest)
	}{
		"零数量":   {func(r *GrantBonusRequest) { r.InitialCoins = 0 }},
		"负数量":   {func(r *GrantBonusRequest) { r.InitialCoins = -5 }},
		"无过期时间": {func(r *GrantBonusRequest) { r.ExpiresAt = time.Time{} }},
		"空幂等键":  {func(r *GrantBonusRequest) { r.SourceOpKey = "" }},
		"幂等键超长": {func(r *GrantBonusRequest) { r.SourceOpKey = string(make([]byte, 200)) }},
		"零用户":   {func(r *GrantBonusRequest) { r.UserID = 0 }},
	}
	for name, c := range cases {
		r := valid
		c.mutate(&r)
		if err := validateGrant(&r); err == nil {
			t.Errorf("%s: 应被拒绝", name)
		}
	}
}

func TestGrantKeyIsBoundedAndDeterministic(t *testing.T) {
	long := "campaign:" + string(make([]byte, 120))
	k1, k2 := grantKey(long), grantKey(long)
	if k1 != k2 {
		t.Error("同一发放键必须派生出同一账本键")
	}
	if len(k1) > MaxKeyLen {
		t.Errorf("派生键长度 %d 超出 %d", len(k1), MaxKeyLen)
	}
	if !validOperationKey(k1) {
		t.Errorf("派生键字符集非法: %q", k1)
	}
	if grantKey("a") == grantKey("b") {
		t.Error("不同发放键不应碰撞")
	}
}

func TestSplitResultReconstructsFromEntries(t *testing.T) {
	req := &DualConsumeRequest{UserID: 7, AuthorID: 9}
	res := &Result{Entries: []PostedEntry{
		{UserID: 7, Asset: assetCoinsBonus, DeltaMinor: -40},
		{UserID: 7, Asset: assetCoinsPaid, DeltaMinor: -60},
		{UserID: 9, Asset: assetRoyaltyCash, DeltaMinor: 30},
		{UserID: 9, Asset: assetSubsidyPool, DeltaMinor: 20},
	}}
	got := splitResult(res, req)
	if got.BonusConsumedMinor != 40 || got.PaidConsumedMinor != 60 {
		t.Errorf("消费拆分错误: bonus=%d paid=%d", got.BonusConsumedMinor, got.PaidConsumedMinor)
	}
	if got.CashShareMinor != 30 || got.SubsidyShareMinor != 20 {
		t.Errorf("分账拆分错误: cash=%d subsidy=%d", got.CashShareMinor, got.SubsidyShareMinor)
	}
}

func TestSplitResultHandlesNoAuthor(t *testing.T) {
	req := &DualConsumeRequest{UserID: 7, AuthorID: 0}
	res := &Result{Entries: []PostedEntry{
		{UserID: 7, Asset: assetCoinsPaid, DeltaMinor: -100},
	}}
	got := splitResult(res, req)
	if got.PaidConsumedMinor != 100 || got.CashShareMinor != 0 || got.SubsidyShareMinor != 0 {
		t.Errorf("无作者时不应产生分账: %#v", got)
	}
}

func TestDualAccountRefsDedupesSelfPurchase(t *testing.T) {
	// 自购已被校验拒绝，但锁集合本身也必须能安全去重。
	refs := sortAccounts(dualAccountRefs(&DualConsumeRequest{UserID: 7, AuthorID: 7}))
	if len(refs) != 4 {
		t.Fatalf("锁集合应去重为 4 个账户，实际 %d", len(refs))
	}
	for i := 1; i < len(refs); i++ {
		prev, cur := refs[i-1], refs[i]
		if prev.asset > cur.asset || (prev.asset == cur.asset && prev.userID >= cur.userID) {
			t.Fatalf("锁序不是 (asset, user_id) 升序: %#v", refs)
		}
	}
}

func TestAssetTypesAreRegistered(t *testing.T) {
	for _, a := range []money.AssetType{
		money.AssetCoinsPaid, money.AssetCoinsBonus,
		money.AssetRoyaltyCash, money.AssetSubsidyPool,
		money.AssetStakeEscrow,
	} {
		if !a.Valid() {
			t.Errorf("%s 未注册为合法资产", a)
		}
		if len(a) > 16 {
			t.Errorf("%s 超出 ledger_accounts.asset varchar(16)", a)
		}
		if !a.IsCurrency() {
			t.Errorf("%s 应使用两位小数货币口径", a)
		}
	}
	if !money.AssetCoinsBonus.IsLotBacked() {
		t.Error("coins_bonus 必须被标记为批次背书资产")
	}
	if money.AssetCoinsPaid.IsLotBacked() {
		t.Error("coins_paid 不应被标记为批次背书资产")
	}
}
