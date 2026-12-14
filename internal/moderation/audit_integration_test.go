//go:build integration

package moderation_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/moderation"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

func logger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// stubDriver 是可控的 L3 驱动（避免测试依赖外网）。
type stubDriver struct {
	verdict  contract.Verdict
	reason   string
	snippets []string
	err      error
	// lastInput 记录收到的入参，用于断言 L1 命中词被透传。
	lastInput contract.ModerationInput
}

func (s *stubDriver) ID() string { return "stub" }

func (s *stubDriver) Check(_ context.Context, in contract.ModerationInput) (contract.ModerationResult, error) {
	s.lastInput = in
	if s.err != nil {
		return contract.ModerationResult{}, s.err
	}
	return contract.ModerationResult{
		Verdict: s.verdict, RiskLevel: string(s.verdict),
		Reason: s.reason, Snippets: s.snippets,
	}, nil
}

type fixtureOpts struct {
	verdict contract.Verdict
	words   []moderation.Word
	driver  contract.ModerationDriver
	noPromo bool
}

// fixture 组装审核服务：真实 DB + 真实 novel 服务（作为 ChapterPromoter）。
func fixture(t *testing.T, opts fixtureOpts) (*moderation.AuditService, *novel.Service, *gorm.DB) {
	t.Helper()
	db := testdb.Start(t)
	novelSvc := novel.NewService(novel.Options{DB: db, Loc: time.UTC, Log: logger()})

	ac := moderation.NewAutomatonStore()
	ac.Replace(moderation.BuildAC(opts.words), 1)

	driver := opts.driver
	if driver == nil {
		driver = &stubDriver{verdict: opts.verdict}
	}
	var promoter contract.ChapterPromoter
	if !opts.noPromo {
		promoter = novelSvc
	}
	svc := moderation.NewAuditService(moderation.AuditOptions{
		DB: db, AC: ac, Driver: driver,
		Reputation: moderation.NewReputation(db),
		Promoter:   promoter,
		Log:        logger(),
	})
	return svc, novelSvc, db
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

// seedBook 建作者 + 分类 + 作品，返回 bookID。
func seedBook(t *testing.T, db *gorm.DB, authorID int64) int64 {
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
		(author_id, category_id, channel, title) VALUES (?, ?, 'male', ?) RETURNING id`,
		authorID, catID, "测试书"+itoa(authorID)).Scan(&bookID).Error; err != nil {
		t.Fatalf("建作品失败: %v", err)
	}
	return bookID
}

// TestABEditAtomicOverwriteOnSafe 是阶段 8 的核心集成用例：
//
//	发布章节 → 作者改文（pending_audit）→ L3 判定 safe →
//	content_text 换成新版、paragraphs_json 重算、pending 清空、audit_status=approved。
func TestABEditAtomicOverwriteOnSafe(t *testing.T) {
	svc, novelSvc, db := fixture(t, fixtureOpts{verdict: contract.VerdictSafe})
	ctx := context.Background()

	bookID := seedBook(t, db, 401)

	live := "线上第一版正文。\n第二段内容。"
	ch, err := novelSvc.SaveChapter(ctx, bookID, 401, novel.ChapterInput{
		Title: "第 1 章", ContentText: live,
	})
	if err != nil {
		t.Fatalf("SaveChapter: %v", err)
	}
	if _, err := novelSvc.PublishChapter(ctx, ch.ID, 401); err != nil {
		t.Fatalf("PublishChapter: %v", err)
	}

	// 作者修文 → 线上内容不动，只写待审副本。
	updated := "修改后的第二版正文。\n全新的第二段。\n新增的第三段。"
	if _, err := novelSvc.UpdateChapter(ctx, ch.ID, 401, novel.ChapterInput{
		Title: "第 1 章（修）", ContentText: updated,
	}); err != nil {
		t.Fatalf("UpdateChapter: %v", err)
	}
	assertChapterState(t, db, ch.ID, "pending_audit", live)

	// 模拟审核漏斗写入任务（真实流程由 Gate 完成，这里直接构造以聚焦 L3 分支）。
	taskID := insertTask(t, db, moderation.TargetNovelChapter, ch.ID, 401, updated)

	status, err := svc.SubmitL3(ctx, taskID)
	if err != nil {
		t.Fatalf("SubmitL3: %v", err)
	}
	if status != moderation.TaskApproved {
		t.Fatalf("L3 safe 应批准，实际 %q", status)
	}

	// 断言原子覆盖的四件事。
	var row struct {
		Title    string `gorm:"column:title"`
		Content  string `gorm:"column:content_text"`
		Pending  string `gorm:"column:pending_content_text"`
		Audit    string `gorm:"column:audit_status"`
		ParaJSON []byte `gorm:"column:paragraphs_json"`
		WordCnt  int    `gorm:"column:word_count"`
	}
	if err := db.Raw(`SELECT title, content_text, pending_content_text, audit_status,
		paragraphs_json, word_count FROM novel_chapters WHERE id = ?`, ch.ID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(row.Content, "第二版") {
		t.Fatalf("content_text 未切换到新版: %q", row.Content)
	}
	if row.Pending != "" {
		t.Fatalf("pending_content_text 应清空，实际 %q", row.Pending)
	}
	if row.Audit != "approved" {
		t.Fatalf("audit_status = %q, want approved", row.Audit)
	}
	if !strings.Contains(row.Title, "修") {
		t.Fatalf("title 未切到新版: %q", row.Title)
	}

	// paragraphs_json 必须与新版一致（段评靠 para_hash 对齐原句）。
	var paras []struct {
		Hash string `json:"hash"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(row.ParaJSON, &paras); err != nil {
		t.Fatalf("paragraphs_json 解析失败: %v", err)
	}
	if len(paras) != 3 {
		t.Fatalf("新版有 3 段，实际 %d 段: %+v", len(paras), paras)
	}
	if !strings.Contains(paras[2].Text, "第三段") {
		t.Fatalf("末段内容错误: %q", paras[2].Text)
	}
	// 用与 novel 相同的切分规则重算，逐段比对 hash（证明是完全重算而不是沿用旧值）。
	wantParas, wantWords := novel.PrepareParagraphs(updated)
	if row.WordCnt != wantWords {
		t.Fatalf("word_count = %d, want %d", row.WordCnt, wantWords)
	}
	for i := range wantParas {
		if paras[i].Hash != wantParas[i].Hash {
			t.Fatalf("第 %d 段 hash = %s, want %s", i, paras[i].Hash, wantParas[i].Hash)
		}
	}

}

// TestABEditNotPromotedWhenDriverMissing 未装配 Promoter 时，
// 即便 L3 判 safe 也**绝不**自动上线，任务保持 pending。
func TestABEditNotPromotedWhenDriverMissing(t *testing.T) {
	svc, novelSvc, db := fixture(t, fixtureOpts{
		verdict: contract.VerdictSafe, noPromo: true,
	})
	ctx := context.Background()
	bookID := seedBook(t, db, 402)

	ch, _ := novelSvc.SaveChapter(ctx, bookID, 402, novel.ChapterInput{Title: "第 1 章", ContentText: "旧正文"})
	if _, err := novelSvc.PublishChapter(ctx, ch.ID, 402); err != nil {
		t.Fatal(err)
	}
	_, _ = novelSvc.UpdateChapter(ctx, ch.ID, 402, novel.ChapterInput{Title: "第 1 章", ContentText: "新正文"})

	taskID := insertTask(t, db, moderation.TargetNovelChapter, ch.ID, 402, "新正文")
	status, err := svc.SubmitL3(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if status != moderation.TaskPending {
		t.Fatalf("未装配 Promoter 时应保持 pending，实际 %q", status)
	}
	assertChapterState(t, db, ch.ID, "pending_audit", "旧正文")
}

// TestSubmitL3SuspiciousKeepsPending suspicious 结论写入任务但保持待审。
func TestSubmitL3SuspiciousKeepsPending(t *testing.T) {
	stub := &stubDriver{verdict: contract.VerdictSuspicious, reason: "疑似引流", snippets: []string{"加V"}}
	svc, _, db := fixture(t, fixtureOpts{driver: stub})
	ctx := context.Background()

	taskID := insertTask(t, db, moderation.TargetParaComment, 1, 403, "加V看片")
	status, err := svc.SubmitL3(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if status != moderation.TaskPending {
		t.Fatalf("suspicious 应保持 pending，实际 %q", status)
	}

	var row struct {
		Risk     string `gorm:"column:ai_risk_level"`
		Reason   string `gorm:"column:ai_reason"`
		Snippets []byte `gorm:"column:risky_snippets"`
	}
	if err := db.Raw(`SELECT ai_risk_level, ai_reason, risky_snippets FROM moderation_tasks WHERE id=?`, taskID).
		Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Risk != "suspicious" || row.Reason != "疑似引流" {
		t.Fatalf("AI 结论未回写: %+v", row)
	}
	var snippets []string
	if err := json.Unmarshal(row.Snippets, &snippets); err != nil {
		t.Fatal(err)
	}
	if len(snippets) != 1 || snippets[0] != "加V" {
		t.Fatalf("风险片段 = %v", snippets)
	}
}

// TestSubmitL3ViolationKeepsPending violation 同样留在人工队列。
func TestSubmitL3ViolationKeepsPending(t *testing.T) {
	stub := &stubDriver{verdict: contract.VerdictViolation, reason: "明确违规"}
	svc, _, db := fixture(t, fixtureOpts{driver: stub})
	ctx := context.Background()
	taskID := insertTask(t, db, moderation.TargetForumTopic, 1, 404, "违规内容")
	status, err := svc.SubmitL3(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if status != moderation.TaskPending {
		t.Fatalf("violation 应保持 pending，实际 %q", status)
	}
}

// TestSubmitL3DriverErrorKeepsPending 网络/超时错误不得让任务消失或放行。
func TestSubmitL3DriverErrorKeepsPending(t *testing.T) {
	stub := &stubDriver{err: context.DeadlineExceeded}
	svc, _, db := fixture(t, fixtureOpts{driver: stub})
	ctx := context.Background()
	taskID := insertTask(t, db, moderation.TargetParaComment, 1, 405, "内容")

	status, err := svc.SubmitL3(ctx, taskID)
	if err != nil {
		t.Fatalf("驱动错误不应冒泡: %v", err)
	}
	if status != moderation.TaskPending {
		t.Fatalf("应保持 pending，实际 %q", status)
	}
	var reason string
	if err := db.Raw(`SELECT ai_reason FROM moderation_tasks WHERE id=?`, taskID).Scan(&reason).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reason, "AI 审核失败") {
		t.Fatalf("应记录失败原因，实际 %q", reason)
	}
}

// TestSubmitL3IdempotentOnReviewedTask 已被人审处理过的任务不再二次执行。
func TestSubmitL3IdempotentOnReviewedTask(t *testing.T) {
	stub := &stubDriver{verdict: contract.VerdictViolation}
	svc, _, db := fixture(t, fixtureOpts{driver: stub})
	ctx := context.Background()
	taskID := insertTask(t, db, moderation.TargetParaComment, 1, 406, "内容")
	if err := db.Exec(`UPDATE moderation_tasks SET status='rejected' WHERE id=?`, taskID).Error; err != nil {
		t.Fatal(err)
	}
	status, err := svc.SubmitL3(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if status != moderation.TaskRejected {
		t.Fatalf("已处理任务应原样返回，实际 %q", status)
	}
	if stub.lastInput.TargetID != 0 {
		t.Fatal("已处理的任务不应再调用 L3 驱动")
	}
}

// TestSubmitL3PassesL1Hits 验证 L1 命中词随任务传给 L3。
func TestSubmitL3PassesL1Hits(t *testing.T) {
	stub := &stubDriver{verdict: contract.VerdictSafe}
	svc, _, db := fixture(t, fixtureOpts{driver: stub})
	ctx := context.Background()
	taskID := insertTaskWithHits(t, db, moderation.TargetParaComment, 1, 407, "加微信", []string{"微信"})
	if _, err := svc.SubmitL3(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	if len(stub.lastInput.HitWords) != 1 || stub.lastInput.HitWords[0] != "微信" {
		t.Fatalf("L1 命中词未透传: %v", stub.lastInput.HitWords)
	}
}

// TestGateBlocksBlockLevelWord block 级词当场拒绝，且不写任务。
func TestGateBlocksBlockLevelWord(t *testing.T) {
	svc, _, db := fixture(t, fixtureOpts{
		words: []moderation.Word{{Text: "代开发票", ActionLevel: moderation.ActionBlock}},
	})
	ctx := context.Background()

	res, err := svc.Gate(ctx, moderation.GateInput{
		TargetType: moderation.TargetParaComment, TargetID: 1, AuthorID: 410,
		Content: "需要代开发票请联系", SupportsShadow: true,
	})
	if err == nil {
		t.Fatal("block 级词应被拒绝")
	}
	var blocked *moderation.ErrBlocked
	if !asBlocked(err, &blocked) {
		t.Fatalf("错误类型应为 ErrBlocked，实际 %T", err)
	}
	if len(blocked.Hits) != 1 || blocked.Hits[0].Word != "代开发票" {
		t.Fatalf("命中明细 = %+v", blocked.Hits)
	}
	if res.Visibility != "" {
		t.Fatalf("被拒绝时不应返回可见性，实际 %q", res.Visibility)
	}

	var n int64
	if err := db.Raw(`SELECT COUNT(*) FROM moderation_tasks`).Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("被拒绝的内容不应建任务，实际 %d 条", n)
	}
}

// TestGateReviewWordSetsShadowHidden review 级词 + 低信誉 → 影子隐藏并建任务。
func TestGateReviewWordSetsShadowHidden(t *testing.T) {
	svc, _, db := fixture(t, fixtureOpts{
		words: []moderation.Word{{Text: "微信", ActionLevel: moderation.ActionReview}},
	})
	ctx := context.Background()

	res, err := svc.Gate(ctx, moderation.GateInput{
		TargetType: moderation.TargetParaComment, TargetID: 1, AuthorID: 411,
		Content: "加微信详聊", SupportsShadow: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Visibility != moderation.VisibilityShadowHidden {
		t.Fatalf("低信誉应影子隐藏，实际 %q", res.Visibility)
	}
	if res.TaskID == 0 {
		t.Fatal("应创建审核任务")
	}
	var mode string
	if err := db.Raw(`SELECT visibility_mode FROM moderation_tasks WHERE id=?`, res.TaskID).Scan(&mode).Error; err != nil {
		t.Fatal(err)
	}
	if mode != moderation.VisibilityShadowHidden {
		t.Fatalf("任务可见性 = %q", mode)
	}
}

// TestGateCleanContentPassesWithoutTask 无命中直接放行、不建任务。
func TestGateCleanContentPassesWithoutTask(t *testing.T) {
	svc, _, db := fixture(t, fixtureOpts{
		words: []moderation.Word{{Text: "微信", ActionLevel: moderation.ActionReview}},
	})
	res, err := svc.Gate(context.Background(), moderation.GateInput{
		TargetType: moderation.TargetParaComment, TargetID: 1, AuthorID: 412,
		Content: "这是一条完全正常的技术讨论", SupportsShadow: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Visibility != moderation.VisibilityPublic || res.TaskID != 0 {
		t.Fatalf("正常内容应直接公开: %+v", res)
	}
	var n int64
	if err := db.Raw(`SELECT COUNT(*) FROM moderation_tasks`).Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("正常内容不应建任务，实际 %d 条", n)
	}
}

// TestSubmitChapterRevisionIdempotent 自动保存频繁触发，必须保持「一章节一任务」。
func TestSubmitChapterRevisionIdempotent(t *testing.T) {
	svc, novelSvc, db := fixture(t, fixtureOpts{verdict: contract.VerdictSafe})
	ctx := context.Background()
	bookID := seedBook(t, db, 450)
	ch, err := novelSvc.SaveChapter(ctx, bookID, 450, novel.ChapterInput{Title: "第 1 章", ContentText: "旧正文"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := novelSvc.PublishChapter(ctx, ch.ID, 450); err != nil {
		t.Fatal(err)
	}

	first, err := svc.SubmitChapterRevision(ctx, ch.ID, 450, "第 1 章", "新版正文一")
	if err != nil {
		t.Fatal(err)
	}
	if first == 0 {
		t.Fatal("应创建审核任务")
	}
	// 同一内容重复投递：复用同一条任务。
	again, err := svc.SubmitChapterRevision(ctx, ch.ID, 450, "第 1 章", "新版正文一")
	if err != nil {
		t.Fatal(err)
	}
	if again != first {
		t.Fatalf("同内容应复用任务，%d != %d", again, first)
	}
	var n int64
	if err := db.Raw(`SELECT COUNT(*) FROM moderation_tasks WHERE target_type=? AND target_id=?`,
		moderation.TargetNovelChapter, ch.ID).Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("任务数 = %d, want 1", n)
	}

	// 内容变化：仍是一条任务，但快照更新。
	updated, err := svc.SubmitChapterRevision(ctx, ch.ID, 450, "第 1 章", "新版正文二")
	if err != nil {
		t.Fatal(err)
	}
	if updated != first {
		t.Fatalf("应复用任务，%d != %d", updated, first)
	}
	var snapshot string
	if err := db.Raw(`SELECT content_snapshot FROM moderation_tasks WHERE id=?`, first).Scan(&snapshot).Error; err != nil {
		t.Fatal(err)
	}
	if snapshot != "新版正文二" {
		t.Fatalf("快照未更新: %q", snapshot)
	}

	// 空待审正文不建任务。
	empty, err := svc.SubmitChapterRevision(ctx, ch.ID, 450, "第 1 章", "   ")
	if err != nil {
		t.Fatal(err)
	}
	if empty != 0 {
		t.Fatalf("空正文不应建任务，实际 %d", empty)
	}
}

// TestShadowCommentBecomesPublicAfterL3 影子段评在 L3 safe 后转公开，
// 且 novel_paragraph_stats 计数同步更新。
func TestShadowCommentBecomesPublicAfterL3(t *testing.T) {
	svc, novelSvc, db := fixture(t, fixtureOpts{verdict: contract.VerdictSafe})
	ctx := context.Background()

	bookID := seedBook(t, db, 420)
	ch, err := novelSvc.SaveChapter(ctx, bookID, 420, novel.ChapterInput{
		Title: "第 1 章", ContentText: "第一段。\n第二段内容。",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := novelSvc.PublishChapter(ctx, ch.ID, 420); err != nil {
		t.Fatal(err)
	}
	full, err := novelSvc.GetChapter(ctx, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	paraHash := full.Paragraphs()[0].Hash

	if err := db.Exec(`INSERT INTO users (id, username, email, password_hash)
		VALUES (421, 'reader421', 'r421@x.test', 'x') ON CONFLICT DO NOTHING`).Error; err != nil {
		t.Fatal(err)
	}
	comment, err := novelSvc.PostParagraphComment(ctx, novel.CommentInput{
		BookID: bookID, ChapterID: ch.ID, ParaHash: paraHash, UserID: 421,
		Content: "疑似引流的评论", Visibility: novel.CommentShadowHidden,
	})
	if err != nil {
		t.Fatalf("发表段评: %v", err)
	}

	taskID := insertTask(t, db, moderation.TargetParaComment, comment.ID, 421, "疑似引流的评论")
	if _, err := svc.SubmitL3(ctx, taskID); err != nil {
		t.Fatal(err)
	}

	var visibility string
	if err := db.Raw(`SELECT visibility_mode FROM novel_paragraph_comments WHERE id=?`, comment.ID).
		Scan(&visibility).Error; err != nil {
		t.Fatal(err)
	}
	if visibility != "public" {
		t.Fatalf("L3 safe 后应转公开，实际 %q", visibility)
	}
	var count int
	if err := db.Raw(`SELECT comment_count FROM novel_paragraph_stats WHERE chapter_id=? AND para_hash=?`,
		ch.ID, paraHash).Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("段落计数应重算为 1，实际 %d", count)
	}
}

// TestReviewRejectBlocksComment 人工驳回把段评置 blocked（连作者本人也不可见）。
func TestReviewRejectBlocksComment(t *testing.T) {
	svc, _, db := fixture(t, fixtureOpts{})
	ctx := context.Background()
	seedChapterFixture(t, db, 9001, 9001)
	taskID := insertTask(t, db, moderation.TargetParaComment, 9001, 430, "内容")
	if err := db.Exec(`INSERT INTO novel_chapters (id, book_id, volume_id, chapter_no, title)
		VALUES (9001, 9001, 9001, 1, '第 1 章') ON CONFLICT DO NOTHING`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO novel_paragraph_comments (id, book_id, chapter_id, para_hash, user_id, content, visibility_mode)
		VALUES (9001, 9001, 9001, 'abcd1234', 430, '内容', 'shadow_hidden') ON CONFLICT DO NOTHING`).Error; err != nil {
		t.Fatal(err)
	}

	if err := svc.Review(ctx, moderation.ReviewDecision{
		TaskID: taskID, Action: "reject", Note: "广告引流", ReviewerID: 1,
	}); err != nil {
		t.Fatal(err)
	}
	var visibility string
	if err := db.Raw(`SELECT visibility_mode FROM novel_paragraph_comments WHERE id=9001`).Scan(&visibility).Error; err != nil {
		t.Fatal(err)
	}
	if visibility != "blocked" {
		t.Fatalf("驳回后应置 blocked，实际 %q", visibility)
	}
}

// TestReviewBanClearsRecentComments 封禁会删除该用户近 24h 段评，并写限制记录。
func TestReviewBanClearsRecentComments(t *testing.T) {
	svc, _, db := fixture(t, fixtureOpts{})
	ctx := context.Background()

	if err := db.Exec(`INSERT INTO users (id, username, email, password_hash)
		VALUES (440, 'spammer', 'spam@x.test', 'x') ON CONFLICT DO NOTHING`).Error; err != nil {
		t.Fatal(err)
	}
	seedChapterFixture(t, db, 9010, 9010)
	// 近 24h 两条、48h 前一条。
	if err := db.Exec(`INSERT INTO novel_paragraph_comments
		(id, book_id, chapter_id, para_hash, user_id, content, visibility_mode, created_at)
		VALUES (9010, 9010, 9010, 'aaaa0001', 440, '刷屏1', 'public', now()),
		       (9011, 9010, 9010, 'aaaa0002', 440, '刷屏2', 'public', now() - interval '2 hours'),
		       (9012, 9010, 9010, 'aaaa0003', 440, '旧贴', 'public', now() - interval '48 hours')
		ON CONFLICT DO NOTHING`).Error; err != nil {
		t.Fatal(err)
	}

	taskID := insertTask(t, db, moderation.TargetParaComment, 9010, 440, "刷屏")
	if err := svc.Review(ctx, moderation.ReviewDecision{
		TaskID: taskID, Action: "ban", Note: "批量刷屏", ReviewerID: 2,
	}); err != nil {
		t.Fatal(err)
	}

	var remaining int64
	if err := db.Raw(`SELECT COUNT(*) FROM novel_paragraph_comments
		WHERE user_id=440 AND created_at > now() - interval '24 hours'`).Scan(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("近 24h 发言应清空，剩余 %d 条", remaining)
	}
	// 48h 前的不删。
	var old int64
	if err := db.Raw(`SELECT COUNT(*) FROM novel_paragraph_comments WHERE id=9012`).Scan(&old).Error; err != nil {
		t.Fatal(err)
	}
	if old != 1 {
		t.Fatal("超过 24h 的发言不应删除")
	}
	// 写入封禁限制。
	var restrictions int64
	if err := db.Raw(`SELECT COUNT(*) FROM user_restrictions WHERE user_id=440 AND type='ban'`).
		Scan(&restrictions).Error; err != nil {
		t.Fatal(err)
	}
	if restrictions != 1 {
		t.Fatalf("应写入 1 条 ban 限制，实际 %d", restrictions)
	}
}

// TestPrecheckWritesNothing 预检是只读操作（编辑器自动保存会高频调用）。
func TestPrecheckWritesNothing(t *testing.T) {
	svc, _, db := fixture(t, fixtureOpts{
		words: []moderation.Word{
			{Text: "代开发票", ActionLevel: moderation.ActionBlock},
			{Text: "微信", ActionLevel: moderation.ActionReview},
		},
	})
	for i := 0; i < 5; i++ {
		res := svc.Precheck("代开发票 加微信")
		if !res.IsBlocked() {
			t.Fatal("应命中 block")
		}
	}
	var tasks, words int64
	if err := db.Raw(`SELECT COUNT(*) FROM moderation_tasks`).Scan(&tasks).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Raw(`SELECT COUNT(*) FROM moderation_words`).Scan(&words).Error; err != nil {
		t.Fatal(err)
	}
	if tasks != 0 || words != 0 {
		t.Fatalf("预检不应写库: tasks=%d words=%d", tasks, words)
	}
}

// ---- 辅助 ----

// seedChapterFixture 建作品 + 卷 + 章节（段评与章节都有外键）。
func seedChapterFixture(t *testing.T, db *gorm.DB, bookID, chapterID int64) {
	t.Helper()
	if err := db.Exec(`INSERT INTO users (id, username, email, password_hash)
		VALUES (?, ?, ?, 'x') ON CONFLICT DO NOTHING`,
		bookID, "u"+itoa(bookID), "u"+itoa(bookID)+"@x.test").Error; err != nil {
		t.Fatal(err)
	}
	var catID int64
	if err := db.Raw(`SELECT id FROM content_categories WHERE content_type='novel' LIMIT 1`).Scan(&catID).Error; err != nil {
		t.Fatal(err)
	}
	if catID == 0 {
		if err := db.Raw(`INSERT INTO content_categories
			(content_type, channel, name, slug, path) VALUES ('novel','male','测试','cat','/')
			RETURNING id`).Scan(&catID).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec(`INSERT INTO novel_books (id, author_id, category_id, channel, title)
		VALUES (?, ?, ?, 'male', ?) ON CONFLICT DO NOTHING`,
		bookID, bookID, catID, "书"+itoa(bookID)).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO novel_volumes (id, book_id, title) VALUES (?, ?, '正文')
		ON CONFLICT DO NOTHING`, chapterID, bookID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO novel_chapters (id, book_id, volume_id, chapter_no, title)
		VALUES (?, ?, ?, 1, '第 1 章') ON CONFLICT DO NOTHING`, chapterID, bookID, chapterID).Error; err != nil {
		t.Fatal(err)
	}
}

func insertTask(t *testing.T, db *gorm.DB, targetType string, targetID, authorID int64, content string) int64 {
	t.Helper()
	return insertTaskWithHits(t, db, targetType, targetID, authorID, content, nil)
}

func insertTaskWithHits(t *testing.T, db *gorm.DB, targetType string, targetID, authorID int64,
	content string, hits []string) int64 {
	t.Helper()
	if hits == nil {
		hits = []string{}
	}
	raw, err := json.Marshal(hits)
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := db.Raw(`
		INSERT INTO moderation_tasks
			(target_type, target_id, author_id, content_snapshot, l1_hit_words, status, visibility_mode, created_at)
		VALUES (?, ?, ?, ?, ?::jsonb, 'pending', 'shadow_hidden', now())
		RETURNING id`, targetType, targetID, authorID, content, string(raw)).Scan(&id).Error; err != nil {
		t.Fatalf("建审核任务失败: %v", err)
	}
	return id
}

func assertChapterState(t *testing.T, db *gorm.DB, chapterID int64, wantAudit, wantContent string) {
	t.Helper()
	var row struct {
		Content string `gorm:"column:content_text"`
		Audit   string `gorm:"column:audit_status"`
	}
	if err := db.Raw(`SELECT content_text, audit_status FROM novel_chapters WHERE id=?`, chapterID).
		Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Audit != wantAudit {
		t.Fatalf("audit_status = %q, want %q", row.Audit, wantAudit)
	}
	if row.Content != wantContent {
		t.Fatalf("content_text 被意外改写:\n got=%q\nwant=%q", row.Content, wantContent)
	}
}

func asBlocked(err error, target **moderation.ErrBlocked) bool {
	for err != nil {
		if e, ok := err.(*moderation.ErrBlocked); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
