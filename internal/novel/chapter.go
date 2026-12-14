package novel

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// DefaultChapterTitle 是无标题章节的默认名。
//
// 自动建章（码字台在正文超过 30 字时触发）常常发生在作者还没写标题的时候：
// 标题留空会让目录出现一行点不中的空白，所以默认给一个「第 N 章」，作者随后
// 改名即可。
func DefaultChapterTitle(chapterNo int) string {
	if chapterNo <= 0 {
		return "未命名章节"
	}
	return "第 " + strconv.Itoa(chapterNo) + " 章"
}

// ChapterInput 是章节创建/修改入参。
//
// ContentText 是原始正文（作者输入的纯文本）；段落切分与字数统计由服务端
// 统一完成，客户端传来的 word_count 一律不采信。
type ChapterInput struct {
	Title            string `json:"title"`
	ContentText      string `json:"content_text"`
	AuthorNote       string `json:"author_note"`
	VolumeID         int64  `json:"volume_id"`
	AccessType       string `json:"access_type"`
	PriceCoins       int64  `json:"price_coins"`
	IsAccessOverride bool   `json:"is_access_override"`
	// CreateKey 是建章幂等键：带上它以后，同一个键重复提交只会得到同一章。
	// 更新接口忽略该字段。
	CreateKey string `json:"-"`
}

// normalizeChapterAccess 收敛章节访问类型与价格。
//
// 空值默认 free；非法值拒绝而不是静默降级——定价写错会让整章变成免费或
// 天价，宁可让作者收到校验错误。价格是书币最小单位，负数没有业务含义。
func normalizeChapterAccess(access string, price int64) (string, int64, error) {
	access = strings.TrimSpace(access)
	if access == "" {
		access = "free"
	}
	if !ValidChapterAccess(access) {
		return "", 0, httpx.BadRequest("invalid_access_type", "章节访问类型无效")
	}
	if price < 0 {
		price = 0
	}
	return access, price, nil
}

// chapterBookOwned 校验作品归属。lock=true 时对作品行加行锁，
// 让同一本书的章节号分配串行化。
//
// 归属不匹配刻意返回 404 而不是 403：403 会泄漏「这个 id 确实存在」。
func chapterBookOwned(ctx context.Context, db *gorm.DB, bookID, authorID int64, lock bool) error {
	// 生命周期：下架与删除冷却期禁止写作；隐藏仍可私密存稿。
	// 分两步查：先确认作品归属，再判断是否可写，否则「下架」会伪装成「不存在」，
	// 作者只会以为页面坏了。
	sql := `SELECT id FROM novel_books WHERE id = ? AND author_id = ? AND deleted_at IS NULL`
	if lock {
		sql += ` FOR UPDATE`
	}
	var id int64
	if err := db.WithContext(ctx).Raw(sql, bookID, authorID).Scan(&id).Error; err != nil {
		return err
	}
	if id == 0 {
		return httpx.NotFound("作品不存在")
	}
	var frozen struct {
		Visibility        string     `gorm:"column:visibility"`
		DeleteRequestedAt *time.Time `gorm:"column:delete_requested_at"`
	}
	if err := db.WithContext(ctx).Raw(
		`SELECT visibility, delete_requested_at FROM novel_books WHERE id = ?`, bookID).
		Scan(&frozen).Error; err != nil {
		return err
	}
	if frozen.DeleteRequestedAt != nil {
		return httpx.Conflict("book_frozen", "作品正在删除冷却期，暂时不能新增或编辑章节")
	}
	if frozen.Visibility == VisibilityOffShelf {
		return httpx.Conflict("book_off_shelf", "作品已下架，恢复公开后才能继续写作")
	}
	return nil
}

// isChapterNoConflict 识别 (book_id, chapter_no) 唯一约束冲突（23505）。
// 正常路径下作品行锁已保证序号不撞，这里是并发异常的最后一道兜底。
func isChapterNoConflict(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}

// chapterNoSaveAttempts 是章节序号冲突时的最大尝试次数（含首次）。
//
// 冲突意味着「有人在我们读 MAX(chapter_no) 之后、插入之前先占了这一号」，
// 属于毫秒级窗口。四次尝试配上 3ms 起的指数退避已经远超实际需要，再失败
// 说明是别的写入路径在持续抢占，这时候报错比无限重试更诚实。
const chapterNoSaveAttempts = 4

// withChapterNoRetry 在章节序号唯一冲突时重跑整个事务。
//
// 并发建章（同一作者开两个标签页、自动建章与手动保存同时触发）会读到同一个
// MAX(chapter_no)+1，后插入的那笔必然撞 UNIQUE(book_id, chapter_no)。撞了
// 不是业务错误：回滚、重新读一次序号就能拿到下一个空位。退避是为了让先到的
// 那笔先提交，避免两笔重试再次同步撞在一起。
//
// 其它错误原样返回，绝不重试 —— 参数错误、作品不存在、下架冻结重跑多少次
// 都是同一个结果。
func withChapterNoRetry(ctx context.Context, attempts int, attempt func() error) error {
	if attempts < 1 {
		attempts = 1
	}
	backoff := 3 * time.Millisecond
	var err error
	for i := 0; i < attempts; i++ {
		err = attempt()
		if err == nil || !isChapterNoConflict(err) {
			return err
		}
		if i == attempts-1 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
	}
	return err
}

// chapterCreateKeyIndex 是 (book_id, create_key) 的局部唯一索引。
//
// 建章幂等靠它兜底：同一个键重复提交时，后到的那笔会撞这里，而不是建出
// 第二章。空键走不通该索引（WHERE create_key <> ”），所以老客户端不带
// 幂等键时行为完全不变。
const chapterCreateKeyIndex = "novel_chapters_book_create_key_uniq"

// errChapterCreateKeyTaken 表示同键章节已由另一笔请求建好。
//
// 撞唯一索引后当前事务已被 PostgreSQL 作废（后续语句一律报
// "current transaction is aborted"），因此不能就地读回来：先回滚出去，
// 再由 SaveChapter 在新事务里读。
var errChapterCreateKeyTaken = errors.New("chapter create key already used")

// isUniqueViolationOn 判断错误是否为指定唯一约束/索引冲突。
//
// 章节表上有两个唯一索引（book_id+chapter_no、book_id+create_key），
// 两者都报 23505，处理方式却相反：前者该重试换号，后者该读回既有章节。
// 只看 SQLSTATE 会把它们混为一谈。
func isUniqueViolationOn(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return pgErr.ConstraintName == constraint
	}
	return false
}

// findChapterByCreateKey 按幂等键读回已建好的章节；没有则返回 nil。
func findChapterByCreateKey(ctx context.Context, db *gorm.DB, bookID int64, key string) (*NovelChapter, error) {
	var ch NovelChapter
	if err := db.WithContext(ctx).Raw(
		`SELECT * FROM novel_chapters WHERE book_id = ? AND create_key = ? LIMIT 1`,
		bookID, key).Scan(&ch).Error; err != nil {
		return nil, err
	}
	if ch.ID == 0 {
		return nil, nil
	}
	return &ch, nil
}

// classifyChapterInsertError 把章节插入的唯一冲突翻译成后续动作。
//
// create_key 冲突是「同一笔建章已经存在」，交给调用方读回既有章节；
// 其余错误（含章节序号冲突）原样返回，序号冲突由 withChapterNoRetry 重试。
// 抽成函数是为了能脱离数据库单测这层映射 —— 认错索引就等于把重复提交
// 当成序号被抢，白重试四次要作者手动再点一次保存。
func classifyChapterInsertError(err error) error {
	if err == nil {
		return nil
	}
	if isUniqueViolationOn(err, chapterCreateKeyIndex) {
		return errChapterCreateKeyTaken
	}
	return err
}

// SaveChapter 新建草稿章节。
//
// 章节必须挂在卷下（novel_volumes 是 NOT NULL 外键）：未指定卷时复用本书
// 第一卷，一本书一章都没有时自动建「正文」卷，避免作者先建卷才能写第一章。
//
// 带 CreateKey 时是幂等的：同一个键在同一本书里只会建出一章，重复提交拿到
// 的是第一次建好的那一行（返回值的 Replayed 为真）。没有幂等表，键直接落在
// 章节行上 —— 它天然按书隔离，行没了键也就没了，不需要额外的清理任务。
func (s *Service) SaveChapter(ctx context.Context, bookID, authorID int64, in ChapterInput) (*NovelChapter, error) {
	access, price, err := normalizeChapterAccess(in.AccessType, in.PriceCoins)
	if err != nil {
		return nil, err
	}
	paragraphs, words := PrepareParagraphs(in.ContentText)
	paragraphsJSON, err := MarshalParagraphs(paragraphs)
	if err != nil {
		return nil, err
	}

	createKey := strings.TrimSpace(in.CreateKey)

	var out NovelChapter
	err = withChapterNoRetry(ctx, chapterNoSaveAttempts, func() error {
		out = NovelChapter{}
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := chapterBookOwned(ctx, tx, bookID, authorID, true); err != nil {
				return err
			}

			// 幂等重放：客户端没收到上一次的响应（超时、断网、页面被关），
			// 又发了一遍同一笔建章。先按键读一次，命中就把既有章节原样
			// 交回去 —— 这正是「重复建章」要根治的那一步。
			if createKey != "" {
				existing, err := findChapterByCreateKey(ctx, tx, bookID, createKey)
				if err != nil {
					return err
				}
				if existing != nil {
					out = *existing
					out.Replayed = true
					return nil
				}
			}

			volumeID := in.VolumeID
			if volumeID <= 0 {
				if err := tx.WithContext(ctx).Raw(
					`SELECT id FROM novel_volumes WHERE book_id = ? ORDER BY sort_order ASC, id ASC LIMIT 1`,
					bookID).Scan(&volumeID).Error; err != nil {
					return err
				}
				if volumeID == 0 {
					if err := tx.WithContext(ctx).Raw(
						`INSERT INTO novel_volumes (book_id, title, sort_order) VALUES (?, '正文', 0) RETURNING id`,
						bookID).Scan(&volumeID).Error; err != nil {
						return err
					}
				}
			} else {
				// 显式指定的卷必须属于本书，否则作者可以把章节挂到别人的书上。
				var owned int64
				if err := tx.WithContext(ctx).Raw(
					`SELECT id FROM novel_volumes WHERE id = ? AND book_id = ?`,
					volumeID, bookID).Scan(&owned).Error; err != nil {
					return err
				}
				if owned == 0 {
					return httpx.BadRequest("invalid_volume", "分卷不存在")
				}
			}

			var chapterNo int
			if err := tx.WithContext(ctx).Raw(
				`SELECT COALESCE(MAX(chapter_no), 0) + 1 FROM novel_chapters WHERE book_id = ?`,
				bookID).Scan(&chapterNo).Error; err != nil {
				return err
			}

			// 码字台在正文超过 30 字时自动建章，那时作者往往还没写标题。
			// 与其在目录里留一行空白（点都点不准），不如给一个能改的默认名。
			title := strings.TrimSpace(in.Title)
			if title == "" {
				title = DefaultChapterTitle(chapterNo)
			}

			res := tx.WithContext(ctx).Raw(`
				INSERT INTO novel_chapters
					(book_id, volume_id, chapter_no, title, word_count, access_type, price_coins,
					 is_access_override, content_text, paragraphs_json, author_note, status, audit_status,
					 create_key)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?::jsonb, ?, ?, ?, ?)
				RETURNING *`,
				bookID, volumeID, chapterNo, title, words, access, price,
				in.IsAccessOverride, in.ContentText, string(paragraphsJSON), in.AuthorNote,
				ChapterDraft, AuditApproved, createKey).Scan(&out)
			// 唯一冲突分两种：create_key 说明同键建章已存在，序号冲突留给
			// 外层重试。原样返回 pg 错误，包成 httpx.Conflict 会让重试逻辑
			// 再也认不出这个错误。
			return classifyChapterInsertError(res.Error)
		})
	})
	if err != nil {
		// 并发重复提交：另一笔已经用同一个键建好了，回滚后读回来返回它。
		// 读不到说明那笔又回滚了（极端窗口），按「稍后重试」回 409。
		if errors.Is(err, errChapterCreateKeyTaken) {
			existing, findErr := findChapterByCreateKey(ctx, s.db, bookID, createKey)
			if findErr != nil {
				return nil, findErr
			}
			if existing != nil {
				existing.Replayed = true
				return existing, nil
			}
			return nil, httpx.Conflict("chapter_create_conflict", "同一笔建章正在处理，请稍后重试")
		}
		if isChapterNoConflict(err) {
			return nil, httpx.Conflict("chapter_no_exists", "章节序号冲突，请重试")
		}
		return nil, err
	}
	return &out, nil
}

// UpdateChapter 修改章节。
//
// 已发布章节走 A/B 双版本：正文与标题只写 pending_*，线上内容保持不动，
// 审核通过后才原子覆盖（见 PublishChapter / ApprovePendingChapter）。
// 访问类型、价格、手动特例属于展示元数据，不走审核，直接生效。
func (s *Service) UpdateChapter(ctx context.Context, chapterID, authorID int64, in ChapterInput) (*NovelChapter, error) {
	access, price, err := normalizeChapterAccess(in.AccessType, in.PriceCoins)
	if err != nil {
		return nil, err
	}
	paragraphs, words := PrepareParagraphs(in.ContentText)
	paragraphsJSON, err := MarshalParagraphs(paragraphs)
	if err != nil {
		return nil, err
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ch NovelChapter
		if err := tx.WithContext(ctx).Raw(`
			SELECT c.* FROM novel_chapters c
			JOIN novel_books b ON b.id = c.book_id
			WHERE c.id = ? AND b.author_id = ? AND b.deleted_at IS NULL
			  AND b.visibility <> 'off_shelf' AND b.delete_requested_at IS NULL
			FOR UPDATE OF c`, chapterID, authorID).Scan(&ch).Error; err != nil {
			return err
		}
		if ch.ID == 0 {
			return httpx.NotFound("章节不存在")
		}

		// 访问类型/价格/手动特例属于展示元数据，两种状态都直接生效。
		u := newUpdate()
		u.set("access_type", access)
		u.set("price_coins", price)
		u.set("is_access_override", in.IsAccessOverride)
		if ch.Status == ChapterPublished {
			// 只在正文/标题真的变了时才生成待审副本。阅读器会自动保存（每 30 秒），
			// 若无条件写 pending_*，一打开编辑页就会把线上章节标成「待审」，
			// 作者会误以为线上内容已经变了。
			// 与「当前待审副本」比较：未进入待审时以线上正文为基线，已进入待审
			// 时以副本为基线。两次自动保存内容相同即 no-op，不会反复刷新审核状态。
			pendingTitle, pendingContent := ch.Title, ch.ContentText
			if ch.AuditStatus == AuditPending {
				pendingTitle, pendingContent = ch.PendingTitle, ch.PendingContentText
			}
			if in.Title != pendingTitle || in.ContentText != pendingContent {
				u.set("pending_title", in.Title)
				u.set("pending_content_text", in.ContentText)
				u.set("audit_status", AuditPending)
			}
		} else {
			u.set("title", in.Title)
			u.set("content_text", in.ContentText)
			u.set("paragraphs_json", gorm.Expr("?::jsonb", string(paragraphsJSON)))
			u.set("word_count", words)
			u.set("author_note", in.AuthorNote)
			u.set("audit_status", AuditApproved)
			// 未发布章节改了正文：同样要清掉可能残留的 TTS 音频。
			u.set("tts_status", TTSNone)
			u.set("tts_audio_url", "")
			u.set("tts_duration_secs", 0)
			u.set("tts_requested_at", nil)
			u.set("tts_claimed_at", nil)
			u.set("tts_attempts", 0)
			u.set("tts_error", "")
		}

		sql, args := u.build()
		args = append(args, ch.ID)
		res := tx.WithContext(ctx).Exec(`UPDATE novel_chapters SET `+sql+` WHERE id = ?`, args...)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return httpx.NotFound("章节不存在")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetChapter(ctx, chapterID)
}

// promotePendingTx 把待审副本转正（若存在正文副本）。
//
// 没有正文副本时只清审核状态：作者可能只改了标题或提交了空修订，
// 不能让它永远卡在 pending_audit。
func promotePendingTx(tx *gorm.DB, ch *NovelChapter) error {
	if strings.TrimSpace(ch.PendingContentText) != "" {
		paragraphs, words := PrepareParagraphs(ch.PendingContentText)
		paragraphsJSON, err := MarshalParagraphs(paragraphs)
		if err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE novel_chapters SET
				title = COALESCE(NULLIF(?, ''), title),
				content_text = ?,
				paragraphs_json = ?::jsonb,
				word_count = ?,
				pending_title = '',
				pending_content_text = '',
				audit_status = ?,
				audit_reject_reason = ''
			WHERE id = ?`,
			ch.PendingTitle, ch.PendingContentText, string(paragraphsJSON), words,
			AuditApproved, ch.ID).Error; err != nil {
			return err
		}
		// 正文变了，之前合成的音频已经对不上：必须作废，否则读者会听到旧版本。
		return InvalidateChapterTTSTx(tx, ch.ID)
	}
	return tx.Exec(
		`UPDATE novel_chapters SET audit_status = ?, audit_reject_reason = '' WHERE id = ?`,
		AuditApproved, ch.ID).Error
}

// PublishChapter 立即发布章节。
//
// 事件总线是同步的，必须在事务提交后发事件：否则订阅方可能在事务回滚后
// 仍收到「已发布」通知，追更红点就会指向一个不存在的章节。
func (s *Service) PublishChapter(ctx context.Context, chapterID, authorID int64) (*NovelChapter, error) {
	var notify bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ch NovelChapter
		if err := tx.WithContext(ctx).Raw(`
			SELECT c.* FROM novel_chapters c
			JOIN novel_books b ON b.id = c.book_id
			WHERE c.id = ? AND b.author_id = ? AND b.deleted_at IS NULL
			  AND b.visibility <> 'off_shelf' AND b.delete_requested_at IS NULL
			FOR UPDATE OF c`, chapterID, authorID).Scan(&ch).Error; err != nil {
			return err
		}
		if ch.ID == 0 {
			return httpx.NotFound("章节不存在")
		}

		wasPublished := ch.Status == ChapterPublished
		hadPending := ch.AuditStatus == AuditPending
		pendingText := strings.TrimSpace(ch.PendingContentText)

		if hadPending {
			if err := promotePendingTx(tx, &ch); err != nil {
				return err
			}
		}
		// 已上线且没有待审正文：视为幂等调用，不重复发事件。
		if wasPublished && !(hadPending && pendingText != "") {
			return nil
		}

		if err := tx.WithContext(ctx).Exec(`
			UPDATE novel_chapters SET
				status = ?, published_at = COALESCE(published_at, now()),
				scheduled_publish_at = NULL
			WHERE id = ?`, ChapterPublished, ch.ID).Error; err != nil {
			return err
		}
		notify = true
		return s.UpdateBookCounters(ctx, tx, ch.BookID)
	})
	if err != nil {
		return nil, err
	}

	ch, err := s.GetChapter(ctx, chapterID)
	if err != nil {
		return nil, err
	}
	if notify {
		s.PublishChapterNotice(ctx, ch.BookID, ch.ID, ch.ChapterNo)
	}
	return ch, nil
}

// ScheduleChapter 设置准点发布。
//
// 已发布章节不能用定时发布「改期」——它已经在线上，读者可能已购买；
// 需要改内容就走 A/B 双版本，需要改时间没有业务意义。
func (s *Service) ScheduleChapter(ctx context.Context, chapterID, authorID int64, at time.Time) (*NovelChapter, error) {
	if !at.After(time.Now()) {
		return nil, httpx.BadRequest("invalid_schedule", "定时发布时间必须晚于当前时间")
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ch NovelChapter
		if err := tx.WithContext(ctx).Raw(`
			SELECT c.* FROM novel_chapters c
			JOIN novel_books b ON b.id = c.book_id
			WHERE c.id = ? AND b.author_id = ? AND b.deleted_at IS NULL
			  AND b.visibility <> 'off_shelf' AND b.delete_requested_at IS NULL
			FOR UPDATE OF c`, chapterID, authorID).Scan(&ch).Error; err != nil {
			return err
		}
		if ch.ID == 0 {
			return httpx.NotFound("章节不存在")
		}
		if ch.Status == ChapterPublished {
			return httpx.Conflict("chapter_published", "已发布章节无法设置定时发布")
		}
		return tx.WithContext(ctx).Exec(
			`UPDATE novel_chapters SET status = ?, scheduled_publish_at = ? WHERE id = ?`,
			ChapterScheduled, at, ch.ID).Error
	})
	if err != nil {
		return nil, err
	}
	return s.GetChapter(ctx, chapterID)
}

// DeleteChapter 删除草稿或定时章节。
//
// 已发布章节不能删：统一购买凭证会保留章节权益记录，
// 物理删章会连同读者的付费凭证一起抹掉，审计与退款都失去依据。
func (s *Service) DeleteChapter(ctx context.Context, chapterID, authorID int64) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ch NovelChapter
		if err := tx.WithContext(ctx).Raw(`
			SELECT c.* FROM novel_chapters c
			JOIN novel_books b ON b.id = c.book_id
			WHERE c.id = ? AND b.author_id = ? AND b.deleted_at IS NULL
			  AND b.visibility <> 'off_shelf' AND b.delete_requested_at IS NULL
			FOR UPDATE OF c`, chapterID, authorID).Scan(&ch).Error; err != nil {
			return err
		}
		if ch.ID == 0 {
			return httpx.NotFound("章节不存在")
		}
		if ch.Status == ChapterPublished {
			return httpx.Conflict("chapter_published", "已发布章节不可删除（购买凭证依赖章节记录）")
		}
		if err := tx.WithContext(ctx).Exec(`DELETE FROM novel_chapters WHERE id = ?`, ch.ID).Error; err != nil {
			return err
		}
		return s.UpdateBookCounters(ctx, tx, ch.BookID)
	})
}

// AdminDeleteChapter 后台强制删除章节（含已发布）。
//
// 作者端 DeleteChapter 拒绝删除已发布章节，因为读者手里的购买凭证会指向
// 不存在的章节；后台管理员可以显式强删，因此这里不做作者校验，也不拦已发布。
// 购买凭证（media_episode_purchases.episode_id 无外键）与账本流水保留，
// 段评、章评与阅读记录按外键 ON DELETE CASCADE 一并清除。
func (s *Service) AdminDeleteChapter(ctx context.Context, bookID, chapterID int64) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ch struct {
			ID int64 `gorm:"column:id"`
		}
		if err := tx.WithContext(ctx).Raw(`
			SELECT id FROM novel_chapters
			WHERE id = ? AND book_id = ?
			FOR UPDATE`, chapterID, bookID).Scan(&ch).Error; err != nil {
			return err
		}
		if ch.ID == 0 {
			return httpx.NotFound("章节不存在")
		}
		if err := tx.WithContext(ctx).Exec(`DELETE FROM novel_chapters WHERE id = ?`, ch.ID).Error; err != nil {
			return err
		}
		return s.UpdateBookCounters(ctx, tx, bookID)
	})
}

// GetChapter 读取章节（含未发布的草稿，作者后台与审核路径共用）。
func (s *Service) GetChapter(ctx context.Context, chapterID int64) (*NovelChapter, error) {
	var ch NovelChapter
	if err := s.db.WithContext(ctx).Raw(
		`SELECT * FROM novel_chapters WHERE id = ?`, chapterID).Scan(&ch).Error; err != nil {
		return nil, err
	}
	if ch.ID == 0 {
		return nil, httpx.NotFound("章节不存在")
	}
	return &ch, nil
}

// ApprovePendingChapter 审核通过待审修订（后台路径，无作者校验）。
func (s *Service) ApprovePendingChapter(ctx context.Context, chapterID int64) (*NovelChapter, error) {
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.PromotePendingInTx(ctx, tx, chapterID)
	})
	if err != nil {
		return nil, err
	}
	return s.GetChapter(ctx, chapterID)
}

// PromotePendingInTx 在调用方事务内把待审修订原子转正。
//
// 实现 contract.ChapterPromoter：L3 语义审核判定 safe 后，审核服务在自己的
// 事务里调用本方法，因此段落重算与 TTS 作废都复用这里的业务规则，
// 核心包不需要复制一份 SQL（CLAUDE.md 铁律 5）。
func (s *Service) PromotePendingInTx(ctx context.Context, tx *gorm.DB, chapterID int64) error {
	if tx == nil {
		return errors.New("novel: 转正事务不能为空")
	}
	var ch NovelChapter
	if err := tx.WithContext(ctx).Raw(
		`SELECT * FROM novel_chapters WHERE id = ? FOR UPDATE`, chapterID).Scan(&ch).Error; err != nil {
		return err
	}
	if ch.ID == 0 {
		return httpx.NotFound("章节不存在")
	}
	return promotePendingTx(tx, &ch)
}

// PublishScheduled 把到点的定时章节转正，供 Asynq 定时任务调用。
//
// CAS 在 SQL 层完成：status='scheduled' 且已到期的行才会被选中，两个 worker
// 并发执行时后到者用 FOR UPDATE SKIP LOCKED 直接跳过已被占用的行。
func (s *Service) PublishScheduled(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}

	type published struct {
		ID        int64 `gorm:"column:id"`
		BookID    int64 `gorm:"column:book_id"`
		ChapterNo int   `gorm:"column:chapter_no"`
	}
	var rows []published

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.WithContext(ctx).Raw(`
			UPDATE novel_chapters SET
				status = 'published', published_at = COALESCE(published_at, now()), scheduled_publish_at = NULL
			WHERE id IN (
				SELECT c.id FROM novel_chapters c
				JOIN novel_books b ON b.id = c.book_id
				WHERE c.status = 'scheduled' AND c.scheduled_publish_at IS NOT NULL
				  AND c.scheduled_publish_at <= now()
				  AND b.deleted_at IS NULL
				  AND b.visibility <> 'off_shelf' AND b.delete_requested_at IS NULL
				ORDER BY c.scheduled_publish_at ASC
				LIMIT ? FOR UPDATE SKIP LOCKED
			)
			RETURNING id, book_id, chapter_no`, limit).Scan(&rows).Error; err != nil {
			return err
		}
		seen := make(map[int64]bool, len(rows))
		for _, r := range rows {
			if seen[r.BookID] {
				continue
			}
			seen[r.BookID] = true
			if err := s.UpdateBookCounters(ctx, tx, r.BookID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	// 事务提交后再发事件：同步事件总线不能在事务里触发。
	for _, r := range rows {
		s.PublishChapterNotice(ctx, r.BookID, r.ID, r.ChapterNo)
	}
	return len(rows), nil
}

// UpdateBookCounters 重算作品的字数/章数/最新章节缓存。
//
// 一次 UPDATE 完成：聚合子查询与最新章定位都走 idx_novel_chapters_toc，
// 避免「先查后写」在并发发布下算出互相覆盖的结果。
func (s *Service) UpdateBookCounters(ctx context.Context, tx *gorm.DB, bookID int64) error {
	return tx.WithContext(ctx).Exec(`
		UPDATE novel_books b SET
			total_words = COALESCE(s.words, 0),
			total_chapters = COALESCE(s.cnt, 0),
			latest_chapter_id = COALESCE(s.last_id, 0),
			latest_chapter_no = COALESCE(s.last_no, 0),
			latest_published_at = s.last_at
		FROM (
			SELECT COALESCE(SUM(word_count), 0) AS words, COUNT(*) AS cnt,
			       (SELECT id FROM novel_chapters
			         WHERE book_id = ? AND status = 'published'
			         ORDER BY chapter_no DESC LIMIT 1) AS last_id,
			       (SELECT chapter_no FROM novel_chapters
			         WHERE book_id = ? AND status = 'published'
			         ORDER BY chapter_no DESC LIMIT 1) AS last_no,
			       (SELECT MAX(published_at) FROM novel_chapters
			         WHERE book_id = ? AND status = 'published') AS last_at
			FROM novel_chapters WHERE book_id = ? AND status = 'published'
		) s
		WHERE b.id = ?`, bookID, bookID, bookID, bookID, bookID).Error
}
