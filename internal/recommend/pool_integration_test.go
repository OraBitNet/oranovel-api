//go:build integration

package recommend_test

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/recommend"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

func logger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fixture 返回 (服务, DB, Redis) 三元组。
func fixture(t *testing.T) (*recommend.Service, *gorm.DB, *redis.Client) {
	t.Helper()
	db := testdb.Start(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	svc := recommend.NewService(recommend.Options{
		DB: db, Redis: rdb, Events: event.New(logger()), Log: logger(), Loc: time.UTC,
	})
	return svc, db, rdb
}

// seedBook 建一本指定字数与状态的书，返回 bookID。
func seedBook(t *testing.T, db *gorm.DB, authorID int64, words int64, status string) int64 {
	t.Helper()
	if err := db.Exec(`INSERT INTO users (id, username, email, password_hash)
		VALUES (?, ?, ?, 'x') ON CONFLICT DO NOTHING`,
		authorID, "a"+itoa(authorID), "a"+itoa(authorID)+"@x.test").Error; err != nil {
		t.Fatalf("建作者失败: %v", err)
	}
	var catID int64
	if err := db.Raw(`SELECT id FROM content_categories WHERE content_type='novel' LIMIT 1`).Scan(&catID).Error; err != nil {
		t.Fatal(err)
	}
	if catID == 0 {
		if err := db.Raw(`INSERT INTO content_categories
			(content_type, channel, name, slug, path) VALUES ('novel','male','测试','cat','/')
			RETURNING id`).Scan(&catID).Error; err != nil {
			t.Fatalf("建分类失败: %v", err)
		}
	}
	var bookID int64
	if err := db.Raw(`INSERT INTO novel_books
		(author_id, category_id, channel, title, audit_status, status, total_words, latest_published_at)
		VALUES (?, ?, 'male', ?, 'approved', ?, ?, now()) RETURNING id`,
		authorID, catID, "测试书"+itoa(authorID), status, words).Scan(&bookID).Error; err != nil {
		t.Fatalf("建作品失败: %v", err)
	}
	return bookID
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

func TestTryEnterPoolRequires30kWords(t *testing.T) {
	svc, db, _ := fixture(t)
	ctx := context.Background()

	// 2.9 万字：不入池。
	short := seedBook(t, db, 201, 29000, "serializing")
	entered, err := svc.TryEnterPool(ctx, short)
	if err != nil {
		t.Fatal(err)
	}
	if entered {
		t.Fatal("不足 3 万字不应入池")
	}

	// 3 万字：入池 L1，配额 1000。
	long := seedBook(t, db, 202, 30000, "serializing")
	entered, err = svc.TryEnterPool(ctx, long)
	if err != nil {
		t.Fatal(err)
	}
	if !entered {
		t.Fatal("满 3 万字应入池")
	}
	var row struct {
		Level   int16  `gorm:"column:pool_level"`
		Total   int    `gorm:"column:quota_total"`
		Remain  int    `gorm:"column:quota_remaining"`
		Content string `gorm:"column:content_type"`
	}
	if err := db.Raw(`SELECT content_type, pool_level, quota_total, quota_remaining
		FROM content_recommend_pools WHERE target_id = ?`, long).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Content != "novel" || row.Level != 1 || row.Total != 1000 || row.Remain != 1000 {
		t.Fatalf("入池结果错误: %+v", row)
	}
}

func TestTryEnterPoolRejectsUnapprovedAndDeleted(t *testing.T) {
	svc, db, _ := fixture(t)
	ctx := context.Background()

	// 未过审：不入池。
	pending := seedBook(t, db, 203, 50000, "serializing")
	if err := db.Exec(`UPDATE novel_books SET audit_status='pending_audit' WHERE id=?`, pending).Error; err != nil {
		t.Fatal(err)
	}
	if entered, err := svc.TryEnterPool(ctx, pending); err != nil || entered {
		t.Fatalf("未过审作品不应入池: entered=%v err=%v", entered, err)
	}

	// 已软删：不入池。
	deleted := seedBook(t, db, 204, 50000, "serializing")
	if err := db.Exec(`UPDATE novel_books SET deleted_at=now() WHERE id=?`, deleted).Error; err != nil {
		t.Fatal(err)
	}
	if entered, err := svc.TryEnterPool(ctx, deleted); err != nil || entered {
		t.Fatalf("已删作品不应入池: entered=%v err=%v", entered, err)
	}

	// 暂停状态：不入池。
	paused := seedBook(t, db, 205, 50000, "paused")
	if entered, err := svc.TryEnterPool(ctx, paused); err != nil || entered {
		t.Fatalf("暂停作品不应入池: entered=%v err=%v", entered, err)
	}
}

// TestTryEnterPoolIdempotent 重复入池（并发发布两章）不得插入第二行。
func TestTryEnterPoolIdempotent(t *testing.T) {
	svc, db, _ := fixture(t)
	ctx := context.Background()
	bookID := seedBook(t, db, 206, 40000, "serializing")

	first, err := svc.TryEnterPool(ctx, bookID)
	if err != nil || !first {
		t.Fatalf("首次入池: entered=%v err=%v", first, err)
	}
	second, err := svc.TryEnterPool(ctx, bookID)
	if err != nil {
		t.Fatal(err)
	}
	if second {
		t.Fatal("重复入池应被 ON CONFLICT 拦住")
	}
	var n int64
	if err := db.Raw(`SELECT COUNT(*) FROM content_recommend_pools WHERE target_id=?`, bookID).Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("池行数 = %d, want 1", n)
	}
}

// TestEpisodePublishedTriggersPoolEntry 验证事件订阅链路：
// 发布事件后（不直接调用 TryEnterPool）作品也应入池。
func TestEpisodePublishedTriggersPoolEntry(t *testing.T) {
	db := testdb.Start(t)
	bus := event.New(logger())
	_ = recommend.NewService(recommend.Options{DB: db, Events: bus, Log: logger(), Loc: time.UTC})
	ctx := context.Background()

	book := seedBook(t, db, 207, 35000, "serializing")
	bus.Publish(ctx, event.TopicContentEpisodePublished, contractEpisode(book))

	var n int64
	if err := db.Raw(`SELECT COUNT(*) FROM content_recommend_pools WHERE target_id=?`, book).Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("事件发布后应入池，实际池行数 %d", n)
	}
}

func TestSnapshotCandidatesFiltersExhaustedQuota(t *testing.T) {
	svc, db, _ := fixture(t)
	ctx := context.Background()

	a := seedBook(t, db, 208, 40000, "serializing")
	b := seedBook(t, db, 209, 40000, "serializing")
	for _, id := range []int64{a, b} {
		if _, err := svc.TryEnterPool(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	// 把 a 的配额耗尽。
	if err := db.Exec(`UPDATE content_recommend_pools SET quota_remaining=0 WHERE target_id=?`, a).Error; err != nil {
		t.Fatal(err)
	}

	list, err := svc.SnapshotCandidates(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].BookID != b {
		t.Fatalf("只应返回配额未耗尽的书: %+v", list)
	}
}

// TestFlushCountersUpdatesQuotaAndImpressions 是曝光扣减的核心断言。
func TestFlushCountersUpdatesQuotaAndImpressions(t *testing.T) {
	svc, db, rdb := fixture(t)
	ctx := context.Background()
	book := seedBook(t, db, 210, 40000, "serializing")
	if _, err := svc.TryEnterPool(ctx, book); err != nil {
		t.Fatal(err)
	}

	// 30 次曝光 + 3 次点击。
	for i := 0; i < 30; i++ {
		svc.RecordImpressions(ctx, []int64{book})
	}
	for i := 0; i < 3; i++ {
		svc.RecordClick(ctx, book)
	}

	n, err := svc.FlushCounters(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("应至少落库一条")
	}

	var row struct {
		Impressions int64 `gorm:"column:impressions_count"`
		Clicks      int64 `gorm:"column:clicks_count"`
		Remaining   int   `gorm:"column:quota_remaining"`
	}
	if err := db.Raw(`SELECT impressions_count, clicks_count, quota_remaining
		FROM content_recommend_pools WHERE target_id=?`, book).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Impressions != 30 {
		t.Fatalf("曝光 = %d, want 30", row.Impressions)
	}
	if row.Clicks != 3 {
		t.Fatalf("点击 = %d, want 3", row.Clicks)
	}
	if row.Remaining != 1000-30 {
		t.Fatalf("剩余配额 = %d, want %d", row.Remaining, 1000-30)
	}
	// 缓冲应被清空（Lua 比较后删除）。
	if n, _ := rdb.HLen(ctx, "rec:imp:buf").Result(); n != 0 {
		t.Fatalf("曝光缓冲应清空，剩余 %d", n)
	}
}

// TestFlushCountersNeverGoesNegative 配额耗尽后继续曝光不得把剩余配额扣成负数。
func TestFlushCountersNeverGoesNegative(t *testing.T) {
	svc, db, _ := fixture(t)
	ctx := context.Background()
	book := seedBook(t, db, 211, 40000, "serializing")
	if _, err := svc.TryEnterPool(ctx, book); err != nil {
		t.Fatal(err)
	}
	// 一次性灌入 2000 次曝光（远超 1000 配额）。
	for i := 0; i < 2000; i++ {
		svc.RecordImpressions(ctx, []int64{book})
	}
	if _, err := svc.FlushCounters(ctx, 100); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := db.Raw(`SELECT quota_remaining FROM content_recommend_pools WHERE target_id=?`, book).
		Scan(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("剩余配额 = %d, want 0（不得为负）", remaining)
	}
	// 配额为 0 后不再累加曝光。
	var impressions int64
	if err := db.Raw(`SELECT impressions_count FROM content_recommend_pools WHERE target_id=?`, book).
		Scan(&impressions).Error; err != nil {
		t.Fatal(err)
	}
	if impressions != 2000 {
		t.Fatalf("首轮应计满 2000 次曝光，实际 %d", impressions)
	}
}

// TestEvaluatePromotesTopL1 是赛马晋级的核心断言：
// L1 内排名前 30% 的书被升到 L2，配额重新注满 5000。
//
// 10 本书里让其中 3 本拿到点击（进入前 30%），其余零点击 → 降级离池。
func TestEvaluatePromotesTopL1(t *testing.T) {
	svc, db, _ := fixture(t)
	ctx := context.Background()

	ids := make([]int64, 0, 10)
	for i := 0; i < 10; i++ {
		id := seedBook(t, db, int64(300+i), 40000, "serializing")
		if _, err := svc.TryEnterPool(ctx, id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	// 前 3 本有曝光 + 点击（CTR 10%），其余有曝光无点击。
	for i, id := range ids {
		impressions, clicks := int64(1000), int64(0)
		if i < 3 {
			clicks = 100
		}
		if err := db.Exec(`UPDATE content_recommend_pools
			SET impressions_count=?, clicks_count=? WHERE target_id=?`,
			impressions, clicks, id).Error; err != nil {
			t.Fatal(err)
		}
	}

	changed, err := svc.Evaluate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if changed == 0 {
		t.Fatal("应有等级变化")
	}

	// 前 3 本升到 L2 且配额 5000。
	for i := 0; i < 3; i++ {
		var row struct {
			Level  int16  `gorm:"column:pool_level"`
			Total  int    `gorm:"column:quota_total"`
			Remain int    `gorm:"column:quota_remaining"`
			Score  string `gorm:"column:horse_score"`
		}
		if err := db.Raw(`SELECT pool_level, quota_total, quota_remaining, horse_score::text AS score
			FROM content_recommend_pools WHERE target_id=?`, ids[i]).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		if row.Level != 2 {
			t.Fatalf("书 %d 应为 L2，实际 L%d（score=%s）", ids[i], row.Level, row.Score)
		}
		if row.Total != 5000 || row.Remain != 5000 {
			t.Fatalf("书 %d 配额应注满 5000，实际 total=%d remaining=%d", ids[i], row.Total, row.Remain)
		}
		if row.Score == "0.00" {
			t.Fatalf("书 %d 的赛马分不应为 0", ids[i])
		}
	}

	// 其余 7 本：曝光达标但零点击 → 未达标，LL1 直接降为离池（pool_level = 0）。
	// 这正是「未达标自动降级」的语义：不给零点击作品继续消耗曝光。
	var offline int64
	if err := db.Raw(`SELECT COUNT(*) FROM content_recommend_pools
		WHERE target_id = ANY($1::bigint[]) AND pool_level = 0`, ids[3:]).Scan(&offline).Error; err != nil {
		t.Fatal(err)
	}
	if offline != 7 {
		t.Fatalf("余下 7 本应离池，实际 %d", offline)
	}
}

// TestEvaluateDemotesStalledBook 断更超过 3 天的书降一级。
func TestEvaluateDemotesStalledBook(t *testing.T) {
	svc, db, _ := fixture(t)
	ctx := context.Background()
	book := seedBook(t, db, 220, 40000, "serializing")
	if _, err := svc.TryEnterPool(ctx, book); err != nil {
		t.Fatal(err)
	}
	// 升到 L3 并让最后更新时间停在 10 天前。
	if err := db.Exec(`UPDATE content_recommend_pools SET pool_level=3, quota_total=20000, quota_remaining=20000
		WHERE target_id=?`, book).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`UPDATE novel_books SET latest_published_at = now() - interval '10 days' WHERE id=?`, book).Error; err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Evaluate(ctx); err != nil {
		t.Fatal(err)
	}
	var level int16
	if err := db.Raw(`SELECT pool_level FROM content_recommend_pools WHERE target_id=?`, book).
		Scan(&level).Error; err != nil {
		t.Fatal(err)
	}
	if level != 2 {
		t.Fatalf("断更书应从 L3 降到 L2，实际 L%d", level)
	}
}

// TestSetLevelAndBoost 覆盖后台人工干预的两个写接口。
func TestSetLevelAndBoost(t *testing.T) {
	svc, db, _ := fixture(t)
	ctx := context.Background()
	book := seedBook(t, db, 221, 40000, "serializing")
	if _, err := svc.TryEnterPool(ctx, book); err != nil {
		t.Fatal(err)
	}

	if err := svc.SetLevel(ctx, "novel", book, 3); err != nil {
		t.Fatal(err)
	}
	var row struct {
		Level  int16 `gorm:"column:pool_level"`
		Total  int   `gorm:"column:quota_total"`
		Remain int   `gorm:"column:quota_remaining"`
	}
	if err := db.Raw(`SELECT pool_level, quota_total, quota_remaining
		FROM content_recommend_pools WHERE target_id=?`, book).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Level != 3 || row.Total != 20000 || row.Remain != 20000 {
		t.Fatalf("强制升级结果错误: %+v", row)
	}

	if err := svc.SetBoostBP(ctx, "novel", book, 150); err != nil {
		t.Fatal(err)
	}
	var boost string
	if err := db.Raw(`SELECT manual_boost_weight::text FROM content_recommend_pools WHERE target_id=?`, book).
		Scan(&boost).Error; err != nil {
		t.Fatal(err)
	}
	if boost != "1.50" {
		t.Fatalf("加权系数 = %q, want 1.50", boost)
	}
	// 幂等：同值再写一次不报错。
	if err := svc.SetBoostBP(ctx, "novel", book, 150); err != nil {
		t.Fatalf("同值重写应幂等: %v", err)
	}
	// 越界被拒。
	if err := svc.SetBoostBP(ctx, "novel", book, 1000); err == nil {
		t.Fatal("超过 9.99 应被拒绝")
	}
	// 不在池的书返回 404 语义错误。
	if err := svc.SetBoostBP(ctx, "novel", 999999, 100); err == nil {
		t.Fatal("不存在的池成员应报错")
	}
}

// TestListPoolsJoinsBookMetadata 后台列表要能显示书名与字数。
func TestListPoolsJoinsBookMetadata(t *testing.T) {
	svc, db, _ := fixture(t)
	ctx := context.Background()
	book := seedBook(t, db, 222, 40000, "serializing")
	if _, err := svc.TryEnterPool(ctx, book); err != nil {
		t.Fatal(err)
	}
	items, total, err := svc.ListPools(ctx, 0, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("列表 = %d/%d", len(items), total)
	}
	if items[0].Title == "" || items[0].TotalWords != 40000 {
		t.Fatalf("作品元数据缺失: %+v", items[0])
	}
	if items[0].BoostBP != 100 {
		t.Fatalf("默认加权应为 1.00（100bp），实际 %d", items[0].BoostBP)
	}
}

// TestTasteFlushMergesWeights 画像信号落库后应累加进 JSONB。
func TestTasteFlushMergesWeights(t *testing.T) {
	svc, db, _ := fixture(t)
	ctx := context.Background()
	book := seedBook(t, db, 223, 40000, "serializing")

	// 给书打两个标签。
	var tagIDs []int64
	for i := 0; i < 2; i++ {
		var id int64
		if err := db.Raw(`INSERT INTO content_tags (content_type, name, slug, tag_group)
			VALUES ('novel', ?, ?, 'test') RETURNING id`,
			"标签"+itoa(int64(i)), "tag"+itoa(int64(i))).Scan(&id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`INSERT INTO content_tag_relations (content_type, target_id, tag_id)
			VALUES ('novel', ?, ?)`, book, id).Error; err != nil {
			t.Fatal(err)
		}
		tagIDs = append(tagIDs, id)
	}
	if err := db.Exec(`INSERT INTO users (id, username, email, password_hash)
		VALUES (500, 'reader500', 'r500@x.test', 'x') ON CONFLICT DO NOTHING`).Error; err != nil {
		t.Fatal(err)
	}

	// 加书架 2 + 付费 5 = 7。
	if err := svc.BumpTaste(ctx, 500, book, recommend.SignalShelf); err != nil {
		t.Fatal(err)
	}
	if err := svc.BumpTaste(ctx, 500, book, recommend.SignalPurchase); err != nil {
		t.Fatal(err)
	}
	n, err := svc.FlushTaste(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("应落库 1 个用户，实际 %d", n)
	}

	weights, err := svc.TasteVector(ctx, 500)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range tagIDs {
		key := itoa(id)
		if weights[key] != 7 {
			t.Fatalf("标签 %s 权重 = %d, want 7（全部=%v）", key, weights[key], weights)
		}
	}

	// 再来一次深度阅读：3 → 10。
	if err := svc.BumpTaste(ctx, 500, book, recommend.SignalDeepRead); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.FlushTaste(ctx, 100); err != nil {
		t.Fatal(err)
	}
	weights, _ = svc.TasteVector(ctx, 500)
	if weights[itoa(tagIDs[0])] != 10 {
		t.Fatalf("累加后权重 = %d, want 10", weights[itoa(tagIDs[0])])
	}
}

// TestCoReadCacheBuild 共读矩阵：两个用户同时收藏两本书才形成边。
func TestCoReadCacheBuild(t *testing.T) {
	svc, db, rdb := fixture(t)
	ctx := context.Background()

	a := seedBook(t, db, 230, 40000, "serializing")
	b := seedBook(t, db, 231, 40000, "serializing")
	for _, id := range []int64{a, b} {
		if _, err := svc.TryEnterPool(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	// 3 个用户同时收藏 a 与 b；1 个用户只收藏 a。
	for uid := int64(600); uid < 603; uid++ {
		if err := db.Exec(`INSERT INTO users (id, username, email, password_hash)
			VALUES (?, ?, ?, 'x') ON CONFLICT DO NOTHING`, uid, "u"+itoa(uid), "u"+itoa(uid)+"@x.test").Error; err != nil {
			t.Fatal(err)
		}
		for _, book := range []int64{a, b} {
			if err := db.Exec(`INSERT INTO novel_bookshelves (user_id, book_id)
				VALUES (?, ?) ON CONFLICT DO NOTHING`, uid, book).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := db.Exec(`INSERT INTO users (id, username, email, password_hash)
		VALUES (699, 'u699', 'u699@x.test', 'x') ON CONFLICT DO NOTHING`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO novel_bookshelves (user_id, book_id) VALUES (699, ?)`, a).Error; err != nil {
		t.Fatal(err)
	}

	edges, err := svc.BuildCoReadCache(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if edges == 0 {
		t.Fatal("应生成共读边")
	}

	neighbors, err := svc.CoRead(ctx, a, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, id := range neighbors {
		if id == b {
			found = true
		}
	}
	if !found {
		t.Fatalf("a 的共读邻居应含 b，实际 %v", neighbors)
	}
	// a↔b 的共读人数是 3。
	score, err := rdb.ZScore(ctx, "rec:co:"+itoa(a), itoa(b)).Result()
	if err != nil {
		t.Fatal(err)
	}
	if int(score) != 3 {
		t.Fatalf("共读强度 = %v, want 3", score)
	}
}

// contractEpisode 构造发布事件载荷。
func contractEpisode(bookID int64) contract.EpisodePublished {
	return contract.EpisodePublished{
		ContentType: "novel", SeriesID: bookID, EpisodeID: 1, EpisodeNo: 1,
		PublishedAt: time.Now(),
	}
}
