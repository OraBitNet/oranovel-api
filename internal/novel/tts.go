package novel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 听书模式 B：云端 TTS 合成 + 私有存储。
//
// 生成是异步的：作者/管理员点「生成音频」只把章节标成 generating 并记录请求时间，
// Asynq 每分钟扫一次并把结果写回。这样：
//   - HTTP 请求不会被几十秒的合成阻塞；
//   - worker 崩溃后可恢复（tts_claimed_at 超时后重新可抢占）；
//   - 反复失败有熔断（tts_attempts 上限后置 failed，不再重试）。
//
// tts_audio_url 列存的是**存储 key**而不是可直链的 URL：音频受付费墙保护，
// 出口每次都要重新判权。把 key 直接拼成 URL 会让已购读者之外的任何人可下载。

const (
	// ttsMaxTextRunes 限制单次合成的正文长度：超长请求既慢又贵。
	ttsMaxTextRunes = 20_000
	// ttsClaimTimeout 是抢占超时：worker 崩溃后 10 分钟可被其它 worker 接手。
	ttsClaimTimeout = 10 * time.Minute
	// ttsMaxAttempts 是熔断阈值。
	ttsMaxAttempts = 3
	// ttsAudioTTL 是签名直链的有效期。
	ttsAudioTTL = 10 * time.Minute
	// TTSStaleAfter 是「合成中」超过多久视为失败。
	//
	// worker 停机或进程崩溃时，章节会永久停在 generating，读者只能看到
	// 「正在合成」。读取侧按这个阈值兜底成可重试的失败态，不依赖 worker。
	TTSStaleAfter = 30 * time.Minute
)

var (
	// ErrTTSNotConfigured 表示没有可用的语音驱动或存储。
	ErrTTSNotConfigured = errors.New("tts_not_configured")
	// ErrTTSNotReady 表示音频尚未生成完成。
	ErrTTSNotReady = errors.New("tts_not_ready")
)

// ttsStorageKey 生成音频对象的存储键。
//
// 只用两个整数拼路径，不接受任何外部字符串，因此不存在路径穿越。
func ttsStorageKey(bookID, chapterID int64) string {
	return "novel/tts/" + strconv.FormatInt(bookID, 10) + "/" + strconv.FormatInt(chapterID, 10) + ".mp3"
}

// TTSAvailable 报告云端听书是否已配置。
func (s *Service) TTSAvailable() bool {
	return s.ttsDriver() != nil && s.storage() != nil
}

// RequestChapterTTS 把章节标记为待合成。仅本书作者（或管理员，由 HTTP 层判定）可调用。
func (s *Service) RequestChapterTTS(ctx context.Context, chapterID, authorID int64) error {
	if !s.TTSAvailable() {
		return ErrTTSNotConfigured
	}
	var ch struct {
		ID        int64  `gorm:"column:id"`
		BookID    int64  `gorm:"column:book_id"`
		Status    string `gorm:"column:status"`
		TTSStatus string `gorm:"column:tts_status"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT c.id, c.book_id, c.status, c.tts_status
		FROM novel_chapters c JOIN novel_books b ON b.id = c.book_id
		WHERE c.id = ? AND b.author_id = ? AND b.deleted_at IS NULL`,
		chapterID, authorID).Scan(&ch).Error; err != nil {
		return err
	}
	if ch.ID == 0 {
		// 归属不符按「不存在」处理，避免泄漏章节是否存在。
		return httpx.NotFound("章节不存在")
	}
	if ch.Status != ChapterPublished {
		return httpx.Conflict("chapter_not_published", "只有已发布章节可以生成音频")
	}
	if ch.TTSStatus == TTSReady {
		return nil // 已经生成过，幂等
	}
	return s.db.WithContext(ctx).Exec(`
		UPDATE novel_chapters
		SET tts_status = ?, tts_requested_at = now(), tts_claimed_at = NULL,
		    tts_attempts = 0, tts_error = ''
		WHERE id = ?`, TTSGenerating, chapterID).Error
}

// GeneratePendingTTS 处理待合成章节，返回成功条数。
func (s *Service) GeneratePendingTTS(ctx context.Context, limit int) (int, error) {
	if !s.TTSAvailable() {
		return 0, nil // 未配置不算任务失败
	}
	if limit <= 0 || limit > 20 {
		limit = 5
	}

	type pending struct {
		ID       int64  `gorm:"column:id"`
		BookID   int64  `gorm:"column:book_id"`
		Content  string `gorm:"column:content_text"`
		Attempts int    `gorm:"column:tts_attempts"`
	}

	// 抢占必须在事务内完成：SELECT ... FOR UPDATE SKIP LOCKED 的行锁只在
	// 当前事务有效，事务提交后再写就是「先查后改」，两个 worker 会同时合成同一章。
	var rows []pending
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(`
			SELECT id, book_id, content_text, tts_attempts
			FROM novel_chapters
			WHERE tts_status = ?
			  AND (tts_claimed_at IS NULL OR tts_claimed_at < now() - make_interval(secs => ?))
			ORDER BY COALESCE(tts_requested_at, created_at) ASC, id ASC
			LIMIT ?
			FOR UPDATE SKIP LOCKED`,
			TTSGenerating, int(ttsClaimTimeout.Seconds()), limit).Scan(&rows).Error; err != nil {
			return err
		}
		for i := range rows {
			if err := tx.Exec(`
				UPDATE novel_chapters
				SET tts_claimed_at = now(), tts_attempts = tts_attempts + 1
				WHERE id = ?`, rows[i].ID).Error; err != nil {
				return err
			}
			rows[i].Attempts++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	done := 0
	for _, r := range rows {
		if r.Attempts > ttsMaxAttempts {
			_ = s.markTTSFailed(ctx, r.ID, "超过最大重试次数")
			continue
		}
		// 合成可能耗时数十秒：放在事务外做，避免长时间持锁。
		if err := s.synthesizeChapter(ctx, r.ID, r.BookID, r.Content); err != nil {
			s.log.Warn("TTS 合成失败", "chapter_id", r.ID, "err", err)
			_ = s.markTTSFailed(ctx, r.ID, err.Error())
			continue
		}
		done++
	}
	return done, nil
}

// SynthesizeOutput 是一次成功合成产出的结果（不含数据库写入）。
type SynthesizeOutput struct {
	Key          string
	DurationSecs int
}

// synthesizeChapter 合成并落存储，再把结果写回章节行。
//
// 驱动与存储调用被拆到 synthesize()，便于无数据库的单元测试覆盖；
// 这里只负责把结果落库。
func (s *Service) synthesizeChapter(ctx context.Context, chapterID, bookID int64, text string) error {
	out, err := s.synthesize(ctx, bookID, chapterID, text)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Exec(`
		UPDATE novel_chapters
		SET tts_audio_url = ?, tts_duration_secs = ?, tts_status = ?,
		    tts_claimed_at = NULL, tts_error = ''
		WHERE id = ?`, out.Key, out.DurationSecs, TTSReady, chapterID).Error
}

// synthesize 调用驱动并把音频写入存储，返回存储键与时长。
func (s *Service) synthesize(ctx context.Context, bookID, chapterID int64, text string) (SynthesizeOutput, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return SynthesizeOutput{}, errors.New("章节正文为空，无法合成")
	}
	if n := len([]rune(text)); n > ttsMaxTextRunes {
		text = string([]rune(text)[:ttsMaxTextRunes])
	}

	// 长章节会被驱动拆成多段串行合成。实测每千字约 45–60 秒，
	// 超时按字数放宽，避免后半章被 120 秒的上限截断。
	timeout := 120 * time.Second
	if n := len([]rune(text)); n > 1000 {
		timeout += time.Duration(n/1000) * 60 * time.Second
	}
	synCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	drv := s.ttsDriver()
	if drv == nil {
		return SynthesizeOutput{}, ErrTTSNotConfigured
	}
	res, err := drv.Synthesize(synCtx, contract.TTSInput{
		Text: text, Speed: 1000, Format: "mp3",
	})
	if err != nil {
		return SynthesizeOutput{}, fmt.Errorf("语音驱动失败: %w", err)
	}
	if len(res.Audio) == 0 {
		return SynthesizeOutput{}, errors.New("语音驱动返回空音频")
	}
	key := ttsStorageKey(bookID, chapterID)
	contentType := res.ContentType
	if contentType == "" {
		contentType = "audio/mpeg"
	}
	stg := s.storage()
	if stg == nil {
		return SynthesizeOutput{}, ErrTTSNotConfigured
	}
	if err := stg.Put(ctx, key, bytes.NewReader(res.Audio), int64(len(res.Audio)), contentType); err != nil {
		return SynthesizeOutput{}, fmt.Errorf("写入音频存储失败: %w", err)
	}
	return SynthesizeOutput{Key: key, DurationSecs: res.DurationSecs}, nil
}

// markTTSFailed 记录失败结论；调用方忽略错误（失败态本身不阻塞队列）。
func (s *Service) markTTSFailed(ctx context.Context, chapterID int64, reason string) error {
	return s.db.WithContext(ctx).Exec(`
		UPDATE novel_chapters
		SET tts_status = ?, tts_error = ?, tts_claimed_at = NULL
		WHERE id = ?`, TTSFailed, truncateRunes(reason, 500), chapterID).Error
}

// InvalidateChapterTTSTx 在正文变更后作废已生成的音频。
//
// 正文改了音频还留着，读者听到的会是旧版本——这比没有音频更糟。
func InvalidateChapterTTSTx(tx *gorm.DB, chapterID int64) error {
	if chapterID <= 0 {
		return nil
	}
	return tx.Exec(`
		UPDATE novel_chapters
		SET tts_status = ?, tts_audio_url = '', tts_duration_secs = 0,
		    tts_requested_at = NULL, tts_claimed_at = NULL, tts_attempts = 0, tts_error = ''
		WHERE id = ?`, TTSNone, chapterID).Error
}

// ChapterAudioKey 返回章节音频的存储 key 与状态。
func (s *Service) ChapterAudioKey(ctx context.Context, chapterID int64) (string, string, int, error) {
	var row struct {
		Key     string `gorm:"column:tts_audio_url"`
		Status  string `gorm:"column:tts_status"`
		Seconds int    `gorm:"column:tts_duration_secs"`
	}
	if err := s.db.WithContext(ctx).Raw(
		`SELECT tts_audio_url, tts_status, tts_duration_secs FROM novel_chapters WHERE id = ?`,
		chapterID).Scan(&row).Error; err != nil {
		return "", "", 0, err
	}
	if row.Key == "" || row.Status != TTSReady {
		return "", row.Status, row.Seconds, ErrTTSNotReady
	}
	return row.Key, row.Status, row.Seconds, nil
}

// ReadAudio 把音频整体读入内存。
//
// 章节音频通常是几百 KB 到几 MB；storage.Driver.Open 只返回 io.ReadCloser
// （不支持 Range 随机读），因此这里一次性读完再交给 HTTP 层输出。
// 换成 S3 时上层会优先走签名直链，不到这里。
func (s *Service) ReadAudio(ctx context.Context, key string) ([]byte, string, error) {
	stg := s.storage()
	if stg == nil {
		return nil, "", ErrTTSNotConfigured
	}
	rc, info, err := stg.Open(ctx, key)
	if err != nil {
		return nil, "", err
	}
	defer rc.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(rc); err != nil {
		return nil, "", err
	}
	contentType := info.ContentType
	if contentType == "" {
		contentType = "audio/mpeg"
	}
	return buf.Bytes(), contentType, nil
}

// AudioSignedURL 返回签名直链（存储不支持签名时返回 ErrTTSNotSupported）。
func (s *Service) AudioSignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	stg := s.storage()
	if stg == nil {
		return "", ErrTTSNotConfigured
	}
	if ttl <= 0 {
		ttl = ttsAudioTTL
	}
	return stg.GetSignedURL(ctx, key, ttl)
}

// AudioTTL 暴露默认有效期，供 HTTP 层引用。
func AudioTTL() time.Duration { return ttsAudioTTL }
