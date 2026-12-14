package page

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// hashSchema 是当前哈希规则版本，写入 content_page_revisions.hash_schema。
// 规则变更时递增，历史快照无需回填重算。
const hashSchema int16 = 1

// snapshot 是参与哈希与落库的字段集，显式白名单。
//
// 不用「key=value 换行拼接」：字段值含换行或分隔符时可构造碰撞
// （title="a\nb=c" 与 title="a" 加额外字段），JSON 序列化天然消除该歧义。
type snapshot struct {
	Slug           string
	Kind           string
	Title          string
	Excerpt        string
	Body           string
	Version        string
	IsPinned       bool
	SortOrder      int
	EffectiveAt    *time.Time
	SeoTitle       string
	SeoDescription string
}

func snapshotOfPage(p *ContentPage) snapshot {
	return snapshot{
		Slug: p.Slug, Kind: p.Kind, Title: p.Title, Excerpt: p.Excerpt, Body: p.Body,
		Version: p.Version, IsPinned: p.IsPinned, SortOrder: p.SortOrder,
		EffectiveAt: p.EffectiveAt, SeoTitle: p.SeoTitle, SeoDescription: p.SeoDescription,
	}
}

func snapshotOfRevision(r *ContentPageRevision) snapshot {
	return snapshot{
		Slug: r.Slug, Kind: r.Kind, Title: r.Title, Excerpt: r.Excerpt, Body: r.Body,
		Version: r.Version, IsPinned: r.IsPinned, SortOrder: r.SortOrder,
		EffectiveAt: r.EffectiveAt, SeoTitle: r.SeoTitle, SeoDescription: r.SeoDescription,
	}
}

// hash 返回快照规范化后的 SHA-256（小写十六进制）。
//
// 规范化规则（§5.1）：
//   - UTF-8、无 BOM；
//   - 键按字典序（Go 的 map 序列化天然如此），无空格，`<>&` 不转义（SetEscapeHTML(false)）；
//   - 时间统一 RFC3339 UTC，空 effective_at 保留 null；
//   - 布尔为 true/false，非 1/0。
//
// SetEscapeHTML 必须关掉：默认会输出 \u003c 之类，那就不再是 JCS，
// 换一种语言实现的校验器会算出不同的哈希。
func hash(s snapshot) (string, error) {
	payload := map[string]any{
		"slug":            s.Slug,
		"kind":            s.Kind,
		"title":           s.Title,
		"excerpt":         s.Excerpt,
		"body":            s.Body,
		"is_pinned":       s.IsPinned,
		"sort_order":      s.SortOrder,
		"version":         s.Version,
		"effective_at":    nil,
		"seo_title":       s.SeoTitle,
		"seo_description": s.SeoDescription,
	}
	if s.EffectiveAt != nil {
		payload["effective_at"] = s.EffectiveAt.UTC().Format(time.RFC3339)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return "", err
	}
	// Encoder.Encode 会追加换行，哈希必须对确定字节序列计算。
	raw := bytes.TrimRight(buf.Bytes(), "\n")
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// PublishResult 是发布结果。
type PublishResult struct {
	Page     *ContentPage
	Revision *ContentPageRevision
	// Created 为 false 表示幂等命中（内容与线上一致）或复用既有快照，未新建。
	Created bool
}

// Publish 以当前编辑态生成新快照并置为线上版本。
//
// 整个动作在一个事务内完成：锁页面行 → 读编辑态 → 算哈希 → 插快照 →
// 切指针与状态。任一步失败整体回滚，不会出现「快照已建但线上未切」
// 或「指针已切但快照不存在」的中间态。
func (s *Service) Publish(ctx context.Context, id int64, actorID int64) (*PublishResult, error) {
	if id <= 0 {
		return nil, httpx.BadRequest("invalid_id", "内容编号无效")
	}
	var out PublishResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		p, err := lockPage(tx, id)
		if err != nil {
			return err
		}
		h, err := hash(snapshotOfPage(p))
		if err != nil {
			return err
		}
		if p.PublishedRevisionID != nil {
			var cur ContentPageRevision
			if err := tx.Where("id = ?", *p.PublishedRevisionID).Take(&cur).Error; err == nil && cur.ContentHash == h {
				// 内容与线上一致：不新建快照。重复点「发布」不该堆出一串同内容版本。
				out.Page, out.Revision, out.Created = p, &cur, false
				return nil
			}
		}
		// 归档后重新发布：若历史快照已有同内容，直接重指向，不新建。
		if reused, err := findRevisionByHash(tx, id, h); err != nil {
			return err
		} else if reused != nil {
			if err := setPublished(tx, id, reused.ID, actorID); err != nil {
				return err
			}
			out.Revision, out.Created = reused, false
			return nil
		}
		rev, err := createRevision(tx, p, h, actorID)
		if err != nil {
			return err
		}
		if err := setPublished(tx, id, rev.ID, actorID); err != nil {
			return err
		}
		out.Revision, out.Created = rev, true
		return nil
	})
	if err != nil {
		return nil, err
	}
	fresh, err := s.byID(ctx, id)
	if err != nil {
		return nil, err
	}
	out.Page = fresh
	return &out, nil
}

// PublishRevision 以历史快照内容新建一条快照并置为线上（回滚）。
//
// 回滚不是「把指针拨回旧版本」，而是「以旧内容再发布一次」：
// 指针回拨会让 revision_no 的语义断裂（线上版本号倒退），
// 也会让「第 N 次发布是什么内容」在审计上无法解释。
func (s *Service) PublishRevision(ctx context.Context, id int64, rev int, actorID int64) (*PublishResult, error) {
	if id <= 0 || rev <= 0 {
		return nil, httpx.BadRequest("invalid_id", "编号无效")
	}
	var out PublishResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		p, err := lockPage(tx, id)
		if err != nil {
			return err
		}
		var src ContentPageRevision
		if err := tx.Where("page_id = ? AND revision_no = ?", id, rev).Take(&src).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return httpx.New(404, "revision_not_found", "该版本不存在", nil)
			}
			return err
		}
		h, err := hash(snapshotOfRevision(&src))
		if err != nil {
			return err
		}
		// 当前线上已是这份内容：无需重复发布。
		if p.PublishedRevisionID != nil {
			var cur ContentPageRevision
			if err := tx.Where("id = ?", *p.PublishedRevisionID).Take(&cur).Error; err == nil && cur.ContentHash == h {
				out.Page, out.Revision, out.Created = p, &cur, false
				return nil
			}
		}
		if reused, err := findRevisionByHash(tx, id, h); err != nil {
			return err
		} else if reused != nil {
			if err := setPublished(tx, id, reused.ID, actorID); err != nil {
				return err
			}
			out.Revision, out.Created = reused, false
			return nil
		}
		created, err := createRevisionFromSnapshot(tx, p, snapshotOfRevision(&src), h, actorID)
		if err != nil {
			return err
		}
		if err := setPublished(tx, id, created.ID, actorID); err != nil {
			return err
		}
		out.Revision, out.Created = created, true
		return nil
	})
	if err != nil {
		return nil, err
	}
	fresh, err := s.byID(ctx, id)
	if err != nil {
		return nil, err
	}
	out.Page = fresh
	return &out, nil
}

// lockPage 取页面行并加行锁。
//
// FOR UPDATE 是必需的：revision_no = max+1 在并发下会算出同一个值，
// 虽被 uq_content_page_revisions_no 拦住，但表现为一次无意义的失败。
func lockPage(tx *gorm.DB, id int64) (*ContentPage, error) {
	var p ContentPage
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Take(&p).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, httpx.NotFound("内容不存在")
		}
		return nil, err
	}
	if p.DeletedAt != nil {
		// 已软删的内容不可发布：它的线上快照必然为空，发布等于绕过删除。
		return nil, httpx.NotFound("内容不存在")
	}
	return &p, nil
}

// findRevisionByHash 查找本页是否已有同内容快照。
func findRevisionByHash(tx *gorm.DB, pageID int64, h string) (*ContentPageRevision, error) {
	var r ContentPageRevision
	err := tx.Where("page_id = ? AND content_hash = ?", pageID, h).
		Order("revision_no DESC").Take(&r).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &r, nil
}

// createRevision 以页面当前编辑态新建快照。
func createRevision(tx *gorm.DB, p *ContentPage, h string, actorID int64) (*ContentPageRevision, error) {
	return createRevisionFromSnapshot(tx, p, snapshotOfPage(p), h, actorID)
}

func createRevisionFromSnapshot(tx *gorm.DB, p *ContentPage, s snapshot, h string, actorID int64) (*ContentPageRevision, error) {
	var maxNo int
	if err := tx.Raw(`SELECT COALESCE(MAX(revision_no), 0) FROM content_page_revisions WHERE page_id = ?`,
		p.ID).Scan(&maxNo).Error; err != nil {
		return nil, err
	}
	rev := &ContentPageRevision{
		PageID: p.ID, RevisionNo: maxNo + 1,
		Version: s.Version, Slug: s.Slug, Kind: s.Kind, Title: s.Title,
		Excerpt: s.Excerpt, Body: s.Body, IsPinned: s.IsPinned, SortOrder: s.SortOrder,
		EffectiveAt: s.EffectiveAt, SeoTitle: s.SeoTitle, SeoDescription: s.SeoDescription,
		ContentHash: h, HashSchema: hashSchema, CreatedBy: actorID,
		PublishedAt: time.Now().UTC(),
	}
	if err := tx.Create(rev).Error; err != nil {
		return nil, err
	}
	return rev, nil
}

// setPublished 切指针与状态。两者必须同时改，否则违反 ck_content_pages_live。
func setPublished(tx *gorm.DB, id int64, revisionID int64, actorID int64) error {
	return tx.Model(&ContentPage{}).Where("id = ?", id).Updates(map[string]any{
		"status":                StatusPublished,
		"published_revision_id": revisionID,
		"updated_by":            actorID,
	}).Error
}

// byID 读取最新页面行。
func (s *Service) byID(ctx context.Context, id int64) (*ContentPage, error) {
	var p ContentPage
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&p).Error; err != nil {
		return nil, err
	}
	return &p, nil
}
