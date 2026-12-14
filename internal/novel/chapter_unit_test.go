package novel

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
)

// 本章验证两个纯逻辑入参归一化器（不依赖数据库）：
//   - normalizeChapterAccess：章节访问类型/价格
//   - normalizePaywallInput：作品收费配置夹取与批量折扣校验
//
// 夹取边界与「非法枚举必须拒绝」是定价事故的高发点，因此逐项覆盖。

func TestNormalizeChapterAccess(t *testing.T) {
	cases := []struct {
		name       string
		access     string
		price      int64
		wantAccess string
		wantPrice  int64
		wantErr    bool
	}{
		{name: "空值默认免费", access: "", price: 0, wantAccess: "free"},
		{name: "带空白的合法值", access: " paid ", price: 12, wantAccess: "paid", wantPrice: 12},
		{name: "负数价格归零", access: "vip", price: -5, wantAccess: "vip", wantPrice: 0},
		{name: "零价格保留", access: "paid", price: 0, wantAccess: "paid", wantPrice: 0},
		{name: "大额价格不截断", access: "paid", price: 1 << 40, wantAccess: "paid", wantPrice: 1 << 40},
		{name: "非法访问类型拒绝", access: "premium", price: 1, wantErr: true},
	}
	for _, c := range cases {
		access, price, err := normalizeChapterAccess(c.access, c.price)
		if c.wantErr {
			if err == nil {
				t.Errorf("%s: 期望错误，实际通过", c.name)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: 意外错误 %v", c.name, err)
			continue
		}
		if access != c.wantAccess || price != c.wantPrice {
			t.Errorf("%s: got (%q,%d), 期望 (%q,%d)", c.name, access, price, c.wantAccess, c.wantPrice)
		}
	}
}

func TestNormalizePaywallInputClamps(t *testing.T) {
	free := -3
	price := int64(99999)
	bp := int64(12000)
	buyout := int64(-100)
	in := PaywallInput{
		PaywallMode:      " buyout ",
		FreeChapterCount: &free,
		PricePerThousand: &price,
		VIPDiscountBP:    &bp,
		BuyoutPriceCoins: &buyout,
	}
	got, err := normalizePaywallInput(in)
	if err != nil {
		t.Fatalf("normalizePaywallInput: %v", err)
	}
	if got.PaywallMode != "buyout" {
		t.Errorf("模式应去掉空白，实际 %q", got.PaywallMode)
	}
	if got.FreeChapterCount == nil || *got.FreeChapterCount != 0 {
		t.Errorf("免费章数应夹到 0，实际 %v", got.FreeChapterCount)
	}
	if got.PricePerThousand == nil || *got.PricePerThousand != maxPricePerThousand {
		t.Errorf("千字价应夹到 %d，实际 %v", maxPricePerThousand, got.PricePerThousand)
	}
	if got.VIPDiscountBP == nil || *got.VIPDiscountBP != maxVIPDiscountBP {
		t.Errorf("VIP 折扣应夹到 %d，实际 %v", maxVIPDiscountBP, got.VIPDiscountBP)
	}
	if got.BuyoutPriceCoins == nil || *got.BuyoutPriceCoins != 0 {
		t.Errorf("买断价负数应归零，实际 %v", got.BuyoutPriceCoins)
	}
}

func TestNormalizePaywallInputKeepsUnsetFieldsNil(t *testing.T) {
	got, err := normalizePaywallInput(PaywallInput{})
	if err != nil {
		t.Fatalf("normalizePaywallInput: %v", err)
	}
	if got.FreeChapterCount != nil || got.PricePerThousand != nil ||
		got.VIPDiscountBP != nil || got.BuyoutPriceCoins != nil || got.PaywallMode != "" ||
		got.BatchDiscountJSON != "" {
		t.Errorf("未提供的字段必须保持 nil/空，实际 %+v", got)
	}
}

func TestNormalizePaywallInputRejectsBadMode(t *testing.T) {
	_, err := normalizePaywallInput(PaywallInput{PaywallMode: "free_all_please"})
	if err == nil {
		t.Fatal("非法收费模式应被拒绝")
	}
	var apiErr *httpx.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "invalid_paywall_mode" {
		t.Fatalf("错误码应为 invalid_paywall_mode，实际 %v", err)
	}
}

func TestNormalizePaywallInputBatchDiscount(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{name: "合法折扣表", raw: `{"10":9000,"50":8500,"all":7500}`},
		{name: "边界值 1", raw: `{"all":1}`},
		{name: "边界值 9999", raw: `{"all":9999}`},
		{name: "空对象允许", raw: `{}`},
		{name: "0 折拒绝", raw: `{"all":0}`, wantErr: true},
		{name: "满值 10000 拒绝", raw: `{"all":10000}`, wantErr: true},
		{name: "负数拒绝", raw: `{"10":-1}`, wantErr: true},
		{name: "非数字拒绝", raw: `{"10":"9000"}`, wantErr: true},
		{name: "小数拒绝", raw: `{"10":90.5}`, wantErr: true},
		{name: "非法 JSON 拒绝", raw: `{not json`, wantErr: true},
		{name: "JSON null 拒绝", raw: `null`, wantErr: true},
		{name: "数组拒绝", raw: `[1,2,3]`, wantErr: true},
	}
	for _, c := range cases {
		got, err := normalizePaywallInput(PaywallInput{BatchDiscountJSON: c.raw})
		if c.wantErr {
			if err == nil {
				t.Errorf("%s: 期望错误，实际通过", c.name)
				continue
			}
			var apiErr *httpx.APIError
			if !errors.As(err, &apiErr) || apiErr.Code != "invalid_batch_discount" {
				t.Errorf("%s: 错误码应为 invalid_batch_discount，实际 %v", c.name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: 意外错误 %v", c.name, err)
			continue
		}
		if got.BatchDiscountJSON != c.raw {
			t.Errorf("%s: 应原样保存输入，实际 %q", c.name, got.BatchDiscountJSON)
		}
	}
}

// ---- 以下补充「策略映射」与「整数口径」的纯逻辑测试 ----
//
// paywall_settings_test.go 曾另行覆盖同样的 normalizePaywallInput 用例，
// 已合并到本文件：同一入口只保留一套断言，避免两份用例日后漂移。

func TestNormalizePaywallInputKeepsNilPointersForPartialUpdate(t *testing.T) {
	// nil 指针必须保持 nil：否则 UpdatePaywallSettings 会把未提交字段覆盖成零值。
	patch, err := normalizePaywallInput(PaywallInput{PaywallMode: "free_all"})
	if err != nil {
		t.Fatal(err)
	}
	if patch.FreeChapterCount != nil ||
		patch.PricePerThousand != nil || patch.VIPDiscountBP != nil || patch.BuyoutPriceCoins != nil {
		t.Fatalf("未提交的字段必须保持 nil，实际 %+v", patch)
	}
}

func TestSeriesPolicyModeFallback(t *testing.T) {
	// 脏数据（空模式/非法模式）必须回落「前 N 章免费」，不能让付费墙失效。
	for _, mode := range []string{"", "bogus"} {
		b := &NovelBook{
			ID: 1, IsVIPContract: true, PaywallMode: mode, FreeChapterCount: 3,
			PricePerThousand: 5, VIPDiscountBP: 8000,
		}
		policy := seriesPolicyOf(b)
		if policy.PaywallMode != paywall.ModeFreeNThenPaid {
			t.Fatalf("模式 %q 应回落 free_n_then_paid，实际 %q", mode, policy.PaywallMode)
		}
		if policy.PricePerThousand != 5 || policy.FreeEpisodeCount != 3 {
			t.Fatalf("策略字段映射错误: %+v", policy)
		}
	}
}

func TestSeriesPolicyCarriesAuthorsPricing(t *testing.T) {
	b := &NovelBook{
		ID: 9, IsVIPContract: true, PaywallMode: "free_n_then_vip",
		FreeChapterCount: 20, PricePerThousand: 7, VIPDiscountBP: 7500, BuyoutPriceCoins: 9900,
	}
	policy := seriesPolicyOf(b)
	if policy.MediaType != MediaType || policy.SeriesID != 9 ||
		policy.VIPDiscountBP != 7500 || policy.BuyoutPriceCoins != 9900 {
		t.Fatalf("策略映射不完整: %+v", policy)
	}
}

func TestAvgSubscriptionIntegerMath(t *testing.T) {
	// 千字均订必须是纯整数除法：稿费 100 分 / 2000 字 → 千字 50 分。
	if got := avgSubscriptionMinor(0, 0); got != 0 {
		t.Fatalf("零字数/零稿费应为 0，实际 %d", got)
	}
	if got := avgSubscriptionMinor(100, 2000); got != 50 {
		t.Fatalf("千字均订应为 50，实际 %d", got)
	}
	if got := avgSubscriptionMinor(1000, 3000); got != 333 {
		t.Fatalf("应向下取整为 333，实际 %d", got)
	}
}

func TestDefaultChapterTitle(t *testing.T) {
	// 自动建章发生在作者还没写标题的时候，默认名必须一眼能认、能改，
	// 且不能因为序号异常就产出「第 0 章」这种脏数据。
	cases := []struct {
		no   int
		want string
	}{
		{no: 1, want: "第 1 章"},
		{no: 132, want: "第 132 章"},
		{no: 0, want: "未命名章节"},
		{no: -3, want: "未命名章节"},
	}
	for _, c := range cases {
		if got := DefaultChapterTitle(c.no); got != c.want {
			t.Errorf("DefaultChapterTitle(%d) = %q，期望 %q", c.no, got, c.want)
		}
	}
}

func TestWithChapterNoRetry(t *testing.T) {
	// 并发建章撞 UNIQUE(book_id, chapter_no) 时的重试口径：
	//   - 只重试 23505，其它错误一次都不重跑；
	//   - 重试次数有上限，超了就把冲突原样交出去（由上层翻成 409）。
	conflict := func() error { return &pgconn.PgError{Code: "23505"} }

	t.Run("冲突后重试成功", func(t *testing.T) {
		calls := 0
		err := withChapterNoRetry(context.Background(), 4, func() error {
			calls++
			if calls < 3 {
				return conflict()
			}
			return nil
		})
		if err != nil {
			t.Fatalf("应当重试成功，实际 %v", err)
		}
		if calls != 3 {
			t.Fatalf("应当尝试 3 次，实际 %d 次", calls)
		}
	})

	t.Run("包装过的冲突也能识别", func(t *testing.T) {
		calls := 0
		err := withChapterNoRetry(context.Background(), 4, func() error {
			calls++
			if calls == 1 {
				return fmt.Errorf("insert chapter: %w", conflict())
			}
			return nil
		})
		if err != nil || calls != 2 {
			t.Fatalf("包装过的 23505 应当重试一次，实际 err=%v calls=%d", err, calls)
		}
	})

	t.Run("一直冲突则用尽次数后返回冲突", func(t *testing.T) {
		calls := 0
		err := withChapterNoRetry(context.Background(), 3, func() error {
			calls++
			return conflict()
		})
		if calls != 3 {
			t.Fatalf("最多尝试 3 次，实际 %d 次", calls)
		}
		if !isChapterNoConflict(err) {
			t.Fatalf("应当把冲突原样返回，实际 %v", err)
		}
	})

	t.Run("非冲突错误不重试", func(t *testing.T) {
		calls := 0
		boom := errors.New("作品不存在")
		err := withChapterNoRetry(context.Background(), 4, func() error {
			calls++
			return boom
		})
		if calls != 1 || !errors.Is(err, boom) {
			t.Fatalf("非 23505 不应重试，实际 calls=%d err=%v", calls, err)
		}
	})
}

func TestIsUniqueViolationOn(t *testing.T) {
	// 章节表上有两个唯一索引，SQLSTATE 都是 23505，但处理方式相反：
	// chapter_no 该重试换号，create_key 该读回既有章节。认错索引就会把
	// 「重复提交」当成「序号被抢」，重试四次后丢给作者一个 409。
	noConflict := &pgconn.PgError{
		Code: "23505", ConstraintName: "novel_chapters_book_id_chapter_no_key",
	}
	keyConflict := &pgconn.PgError{
		Code: "23505", ConstraintName: chapterCreateKeyIndex,
	}

	if !isUniqueViolationOn(keyConflict, chapterCreateKeyIndex) {
		t.Fatal("create_key 冲突应被识别")
	}
	if isUniqueViolationOn(noConflict, chapterCreateKeyIndex) {
		t.Fatal("章节序号冲突不应被当成 create_key 冲突")
	}
	if isUniqueViolationOn(fmt.Errorf("wrap: %w", keyConflict), chapterCreateKeyIndex) != true {
		t.Fatal("包装过的冲突也应被识别")
	}
	if isUniqueViolationOn(errors.New("boom"), chapterCreateKeyIndex) {
		t.Fatal("非 pg 错误不应被识别")
	}
	if isUniqueViolationOn(&pgconn.PgError{Code: "23503", ConstraintName: chapterCreateKeyIndex}, chapterCreateKeyIndex) {
		t.Fatal("非 23505 不应被识别")
	}
}

func TestClassifyChapterInsertError(t *testing.T) {
	// 这层映射决定「重复提交」是读回既有章节还是白重试四次。
	keyConflict := &pgconn.PgError{Code: "23505", ConstraintName: chapterCreateKeyIndex}
	noConflict := &pgconn.PgError{Code: "23505", ConstraintName: "novel_chapters_book_id_chapter_no_key"}

	if err := classifyChapterInsertError(nil); err != nil {
		t.Fatalf("插入成功应返回 nil，实际 %v", err)
	}
	if err := classifyChapterInsertError(keyConflict); !errors.Is(err, errChapterCreateKeyTaken) {
		t.Fatalf("create_key 冲突应翻成 errChapterCreateKeyTaken，实际 %v", err)
	}
	// 序号冲突必须原样透出：翻成哨兵会让 withChapterNoRetry 停止重试。
	if err := classifyChapterInsertError(noConflict); err != noConflict {
		t.Fatalf("序号冲突应原样返回，实际 %v", err)
	}
	boom := errors.New("connection reset")
	if err := classifyChapterInsertError(boom); !errors.Is(err, boom) {
		t.Fatalf("其它错误应原样返回，实际 %v", err)
	}
}
