package moderation

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

// 三级风控审核漏斗的编排层。
//
//	L1  AC 自动机（内存，<1ms）           → block 直接拒绝 / review 入队
//	L2  Gopher-Lua 动态规则（500ms 超时） → review 入队
//	L3  Asynq 异步 AI 语义审核            → safe 放行 / suspicious|violation 转人工
//
// 与既有的 Service（举报/用户限制）是两个独立类型：举报是人工流程，
// 这里是自动审核漏斗，混在一起会让两边的状态机互相污染。

// 审核目标类型，与 moderation_tasks.target_type 一致。
const (
	TargetNovelChapter = "novel_chapter"
	TargetParaComment  = "para_comment"
	TargetNovelReview  = "novel_review"
	TargetForumTopic   = "forum_topic"
	TargetForumReply   = "forum_reply"
)

// 任务状态，与 moderation_tasks.status 一致。
const (
	TaskPending  = "pending"
	TaskApproved = "approved"
	TaskRejected = "rejected"
)

// 可见性模式，与 novel_paragraph_comments.visibility_mode 一致。
const (
	VisibilityPublic       = "public"
	VisibilityShadowHidden = "shadow_hidden"
	VisibilityBlocked      = "blocked"
)

// ModerationWord 对应 moderation_words 一行。
type ModerationWord struct {
	ID          int64     `gorm:"column:id;primaryKey" json:"id"`
	Word        string    `gorm:"column:word" json:"word"`
	Category    string    `gorm:"column:category" json:"category"`
	ActionLevel string    `gorm:"column:action_level" json:"action_level"`
	IsEnabled   bool      `gorm:"column:is_enabled" json:"is_enabled"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (ModerationWord) TableName() string { return "moderation_words" }

// ModerationTask 对应 moderation_tasks 一行。
type ModerationTask struct {
	ID              int64      `gorm:"column:id;primaryKey" json:"id"`
	TargetType      string     `gorm:"column:target_type" json:"target_type"`
	TargetID        int64      `gorm:"column:target_id" json:"target_id"`
	AuthorID        int64      `gorm:"column:author_id" json:"author_id"`
	TitleSnapshot   string     `gorm:"column:title_snapshot" json:"title_snapshot"`
	ContentSnapshot string     `gorm:"column:content_snapshot" json:"content_snapshot"`
	DiffSnapshot    string     `gorm:"column:diff_snapshot" json:"diff_snapshot"`
	L1HitWords      []byte     `gorm:"column:l1_hit_words;type:jsonb" json:"l1_hit_words"`
	AIRiskLevel     string     `gorm:"column:ai_risk_level" json:"ai_risk_level"`
	AIReason        string     `gorm:"column:ai_reason" json:"ai_reason"`
	RiskySnippets   []byte     `gorm:"column:risky_snippets;type:jsonb" json:"risky_snippets"`
	VisibilityMode  string     `gorm:"column:visibility_mode" json:"visibility_mode"`
	Status          string     `gorm:"column:status" json:"status"`
	ReviewerID      int64      `gorm:"column:reviewer_id" json:"reviewer_id"`
	ReviewedAt      *time.Time `gorm:"column:reviewed_at" json:"reviewed_at"`
	CreatedAt       time.Time  `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (ModerationTask) TableName() string { return "moderation_tasks" }

// HitWordList 解析 l1_hit_words（前端直接消费）。
func (t ModerationTask) HitWordList() []string {
	var out []string
	if len(t.L1HitWords) > 0 {
		_ = json.Unmarshal(t.L1HitWords, &out)
	}
	return out
}

// RiskySnippetList 解析 risky_snippets。
func (t ModerationTask) RiskySnippetList() []string {
	var out []string
	if len(t.RiskySnippets) > 0 {
		_ = json.Unmarshal(t.RiskySnippets, &out)
	}
	return out
}

// TaskEnqueuer 把 AI 审核任务投递到 Asynq。nil 表示没有队列
// （未配置 Redis 或未装配 worker），此时任务停在人工队列。
type TaskEnqueuer interface {
	EnqueueAIReview(ctx context.Context, taskID int64) error
}

// AuditOptions 是审核服务的依赖。
type AuditOptions struct {
	DB *gorm.DB
	AC *AutomatonStore
	// Driver is retained for source compatibility with archived integration
	// fixtures. Production assembly deliberately leaves it nil.
	Driver     contract.ModerationDriver
	Reputation *Reputation
	Promoter   contract.ChapterPromoter
	Enqueuer   TaskEnqueuer
	Log        *slog.Logger
}

// AuditService 是三级漏斗的编排器。
type AuditService struct {
	db           *gorm.DB
	ac           *AutomatonStore
	legacyDriver contract.ModerationDriver
	reputation   *Reputation
	promoter     contract.ChapterPromoter
	enqueuer     TaskEnqueuer
	log          *slog.Logger
}

// NewAuditService 构造审核服务。所有可选依赖都可以为 nil：
// 缺 L1 时全部内容走人工，缺 L3 驱动时 review 命中停在人工队列。
func NewAuditService(o AuditOptions) *AuditService {
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	return &AuditService{
		db:           o.DB,
		ac:           o.AC,
		legacyDriver: o.Driver,
		reputation:   o.Reputation, promoter: o.Promoter,
		enqueuer: o.Enqueuer, log: log,
	}
}

// ErrBlocked 表示命中 block 级词汇，调用方应返回 403 并把命中词回给作者。
type ErrBlocked struct {
	Hits []ScanHit
}

func (e *ErrBlocked) Error() string {
	if len(e.Hits) == 0 {
		return "内容命中违禁词"
	}
	return "内容含违禁词：" + e.Hits[0].Word
}

// Precheck 是编辑器实时预检：只跑 L1，**不写库、不入队**。
//
// 自动保存每 30 秒触发一次，任何落库都会变成写风暴，
// 因此这里刻意只读内存自动机。
func (s *AuditService) Precheck(text string) ScanResult {
	if s == nil || s.ac == nil {
		return ScanResult{}
	}
	return s.ac.Scan(text)
}

// GateResult 是提交入口的放行结果。
type GateResult struct {
	// Visibility 是应当落库的可见性（public / shadow_hidden / blocked）。
	Visibility string
	// TaskID > 0 表示已入队待审。
	TaskID int64
	// Hits 是 L1/L2 命中明细（供前端提示）。
	Hits []ScanHit
}

// GateInput 是提交入口的入参。
type GateInput struct {
	TargetType string
	TargetID   int64
	AuthorID   int64
	Title      string
	Content    string
	// SupportsShadow 表示目标表有 visibility_mode 列（仅段评支持）。
	SupportsShadow bool
	// DeferEnqueue 为 true 时 Gate 只建任务不投递，调用方在拿到真实行 id 后
	// 用 BindTarget 回填并投递。
	//
	// 这是必需的：段评/书评在 Gate 阶段行还不存在（要等写入才能拿到 id），
	// 而审核通过时是按 target_id 定位那一行改状态的。若提前投递，异步 worker
	// 可能在回填前就处理任务，把 target_id 当成章节/作品 id 去更新错误的行。
	DeferEnqueue bool
}

// Gate 执行 L1 + L2 并决定放行策略。
//
//   - L1 block → 返回 ErrBlocked（调用方 403，不入库不入队）；
//   - L1 review / L2 review/block → 建 moderation_tasks 任务，
//     可见性按信誉决定（可信用户 public、其余 shadow_hidden），并投递 L3；
//   - 否则立即通过。
//
// 本地审核只使用内存 AC 自动机；复杂外部语义审核不进入生产链路。
func (s *AuditService) Gate(ctx context.Context, in GateInput) (GateResult, error) {
	if s == nil {
		return GateResult{Visibility: VisibilityPublic}, nil
	}
	verdict := ScanResult{}
	if s.ac != nil {
		verdict = s.ac.Scan(in.Content)
	}
	if verdict.IsBlocked() {
		return GateResult{}, &ErrBlocked{Hits: verdict.Blocked}
	}

	needsHuman := len(verdict.Review) > 0 || len(verdict.Masked) > 0
	if !needsHuman {
		return GateResult{Visibility: VisibilityPublic, Hits: verdict.Blocked}, nil
	}

	trusted := s.reputation != nil && s.reputation.IsTrusted(ctx, in.AuthorID)
	// 可信用户「先发后审」：可见性保持 public，任务仍入队供 L3 抽样；
	// 其余用户一律 shadow_hidden（仅作者自己可见），等 L3/人工放行。
	//
	// SupportsShadow=false 的目标（章节/论坛）没有 visibility_mode 列，
	// 调用方看到 shadow_hidden 就应当「先审后发」——不落任何对外可见状态。
	visibility := VisibilityPublic
	if !trusted {
		visibility = VisibilityShadowHidden
		s.log.Debug("低信誉内容进入影子隐藏",
			"target_type", in.TargetType, "target_id", in.TargetID,
			"supports_shadow", in.SupportsShadow)
	}

	task := &ModerationTask{
		TargetType: in.TargetType, TargetID: in.TargetID, AuthorID: in.AuthorID,
		TitleSnapshot: in.Title, ContentSnapshot: in.Content,
		L1HitWords:    []byte(marshalStrings(verdict.HitWords())),
		RiskySnippets: []byte("[]"), // 列是 NOT NULL，空集合也要显式写入
		AIRiskLevel:   "unknown", VisibilityMode: visibility,
		Status: TaskPending, CreatedAt: time.Now().UTC(),
	}
	if err := s.db.WithContext(ctx).Create(task).Error; err != nil {
		return GateResult{}, err
	}
	if !in.DeferEnqueue {
		s.enqueueTask(ctx, task.ID)
	}
	return GateResult{Visibility: visibility, TaskID: task.ID, Hits: append(verdict.Review, verdict.Masked...)}, nil
}

// BindTarget 把待审任务的 target_id 回填为真实行 id，然后投递 L3。
//
// 与 GateInput.DeferEnqueue 配对使用：调用方先 Gate 拿到 TaskID 与可见性，
// 写入业务行后再调用本方法。taskID <= 0 或任务已被处理时是 no-op。
func (s *AuditService) BindTarget(ctx context.Context, taskID, targetID int64) error {
	if s == nil || s.db == nil || taskID <= 0 || targetID <= 0 {
		return nil
	}
	res := s.db.WithContext(ctx).Exec(`
		UPDATE moderation_tasks SET target_id = ?
		WHERE id = ? AND status = ?`, targetID, taskID, TaskPending)
	if res.Error != nil {
		return res.Error
	}
	// 任务已被 L3/人工处理：不再改 target_id，也不再重复投递。
	if res.RowsAffected == 0 {
		return nil
	}
	s.enqueueTask(ctx, taskID)
	return nil
}

// enqueueTask 投递 AI 审核。投递失败只记日志：任务已在库里，人工作业会看到。
func (s *AuditService) enqueueTask(ctx context.Context, taskID int64) {
	if s == nil || s.enqueuer == nil || taskID <= 0 {
		return
	}
	if err := s.enqueuer.EnqueueAIReview(ctx, taskID); err != nil {
		s.log.Warn("投递 AI 审核任务失败", "task_id", taskID, "err", err)
	}
}

// SubmitL3 执行 L3 语义审核并落实结论。
//
// 这是 Asynq 任务 `moderation:ai_review` 的处理器；也可在单测里直接调用。
// 返回处理后的任务状态。
func (s *AuditService) SubmitL3(ctx context.Context, taskID int64) (string, error) {
	if s == nil || s.db == nil {
		return "", nil
	}
	var task ModerationTask
	if err := s.db.WithContext(ctx).Take(&task, taskID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		return "", err
	}
	if task.Status != TaskPending {
		return task.Status, nil // 幂等：已被人审处理过
	}

	if s.legacyDriver != nil {
		res, err := s.legacyDriver.Check(ctx, contract.ModerationInput{
			TargetType: task.TargetType, TargetID: task.TargetID, AuthorID: task.AuthorID,
			Title: task.TitleSnapshot, Content: task.ContentSnapshot,
			HitWords: task.HitWordList(),
		})
		if err != nil {
			// 驱动失败不能冒泡：调用方是后台任务，冒泡只会让任务反复重试。
			// 但必须留下原因，否则人工队列里看不出「为什么这条没有 AI 结论」。
			return s.markManual(ctx, task.ID, task.AIRiskLevel,
				"AI 审核失败："+err.Error(), []byte(marshalStrings(nil)))
		}
		if string(res.Verdict) == string(contract.VerdictSafe) {
			return s.approveTask(ctx, &task, res.RiskLevel, res.Reason, []byte(marshalStrings(res.Snippets)))
		}
		// suspicious / violation 保持待审，但结论必须回写。
		// 只改状态不记结论，等于把 AI 的判断丢掉，人工审核得从零再判一遍。
		risk := res.RiskLevel
		if risk == "" {
			risk = string(res.Verdict)
		}
		return s.markManual(ctx, task.ID, risk, res.Reason, []byte(marshalStrings(res.Snippets)))
	}
	// 兼容历史任务名：生产装配不提供外部驱动，任务保持人工队列状态。
	s.log.Debug("外部语义审核已关闭，任务留在人工队列", "task_id", taskID)
	return task.Status, nil
}

// approveTask 在单事务内落实 safe 结论。
//
// 按目标类型分流：
//   - novel_chapter：通过注入的 ChapterPromoter 原子转正待审修订；
//   - para_comment：影子评论转公开并重算段落计数；
//   - 其他目标：仅把任务标记为 approved（调用方按自己的可见性字段处理）。
//
// Promoter 未注入时**绝不放行**：装配漏配导致的「未审内容上线」
// 比多一条人工任务严重得多。
func (s *AuditService) approveTask(ctx context.Context, task *ModerationTask, risk, reason string, snippets []byte) (string, error) {
	switch task.TargetType {
	case TargetNovelChapter:
		if s.promoter == nil {
			s.log.Warn("未装配章节转正器，safe 结论转人工", "task_id", task.ID)
			return s.markManual(ctx, task.ID, risk, reason, snippets)
		}
	case TargetParaComment, TargetNovelReview, TargetForumTopic, TargetForumReply:
		// 这些目标只需要改可见性/状态，下面统一在事务内处理。
	default:
		return s.markManual(ctx, task.ID, risk, reason, snippets)
	}

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		switch task.TargetType {
		case TargetNovelChapter:
			if err := s.promoter.PromotePendingInTx(ctx, tx, task.TargetID); err != nil {
				return err
			}
		case TargetParaComment:
			if err := publishParaCommentTx(tx, task.TargetID); err != nil {
				return err
			}
		case TargetNovelReview:
			if err := approveNovelReviewTx(tx, task.TargetID); err != nil {
				return err
			}
		case TargetForumTopic:
			if err := tx.Exec(`UPDATE forum_topics SET status = 'published' WHERE id = ? AND status = 'pending'`, task.TargetID).Error; err != nil {
				return err
			}
		case TargetForumReply:
			if err := tx.Exec(`UPDATE forum_replies SET status = 'published' WHERE id = ? AND status = 'pending'`, task.TargetID).Error; err != nil {
				return err
			}
		}
		return tx.Exec(`
			UPDATE moderation_tasks
			SET status = ?, ai_risk_level = ?, ai_reason = ?, risky_snippets = ?::jsonb,
			    reviewed_at = now()
			WHERE id = ? AND status = ?`,
			TaskApproved, risk, reason, snippets, task.ID, TaskPending).Error
	})
	if err != nil {
		return TaskPending, err
	}
	return TaskApproved, nil
}

// markManual 把 safe 结论写进任务但仍留 pending（依赖缺失时的保守路径）。
func (s *AuditService) markManual(ctx context.Context, taskID int64, risk, reason string, snippets []byte) (string, error) {
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE moderation_tasks
		SET ai_risk_level = ?, ai_reason = ?, risky_snippets = ?::jsonb
		WHERE id = ? AND status = ?`,
		risk, reason, snippets, taskID, TaskPending).Error; err != nil {
		return TaskPending, err
	}
	return TaskPending, nil
}

// publishParaCommentTx 把影子段评转为公开并重算段落计数。
//
// 计数重算的 SQL 与 novel.recalcParaStatTx 语义一致（只统计 public），
// 但这里不能 import novel 模块，因此内联同一份逻辑：
// 这是 schema 级的共享约定，两侧改动必须同步（有集成测试覆盖）。
func publishParaCommentTx(tx *gorm.DB, commentID int64) error {
	var row struct {
		ChapterID int64  `gorm:"column:chapter_id"`
		ParaHash  string `gorm:"column:para_hash"`
	}
	if err := tx.Raw(
		`SELECT chapter_id, para_hash FROM novel_paragraph_comments WHERE id = ?`, commentID).
		Scan(&row).Error; err != nil {
		return err
	}
	if row.ChapterID == 0 {
		return nil
	}
	if err := tx.Exec(
		`UPDATE novel_paragraph_comments SET visibility_mode = ? WHERE id = ? AND visibility_mode IN (?, ?)`,
		VisibilityPublic, commentID, VisibilityShadowHidden, VisibilityBlocked).Error; err != nil {
		return err
	}
	if row.ParaHash == "" {
		return nil
	}
	var n int
	if err := tx.Raw(`SELECT COUNT(*) FROM novel_paragraph_comments
		WHERE chapter_id = ? AND para_hash = ? AND visibility_mode = ?`,
		row.ChapterID, row.ParaHash, VisibilityPublic).Scan(&n).Error; err != nil {
		return err
	}
	if n == 0 {
		return tx.Exec(`DELETE FROM novel_paragraph_stats WHERE chapter_id = ? AND para_hash = ?`,
			row.ChapterID, row.ParaHash).Error
	}
	return tx.Exec(`
		INSERT INTO novel_paragraph_stats (chapter_id, para_hash, comment_count)
		VALUES (?, ?, ?)
		ON CONFLICT (chapter_id, para_hash) DO UPDATE SET comment_count = EXCLUDED.comment_count`,
		row.ChapterID, row.ParaHash, n).Error
}

// approveNovelReviewTx 把书评置为 approved 并重算该书贝叶斯评分。
//
// 只改状态是不够的：评分是物化在 novel_books.bayesian_rating 上的，
// 不重算会让「刚被放行的书评」永远不计入分数。
func approveNovelReviewTx(tx *gorm.DB, reviewID int64) error {
	bookID, changed, err := setReviewStatusTx(tx, reviewID, "approved")
	if err != nil || !changed {
		return err
	}
	return recalcNovelBookRatingTx(tx, bookID)
}

// rejectNovelReviewTx 驳回书评：置 rejected、重算评分，并把它从「全订权重」
// 的统计里剔除（recalc 的 WHERE 已经带 status='approved'）。
func rejectNovelReviewTx(tx *gorm.DB, reviewID int64) error {
	bookID, changed, err := setReviewStatusTx(tx, reviewID, "rejected")
	if err != nil || !changed {
		return err
	}
	return recalcNovelBookRatingTx(tx, bookID)
}

// setReviewStatusTx 更新书评状态并返回所属作品；changed=false 表示状态本来
// 就是目标值（幂等重放），调用方无需重算评分。
func setReviewStatusTx(tx *gorm.DB, reviewID int64, status string) (int64, bool, error) {
	var row struct {
		BookID int64  `gorm:"column:book_id"`
		Status string `gorm:"column:status"`
	}
	if err := tx.Raw(`SELECT book_id, status FROM novel_reviews WHERE id = ?`, reviewID).
		Scan(&row).Error; err != nil {
		return 0, false, err
	}
	if row.BookID == 0 || row.Status == status {
		return row.BookID, false, nil
	}
	if err := tx.Exec(`UPDATE novel_reviews SET status = ? WHERE id = ?`, status, reviewID).Error; err != nil {
		return 0, false, err
	}
	return row.BookID, true, nil
}

// recalcNovelBookRatingTx 是 novel 模块 recalculateBookRatingTx 的核心包副本。
//
// 为什么不能直接调用模块方法：moderation 是核心包，不得 import
// internal/module/*（铁律 5）。两份实现的口径由各自的纯函数测试对齐
// （C=10、m=4.0、全订权重 3.00、10 分制百分之一分）。
func recalcNovelBookRatingTx(tx *gorm.DB, bookID int64) error {
	var agg struct {
		SumW  int64 `gorm:"column:sum_w"`
		SumWR int64 `gorm:"column:sum_wr"`
		Count int64 `gorm:"column:cnt"`
	}
	if err := tx.Raw(`
		SELECT COALESCE(SUM(ROUND(weight_score * 100)::bigint), 0) AS sum_w,
		       COALESCE(SUM(ROUND(weight_score * 100)::bigint * rating), 0) AS sum_wr,
		       COUNT(*) AS cnt
		FROM novel_reviews WHERE book_id = ? AND status = 'approved'`, bookID).
		Scan(&agg).Error; err != nil {
		return err
	}
	rating := bayesianHundredths(agg.SumW, agg.SumWR)
	return tx.Exec(`
		UPDATE novel_books SET bayesian_rating = ?::numeric, rating_count = ? WHERE id = ?`,
		formatHundredths(rating), agg.Count, bookID).Error
}

// bayesianHundredths 计算 10 分制贝叶斯评分（百分之一分）。
//
// 与 novel.BayesianRating 完全同口径（C=10、m=4.0、评分上限 10.00），
// 由 review_rating_test.go 的对照测试锁定。
func bayesianHundredths(sumW, sumWR int64) int64 {
	if sumW < 0 {
		sumW = 0
	}
	if sumWR < 0 {
		sumWR = 0
	}
	const (
		priorCountW = 10 * 100
		priorMean   = 4
		maxHundred  = 1000
	)
	den := int64(priorCountW) + sumW
	num := int64(priorCountW*priorMean) + sumWR
	out := (200*num + den/2) / den
	if out < 0 {
		return 0
	}
	if out > maxHundred {
		return maxHundred
	}
	return out
}

// formatHundredths 把百分之一分格式化成 NUMERIC(4,2) 的字符串（850 → "8.50"）。
//
// 复用包内已有的 itoa（ac_automaton.go），不重复声明。
func formatHundredths(v int64) string {
	whole := int(v / 100)
	frac := int(v % 100)
	if frac < 10 {
		return itoa(whole) + ".0" + itoa(frac)
	}
	return itoa(whole) + "." + itoa(frac)
}

// ReviewDecision 是人工复审的动作。
type ReviewDecision struct {
	TaskID     int64
	Action     string // approve | reject | ban
	Note       string
	ReviewerID int64
}

// Review 是人工复审入口（后台审核台调用）。
func (s *AuditService) Review(ctx context.Context, d ReviewDecision) error {
	if s == nil || s.db == nil {
		return errors.New("审核服务不可用")
	}
	var task ModerationTask
	if err := s.db.WithContext(ctx).Take(&task, d.TaskID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errNotFound("审核任务不存在")
		}
		return err
	}
	switch d.Action {
	case "approve":
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if task.Status == TaskApproved {
				return nil
			}
			if err := applyApprovalTx(tx, &task); err != nil {
				return err
			}
			return tx.Exec(`
				UPDATE moderation_tasks
				SET status = ?, reviewer_id = ?, reviewed_at = now(), ai_reason = COALESCE(NULLIF(?, ''), ai_reason)
				WHERE id = ?`, TaskApproved, d.ReviewerID, d.Note, task.ID).Error
		})
	case "reject":
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := applyRejectionTx(tx, &task); err != nil {
				return err
			}
			return tx.Exec(`
				UPDATE moderation_tasks
				SET status = ?, reviewer_id = ?, reviewed_at = now(), ai_reason = COALESCE(NULLIF(?, ''), ai_reason)
				WHERE id = ?`, TaskRejected, d.ReviewerID, d.Note, task.ID).Error
		})
	case "ban":
		if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := applyRejectionTx(tx, &task); err != nil {
				return err
			}
			// 清空近 24h 发言：只删段评与论坛回复，绝不碰任何付费凭证表。
			if err := tx.Exec(`
				DELETE FROM novel_paragraph_comments
				WHERE user_id = ? AND created_at > now() - interval '24 hours'`,
				task.AuthorID).Error; err != nil {
				return err
			}
			if err := tx.Exec(`
				DELETE FROM forum_replies
				WHERE user_id = ? AND created_at > now() - interval '24 hours'`,
				task.AuthorID).Error; err != nil {
				// 表结构差异（旧库）不该阻断封禁：只记日志。
				s.log.Warn("清理近 24h 论坛回复失败", "user_id", task.AuthorID, "err", err)
			}
			return tx.Exec(`
				UPDATE moderation_tasks
				SET status = ?, reviewer_id = ?, reviewed_at = now(), ai_reason = COALESCE(NULLIF(?, ''), ai_reason)
				WHERE id = ?`, TaskRejected, d.ReviewerID, d.Note, task.ID).Error
		}); err != nil {
			return err
		}
		// 限制写入不在事务内：Restrict 有自己的校验与时间计算。
		reason := d.Note
		if reason == "" {
			reason = "审核台封禁"
		}
		_, err := NewService(s.db).Restrict(ctx, RestrictInput{
			UserID: task.AuthorID, Type: RestrictBan, Reason: reason,
			Scope: ScopeGlobal, CreatedBy: d.ReviewerID,
		})
		return err
	default:
		return errInvalid("无效的复审动作")
	}
}

// applyApprovalTx 人工通过时按目标类型放行。
func applyApprovalTx(tx *gorm.DB, task *ModerationTask) error {
	switch task.TargetType {
	case TargetParaComment:
		return publishParaCommentTx(tx, task.TargetID)
	case TargetNovelReview:
		return approveNovelReviewTx(tx, task.TargetID)
	case TargetForumTopic:
		return tx.Exec(`UPDATE forum_topics SET status = 'published' WHERE id = ? AND status = 'pending'`, task.TargetID).Error
	case TargetForumReply:
		return tx.Exec(`UPDATE forum_replies SET status = 'published' WHERE id = ? AND status = 'pending'`, task.TargetID).Error
	}
	// 章节：人工通过等同 ApprovePendingChapter，由后台 handler 走 novel 服务；
	// 审核台只更新任务状态，避免核心包越权改章节正文。
	return nil
}

// applyRejectionTx 驳回：段评置 blocked（作者本人也不可见），
// 论坛内容退回草稿态，章节保留在线版本（待审副本不动，作者可再改）。
func applyRejectionTx(tx *gorm.DB, task *ModerationTask) error {
	switch task.TargetType {
	case TargetParaComment:
		return tx.Exec(
			`UPDATE novel_paragraph_comments SET visibility_mode = ? WHERE id = ?`,
			VisibilityBlocked, task.TargetID).Error
	case TargetNovelReview:
		return rejectNovelReviewTx(tx, task.TargetID)
	case TargetForumTopic:
		return tx.Exec(`UPDATE forum_topics SET status = 'hidden' WHERE id = ?`, task.TargetID).Error
	case TargetForumReply:
		return tx.Exec(`UPDATE forum_replies SET status = 'hidden' WHERE id = ?`, task.TargetID).Error
	}
	return nil
}

// ---- 错误构造（避免 handler 层 import httpapi 包） ----

type auditError struct {
	kind   string
	msg    string
	status int
}

func (e *auditError) Error() string { return e.msg }

// HTTPStatus 返回建议的 HTTP 状态码。
func (e *auditError) HTTPStatus() int { return e.status }

func errNotFound(msg string) error { return &auditError{kind: "not_found", msg: msg, status: 404} }
func errInvalid(msg string) error  { return &auditError{kind: "invalid", msg: msg, status: 400} }

// IsAuditError 判断错误是否来自审核服务（handler 据此映射状态码）。
func IsAuditError(err error) (*auditError, bool) {
	var target *auditError
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}

// marshalStrings 把字符串切片序列化为 JSONB 文本；空切片写成 []。
func marshalStrings(in []string) string {
	if len(in) == 0 {
		return "[]"
	}
	b, err := json.Marshal(in)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// SubmitChapterRevision 把「已发布章节的修文副本」送入 L3 语义审核。
//
// AB 双版本修文本身不需要 L1/L2 放行判定（线上仍是旧版，读者看不到新内容），
// 但必须进入审核队列后才能转正。创作者每次保存都会触发本方法：
//   - 同一章节只保留一条 pending 任务（重复保存更新快照，不新增行）；
//   - 快照内容与上次相同时不重复投递。
//
// 返回任务 ID（0 表示无待审内容或落库失败）。
func (s *AuditService) SubmitChapterRevision(ctx context.Context, chapterID, authorID int64, title, pendingText string) (int64, error) {
	if s == nil || s.db == nil || chapterID <= 0 {
		return 0, nil
	}
	if strings.TrimSpace(pendingText) == "" {
		return 0, nil
	}

	var existing struct {
		ID      int64  `gorm:"column:id"`
		Content string `gorm:"column:content_snapshot"`
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT id, content_snapshot FROM moderation_tasks
		WHERE target_type = ? AND target_id = ? AND status = ?
		ORDER BY id DESC LIMIT 1`, TargetNovelChapter, chapterID, TaskPending).Scan(&existing).Error
	if err != nil {
		return 0, err
	}

	if existing.ID > 0 {
		if existing.Content == pendingText {
			return existing.ID, nil // 内容未变：不重复投递
		}
		if err := s.db.WithContext(ctx).Exec(`
			UPDATE moderation_tasks
			SET title_snapshot = ?, content_snapshot = ?, ai_risk_level = 'unknown',
			    ai_reason = '', risky_snippets = '[]'::jsonb
			WHERE id = ?`,
			title, pendingText, existing.ID).Error; err != nil {
			return 0, err
		}
		if s.enqueuer != nil {
			if err := s.enqueuer.EnqueueAIReview(ctx, existing.ID); err != nil {
				s.log.Warn("投递章节修文审核失败", "task_id", existing.ID, "err", err)
			}
		}
		return existing.ID, nil
	}

	task := &ModerationTask{
		TargetType: TargetNovelChapter, TargetID: chapterID, AuthorID: authorID,
		TitleSnapshot: title, ContentSnapshot: pendingText,
		L1HitWords: []byte("[]"), RiskySnippets: []byte("[]"),
		AIRiskLevel: "unknown", VisibilityMode: VisibilityPublic,
		Status: TaskPending, CreatedAt: time.Now().UTC(),
	}
	if err := s.db.WithContext(ctx).Create(task).Error; err != nil {
		return 0, err
	}
	if s.enqueuer != nil {
		if err := s.enqueuer.EnqueueAIReview(ctx, task.ID); err != nil {
			s.log.Warn("投递章节修文审核失败", "task_id", task.ID, "err", err)
		}
	}
	return task.ID, nil
}
