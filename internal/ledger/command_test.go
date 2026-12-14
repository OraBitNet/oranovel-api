package ledger

import (
	"math"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// 用例翻译自 tests/asset-ledger/LedgerCommandTest.php。
func TestTransferSplitsPrincipalFeeAndNetReceipt(t *testing.T) {
	cmd, err := TransferCommand(
		"client-transfer:1:550e8400-e29b-41d4-a716-446655440000",
		"transfer", 10, 20, money.AssetBalance, 1000, 125,
		"", "", "", "", nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	wantDeltas := []int64{-875, -125, 875}
	wantTypes := []string{"transfer_out", "fee", "transfer_in"}
	var sum int64
	for i, e := range cmd.Entries {
		if e.DeltaMinor != wantDeltas[i] {
			t.Errorf("entry %d delta = %d 期望 %d", i, e.DeltaMinor, wantDeltas[i])
		}
		if e.EntryType != wantTypes[i] {
			t.Errorf("entry %d type = %q 期望 %q", i, e.EntryType, wantTypes[i])
		}
		sum += e.DeltaMinor
	}
	if sum != -125 {
		t.Errorf("分录求和 = %d 期望 -125（手续费是唯一守恒外流）", sum)
	}
	if cmd.Metadata["gross_minor"] != int64(1000) || cmd.Metadata["fee_minor"] != int64(125) || cmd.Metadata["net_minor"] != int64(875) {
		t.Errorf("metadata 不符: %#v", cmd.Metadata)
	}
}

func TestTransferRejectsNetBelowOneMinor(t *testing.T) {
	if _, err := TransferCommand("transfer:key", "transfer", 1, 2, money.AssetPoints, 10, 10, "", "", "", "", nil); err == nil {
		t.Fatal("fee==gross 应被拒绝")
	}
}

func TestTransferRejectsNegativeFeeBeforeArithmetic(t *testing.T) {
	if _, err := TransferCommand("transfer:key", "transfer", 1, 2, money.AssetPoints, math.MaxInt64, -1, "", "", "", "", nil); err == nil {
		t.Fatal("负手续费应被拒绝")
	}
}

func TestTransferOmitsZeroFeeLine(t *testing.T) {
	cmd, err := TransferCommand("t:key", "transfer", 1, 2, money.AssetBalance, 500, 0, "", "", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.Entries) != 2 {
		t.Fatalf("fee=0 时应只有两行，实际 %d", len(cmd.Entries))
	}
}

func TestValidateRejectsBadOperationKey(t *testing.T) {
	cmd := &Command{OperationKey: "bad key", Reason: "credit", Entries: []Entry{{
		UserID: 1, Asset: "points", DeltaMinor: 1, EntryType: "credit",
	}}}
	e, ok := IsError(cmd.Validate())
	if !ok || e.Code != CodeOperationKey || e.Status != 400 {
		t.Fatalf("期望 operation_key/400，实际 %#v", cmd.Validate())
	}
}

func TestPayloadHashStableForMetadataKeyOrder(t *testing.T) {
	entries := []Entry{{UserID: 1, Asset: "points", DeltaMinor: 2, EntryType: "credit"}}
	a := &Command{OperationKey: "stable:key", Reason: "credit", Entries: entries,
		Metadata: map[string]any{"b": 2, "a": 1}}
	b := &Command{OperationKey: "stable:key", Reason: "credit", Entries: entries,
		Metadata: map[string]any{"a": 1, "b": 2}}
	ha, errA := a.PayloadHash()
	hb, errB := b.PayloadHash()
	if errA != nil || errB != nil {
		t.Fatal(errA, errB)
	}
	if ha != hb {
		t.Fatalf("metadata 键序不应影响哈希: %s != %s", ha, hb)
	}
}

func TestPayloadHashChangesWithBusinessPayload(t *testing.T) {
	mk := func(delta int64) string {
		c := &Command{OperationKey: "stable:key", Reason: "credit",
			Entries: []Entry{{UserID: 1, Asset: "points", DeltaMinor: delta, EntryType: "credit"}}}
		h, err := c.PayloadHash()
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	if mk(2) == mk(3) {
		t.Fatal("载荷变化必须改变哈希")
	}
}

func TestValidateRejectsEmptyAndInvalidAsset(t *testing.T) {
	empty := &Command{OperationKey: "empty:key", Reason: "credit"}
	if e, _ := IsError(empty.Validate()); e == nil || e.Code != CodeEntries {
		t.Fatalf("空分录应报 entries，实际 %#v", empty.Validate())
	}
	invalid := &Command{OperationKey: "asset:key", Reason: "credit",
		Entries: []Entry{{UserID: 1, Asset: "cash", DeltaMinor: 1, EntryType: "credit"}}}
	if e, _ := IsError(invalid.Validate()); e == nil || e.Code != CodeAsset {
		t.Fatalf("asset=cash 应报 asset，实际 %#v", invalid.Validate())
	}
}

func TestValidateRequiresIntegerNonZeroEntryValues(t *testing.T) {
	for _, delta := range []int64{0, math.MinInt64} {
		c := &Command{OperationKey: "entry:key", Reason: "credit",
			Entries: []Entry{{UserID: 1, Asset: "points", DeltaMinor: delta, EntryType: "credit"}}}
		if e, _ := IsError(c.Validate()); e == nil || e.Code != CodeEntry {
			t.Errorf("delta=%d 应报 entry", delta)
		}
	}
}

func TestValidateRejectsNegativeActorAndBadEntryType(t *testing.T) {
	actor := &Command{OperationKey: "actor:key", Reason: "credit", ActorUserID: -1,
		Entries: []Entry{{UserID: 1, Asset: "points", DeltaMinor: 1, EntryType: "credit"}}}
	if e, _ := IsError(actor.Validate()); e == nil || e.Code != CodeActor {
		t.Errorf("负 actor 应报 actor")
	}
	typ := &Command{OperationKey: "type:key", Reason: "credit",
		Entries: []Entry{{UserID: 1, Asset: "points", DeltaMinor: 1, EntryType: "Bad Type"}}}
	if e, _ := IsError(typ.Validate()); e == nil || e.Code != CodeEntry {
		t.Errorf("非法 entry_type 应报 entry")
	}
}

func TestMetadataFloatRejected(t *testing.T) {
	c := &Command{OperationKey: "f:key", Reason: "credit",
		Entries:  []Entry{{UserID: 1, Asset: "points", DeltaMinor: 1, EntryType: "credit"}},
		Metadata: map[string]any{"ratio": 0.8}}
	if _, err := c.PayloadHash(); err == nil {
		t.Fatal("metadata 含浮点应被拒绝")
	}
}

func TestLedgerResultBalanceLookup(t *testing.T) {
	r := &Result{TransactionID: 17, Replayed: true, Balances: map[int64]map[string]int64{
		4: {"points": 25, "balance": 1234},
	}, FlowNumber: "AK20260825123456000001"}
	if r.Balance(4, "points") != 25 || r.Balance(4, "balance") != 1234 {
		t.Error("余额读取错误")
	}
	if r.Balance(99, "balance") != 0 {
		t.Error("缺省应为 0")
	}
	if r.FlowNumber != "AK20260825123456000001" || r.TransactionID != 17 || !r.Replayed {
		t.Error("结果字段错误")
	}
}
