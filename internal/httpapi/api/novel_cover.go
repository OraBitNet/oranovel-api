package api

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/imageproc"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/internal/storage"
)

// 作品封面上传。
//
// 与头像同一条链路：解码 → 按后台设置的比例裁剪 → 压缩 → 落公开存储 →
// 登记 media_attachments → 回写 novel_books.cover_url。库里只存直链，换存储
// 驱动（本地 → 对象存储 / CDN）时只有解析逻辑变，历史封面照旧可读。
//
// 封面按 3:4 竖版裁剪，与前台书籍卡片的 72×96 容器一致；宽高来自后台
// 「附件配置 · 头像与封面」，默认 600×800。

// coverPolicy 是一次封面上传的行为参数，全部来自后台设置。
type coverPolicy struct {
	MaxBytes int64
	Allowed  map[string]bool
	Width    int
	Height   int
	Compress bool
}

// coverUploadPolicy 读当前上传策略。设置缺失时与 schema 默认值保持一致。
func (d *Deps) coverUploadPolicy(ctx context.Context) coverPolicy {
	pol := coverPolicy{
		MaxBytes: 5 << 20,
		Allowed:  splitExtSet(defaultAllowedExt),
		Width:    600,
		Height:   800,
		Compress: true,
	}
	if d.Setting != nil {
		pol.MaxBytes = int64(settingInt(d.Setting.Get(ctx, "permissions", "attachment", "image_max_mb", int64(5)), 5)) << 20
		pol.Width = settingInt(d.Setting.Get(ctx, "permissions", "attachment", "cover_width", int64(600)), 600)
		pol.Height = settingInt(d.Setting.Get(ctx, "permissions", "attachment", "cover_height", int64(800)), 800)
		pol.Compress, _ = d.Setting.Get(ctx, "permissions", "attachment", "image_compress", true).(bool)
		if raw, ok := d.Setting.Get(ctx, "permissions", "attachment", "allowed_ext", defaultAllowedExt).(string); ok {
			if set := splitExtSet(raw); len(set) > 0 {
				pol.Allowed = set
			}
		}
	}
	if pol.MaxBytes <= 0 {
		pol.MaxBytes = 5 << 20
	}
	// schema 允许 300–4096 / 100–2048；越界值按边界夹紧，避免一张 8px 的封面。
	if pol.Width < 300 {
		pol.Width = 300
	}
	if pol.Width > 4096 {
		pol.Width = 4096
	}
	if pol.Height < 100 {
		pol.Height = 100
	}
	if pol.Height > 2048 {
		pol.Height = 2048
	}
	return pol
}

// AdminUploadNovelCover 后台上传作品封面。
//
// POST /api/v1/admin/novel/books/:id/cover  multipart form，字段名 file。
func (d *Deps) AdminUploadNovelCover(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	book, err := d.Novel.GetBook(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.storeBookCover(c, book, middleware.UserID(c))
}

// AdminClearNovelCover 后台移除作品封面。
//
// DELETE /api/v1/admin/novel/books/:id/cover
func (d *Deps) AdminClearNovelCover(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	d.clearBookCover(c, id, middleware.UserID(c))
}

// StudioUploadCover 作者上传自己作品的封面。
//
// POST /api/v1/user/studio/books/:id/cover  multipart form，字段名 file。
func (d *Deps) StudioUploadCover(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	d.storeBookCover(c, book, uid)
}

// StudioClearCover 作者移除自己作品的封面。
//
// DELETE /api/v1/user/studio/books/:id/cover
func (d *Deps) StudioClearCover(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	d.clearBookCover(c, book.ID, uid)
}

// clearBookCover 把 cover_url 置空。附件本身保留：media_attachments 可能被
// 别处引用，误删的代价远大于留一点垃圾文件（与头像同策略）。
func (d *Deps) clearBookCover(c *gin.Context, bookID, actorID int64) {
	empty := ""
	if _, err := d.Novel.PatchBook(c.Request.Context(), bookID, actorID,
		novel.BookPatch{CoverURL: &empty}); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.book.cover.clear", "novel_book", idString(bookID), nil)
	httpx.OK(c, gin.H{"cleared": true, "cover_url": ""}, "封面已移除")
}

// storeBookCover 解码 → 按比例裁剪 → 落公开存储 → 登记附件 → 回写作品。
func (d *Deps) storeBookCover(c *gin.Context, book *novel.NovelBook, actorID int64) {
	pol := d.coverUploadPolicy(c.Request.Context())
	// 先卡请求体上限，避免超大文件先落盘再被拒。
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, pol.MaxBytes+(1<<20))

	fileHeader, err := c.FormFile("file")
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("missing_file", "请选择要上传的封面"))
		return
	}
	if fileHeader.Size > pol.MaxBytes {
		httpx.Fail(c, httpx.BadRequest("file_too_large",
			fmt.Sprintf("图片不能超过 %d MB", pol.MaxBytes>>20)))
		return
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(fileHeader.Filename), "."))
	if ext == "" || !pol.Allowed[ext] {
		httpx.Fail(c, httpx.BadRequest("invalid_extension", "不支持的图片格式"))
		return
	}

	file, err := fileHeader.Open()
	if err != nil {
		httpx.Fail(c, httpx.Internal("读取上传文件失败"))
		return
	}
	defer file.Close()

	img, _, derr := imageproc.Decode(file)
	if derr != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_image", "图片无法解析，请上传 JPG 或 PNG"))
		return
	}
	fit := imageproc.FitCover(img, pol.Width, pol.Height)

	var buf bytes.Buffer
	mime, suffix := "image/jpeg", ".jpg"
	if pol.Compress {
		err = imageproc.EncodeJPEG(&buf, fit, 82)
	} else {
		mime, suffix = "image/png", ".png"
		err = imageproc.EncodePNG(&buf, fit)
	}
	if err != nil {
		httpx.Fail(c, httpx.Internal("图片处理失败，请稍后重试"))
		return
	}

	drv, prefix := d.publicStorage()
	if drv == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "storage_unavailable", "存储未配置，暂时无法上传封面", nil))
		return
	}

	ctx := c.Request.Context()
	key := storage.NewPublicKey("covers", suffix)
	if err := drv.Put(ctx, key, bytes.NewReader(buf.Bytes()), int64(buf.Len()), mime); err != nil {
		if d.Log != nil {
			d.Log.Error("封面写入存储失败", "book_id", book.ID, "err", err)
		}
		httpx.Fail(c, httpx.Internal("封面保存失败，请稍后重试"))
		return
	}

	var attachmentID int64
	if err := d.DB.WithContext(ctx).Raw(`
		INSERT INTO media_attachments
			(owner_id, storage_driver, storage_key, file_name, mime, size_bytes, width, height, visibility, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'public', 'ready')
		RETURNING id`,
		book.AuthorID, drv.Name(), key, clipName(fileHeader.Filename), mime,
		buf.Len(), fit.Bounds().Dx(), fit.Bounds().Dy(),
	).Row().Scan(&attachmentID); err != nil {
		if d.Log != nil {
			d.Log.Error("封面附件登记失败", "book_id", book.ID, "err", err)
		}
		httpx.Fail(c, httpx.Internal("封面保存失败，请稍后重试"))
		return
	}

	url := publicURL(prefix, key)
	if _, err := d.Novel.PatchBook(ctx, book.ID, actorID,
		novel.BookPatch{CoverURL: &url}); err != nil {
		httpx.Fail(c, err)
		return
	}

	d.audit(c, "novel.book.cover", "novel_book", idString(book.ID),
		map[string]any{"attachment_id": attachmentID})
	httpx.OK(c, gin.H{
		"attachment_id": attachmentID,
		"cover_url":     url,
	}, "封面已更新")
}
