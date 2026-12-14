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
	"git.orabit.net/orabit/oranovel-api/internal/storage"
)

// 头像上传与解析。
//
// 用户头像存的是 media_attachments 的 id（users.avatar_attachment），不存 URL：
// 换存储驱动（本地 → 对象存储 / CDN）时只有解析逻辑变，库里那一列不动。
// 所有对外用户视图都补一个 avatar_url，前端只认这个字段。
//
// 上传链路受后台设置驱动：图片上限、允许的扩展名、头像尺寸、是否压缩
// （permissions/attachment），用户能否自助改头像（users/features.allow_avatar）。

// avatarPolicy 是一次上传的行为参数，全部来自后台设置。
type avatarPolicy struct {
	MaxBytes int64
	Allowed  map[string]bool
	Size     int
	Compress bool
	// Enabled 表示是否允许用户自助修改头像；后台代传不检查。
	Enabled bool
}

// defaultAllowedExt 是没配置时的兜底：只放标准库能解码、且确实是头像的格式。
const defaultAllowedExt = "jpg,jpeg,png,gif"

func splitExtSet(raw string) map[string]bool {
	set := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		ext := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(part, ".")))
		if ext != "" {
			set[ext] = true
		}
	}
	return set
}

// avatarUploadPolicy 读当前上传策略。设置缺失时用与 schema 默认值一致的口径。
func (d *Deps) avatarUploadPolicy(ctx context.Context) avatarPolicy {
	pol := avatarPolicy{
		MaxBytes: 5 << 20,
		Allowed:  splitExtSet(defaultAllowedExt),
		Size:     200,
		Compress: true,
		Enabled:  true,
	}
	if d.Setting != nil {
		pol.MaxBytes = int64(settingInt(d.Setting.Get(ctx, "permissions", "attachment", "image_max_mb", int64(5)), 5)) << 20
		pol.Size = settingInt(d.Setting.Get(ctx, "permissions", "attachment", "avatar_size", int64(200)), 200)
		pol.Compress, _ = d.Setting.Get(ctx, "permissions", "attachment", "image_compress", true).(bool)
		pol.Enabled, _ = d.Setting.Get(ctx, "users", "features", "allow_avatar", true).(bool)
		if raw, ok := d.Setting.Get(ctx, "permissions", "attachment", "allowed_ext", defaultAllowedExt).(string); ok {
			if set := splitExtSet(raw); len(set) > 0 {
				pol.Allowed = set
			}
		}
	}
	if pol.MaxBytes <= 0 {
		pol.MaxBytes = 5 << 20
	}
	// schema 允许 64–1024；越界值按边界夹紧，避免一张 8px 或 4000px 的头像。
	if pol.Size < 64 {
		pol.Size = 64
	}
	if pol.Size > 1024 {
		pol.Size = 1024
	}
	return pol
}

// publicStorage 返回公开存储驱动与访问前缀（/uploads 或 CDN 域名）。
// 未装配存储时返回 nil，调用方据此降级为「暂不可上传」。
func (d *Deps) publicStorage() (storage.Driver, string) {
	if d.StorageResolver != nil {
		if drv, prefix := d.StorageResolver.Public(); drv != nil {
			return drv, prefix
		}
	}
	return nil, ""
}

// publicURL 把存储 key 拼成可直链访问的地址。
func publicURL(prefix, key string) string {
	if prefix == "" || key == "" {
		return ""
	}
	return strings.TrimRight(prefix, "/") + "/" + strings.TrimLeft(key, "/")
}

// avatarURLs 批量把头像附件 id 解析成公开地址。
//
// 列表页一次渲染几十个用户，逐个查库会把一次请求放大成几十次，所以永远走
// 这一条 IN 查询；单条解析也复用它。
func (d *Deps) avatarURLs(ctx context.Context, ids ...int64) map[int64]string {
	out := make(map[int64]string, len(ids))
	if d.DB == nil {
		return out
	}
	want := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			want = append(want, id)
		}
	}
	if len(want) == 0 {
		return out
	}
	var rows []struct {
		ID         int64  `gorm:"column:id"`
		StorageKey string `gorm:"column:storage_key"`
	}
	if err := d.DB.WithContext(ctx).Raw(
		`SELECT id, storage_key FROM media_attachments
		 WHERE id IN ? AND status = 'ready' AND visibility = 'public'`, want).Scan(&rows).Error; err != nil {
		return out
	}
	_, prefix := d.publicStorage()
	for _, row := range rows {
		if url := publicURL(prefix, row.StorageKey); url != "" {
			out[row.ID] = url
		}
	}
	return out
}

// AvatarURL 解析单个头像附件 id；0 或查不到时返回空串。
//
// 导出是因为 public 包（读者侧登录/资料接口）也要给同一份视图补这个字段。
func (d *Deps) AvatarURL(ctx context.Context, id int64) string {
	return d.avatarURLs(ctx, id)[id]
}

// UploadMyAvatar 读者上传自己的头像。
//
// POST /api/v1/user/me/avatar  multipart form，字段名 file。
func (d *Deps) UploadMyAvatar(c *gin.Context) {
	pol := d.avatarUploadPolicy(c.Request.Context())
	if !pol.Enabled {
		httpx.Fail(c, httpx.Forbidden("avatar_disabled", "站点未开放修改头像"))
		return
	}
	d.storeAvatar(c, middleware.SessionUserID(c), pol)
}

// AdminUploadUserAvatar 后台为指定用户设置头像。
//
// POST /api/v1/admin/users/:id/avatar  multipart form，字段名 file。
// 不受 allow_avatar 开关限制：那是给用户自助改头像用的，运营替换违规头像
// 恰恰需要在开关关掉时也能做。
func (d *Deps) AdminUploadUserAvatar(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	if _, ok := d.requireUser(c, id); !ok {
		return
	}
	pol := d.avatarUploadPolicy(c.Request.Context())
	pol.Enabled = true
	d.storeAvatar(c, id, pol)
}

// ClearMyAvatar 清空当前用户的头像。
//
// DELETE /api/v1/user/me/avatar
func (d *Deps) ClearMyAvatar(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	if err := d.Users.SetAvatar(c.Request.Context(), uid, 0); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"cleared": true, "avatar_url": ""}, "头像已移除")
}

// AdminClearUserAvatar 后台清空指定用户的头像。
//
// DELETE /api/v1/admin/users/:id/avatar
func (d *Deps) AdminClearUserAvatar(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "用户 id 无效"))
		return
	}
	if _, ok := d.requireUser(c, id); !ok {
		return
	}
	if err := d.Users.SetAvatar(c.Request.Context(), id, 0); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "user.avatar.clear", "user", idString(id), nil)
	httpx.OK(c, gin.H{"cleared": true, "avatar_url": ""}, "头像已移除")
}

// clipName 把原始文件名裁到 file_name varchar(255) 装得下的长度。
// 文件名只用于后台排查，不参与定位对象，截断没有副作用。
func clipName(name string) string {
	runes := []rune(strings.TrimSpace(name))
	if len(runes) <= 120 {
		return string(runes)
	}
	return string(runes[:120])
}

// storeAvatar 解码 → 裁方 → 缩放 → 落公开存储 → 登记附件 → 绑到用户。
//
// 旧附件不删除：media_attachments 可能被别处引用，误删的代价远大于留一点
// 垃圾文件，清理交给周期任务。
func (d *Deps) storeAvatar(c *gin.Context, target int64, pol avatarPolicy) {
	// 先卡请求体上限，避免超大文件先落盘再被拒。
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, pol.MaxBytes+(1<<20))

	fileHeader, err := c.FormFile("file")
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("missing_file", "请选择要上传的图片"))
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
	fit := imageproc.FitSquare(img, pol.Size)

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
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "storage_unavailable", "存储未配置，暂时无法上传头像", nil))
		return
	}

	ctx := c.Request.Context()
	key := storage.NewPublicKey("avatars", suffix)
	if err := drv.Put(ctx, key, bytes.NewReader(buf.Bytes()), int64(buf.Len()), mime); err != nil {
		if d.Log != nil {
			d.Log.Error("头像写入存储失败", "user", target, "err", err)
		}
		httpx.Fail(c, httpx.Internal("头像保存失败，请稍后重试"))
		return
	}

	side := fit.Bounds().Dx()
	var attachmentID int64
	if err := d.DB.WithContext(ctx).Raw(`
		INSERT INTO media_attachments
			(owner_id, storage_driver, storage_key, file_name, mime, size_bytes, width, height, visibility, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'public', 'ready')
		RETURNING id`,
		target, drv.Name(), key, clipName(fileHeader.Filename), mime, buf.Len(), side, side,
	).Row().Scan(&attachmentID); err != nil {
		if d.Log != nil {
			d.Log.Error("头像附件登记失败", "user", target, "err", err)
		}
		httpx.Fail(c, httpx.Internal("头像保存失败，请稍后重试"))
		return
	}

	if err := d.Users.SetAvatar(ctx, target, attachmentID); err != nil {
		httpx.Fail(c, err)
		return
	}

	d.audit(c, "user.avatar", "user", idString(target), map[string]any{"attachment_id": attachmentID})
	httpx.OK(c, gin.H{
		"attachment_id": attachmentID,
		"avatar_url":    publicURL(prefix, key),
	}, "头像已更新")
}
