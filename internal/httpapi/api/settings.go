package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/schema"
	"git.orabit.net/orabit/oranovel-api/internal/tts"
)

// SchemaDomain 返回某域完整 schema（含全部 section）。
func (d *Deps) SchemaDomain(c *gin.Context) {
	domain := c.Param("domain")
	dmn, ok := d.Schema.Domain(domain)
	if !ok {
		httpx.Fail(c, httpx.NotFound("设置域不存在"))
		return
	}
	httpx.OK(c, gin.H{"schema": dmn}, "")
}

// GetSection 返回某节当前值与 schema。
func (d *Deps) GetSection(c *gin.Context) {
	domain, section := c.Param("domain"), c.Param("section")
	data, sec, err := d.Setting.Section(c.Request.Context(), domain, section, true)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"data":   data,
		"schema": sectionEnvelope(domain, sec),
		"payload": gin.H{
			"domain":  domain,
			"section": section,
			"version": sec.Version,
		},
	}, "")
}

// SaveSection 保存某节。
func (d *Deps) SaveSection(c *gin.Context) {
	domain, section := c.Param("domain"), c.Param("section")
	var body struct {
		Data         map[string]any `json:"data"`
		ClearSecrets []string       `json:"__clear_secrets"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Data == nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	values, err := d.Setting.SaveSection(c.Request.Context(), domain, section, body.Data, body.ClearSecrets, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	// 写入后重新做一次掩码返回，避免把明文秘密回传给前端。
	masked := map[string]any{}
	for k, v := range values {
		masked[k] = v
	}
	if sec, ok := d.Schema.Section(domain, section); ok {
		for _, f := range sec.Fields() {
			if f.Secret {
				if s, ok := masked[f.Key].(string); ok && s != "" {
					masked[f.Key] = "***"
				}
			}
		}
	}
	// 听书配置改完立即重建驱动：关闭开关或换供应商都不需要重启进程。
	// 重建失败时保留上一份可用驱动，并如实告诉调用方。
	if domain == "global" && section == "tts" && d.TTSResolver != nil {
		if err := d.TTSResolver.Reload(); err != nil {
			httpx.OK(c, gin.H{"data": masked, "tts_error": err.Error()},
				"设置已保存，但听书驱动重建失败，仍在使用旧配置")
			return
		}
		httpx.OK(c, gin.H{"data": masked, "tts_reloaded": true}, "设置已保存，听书驱动已重建")
		return
	}
	// 存储配置改完立即重建驱动：不重启进程也能让新端点/桶生效。
	// 重建失败时保留上一组驱动，并如实告诉调用方。
	if domain == "global" && section == "storage" && d.StorageResolver != nil {
		if err := d.StorageResolver.Reload(); err != nil {
			httpx.OK(c, gin.H{"data": masked, "storage_error": err.Error()},
				"设置已保存，但存储驱动重建失败，仍在使用旧配置")
			return
		}
		httpx.OK(c, gin.H{"data": masked, "storage_reloaded": true}, "设置已保存，存储驱动已重建")
		return
	}
	httpx.OK(c, gin.H{"data": masked}, "设置已保存")
}

// PreviewTTS 用表单草稿合成一句试听音频，不落库、不影响正在使用的驱动。
//
// 音色、模型这类取值由服务商决定，填错只有真正合成才会暴露；让管理员在保存前
// 先听一句，比等到作者点「生成听书」失败再排查便宜得多。
func (d *Deps) PreviewTTS(c *gin.Context) {
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Data == nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	ctx := c.Request.Context()
	cfg := d.draftTTSConfig(ctx, body.Data)
	if !cfg.Enabled {
		httpx.Fail(c, httpx.BadRequest("tts_disabled", "请先启用听书，再试听"))
		return
	}
	drv, err := tts.Open(cfg)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("tts_invalid_config", err.Error()))
		return
	}
	if drv == nil {
		httpx.Fail(c, httpx.BadRequest("tts_disabled", "听书未启用"))
		return
	}
	// 试听只合成一句话，给一个比章节合成更短的超时。
	synCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	res, err := drv.Synthesize(synCtx, contract.TTSInput{
		Text:   "这是一段听书试听，用来确认服务地址、模型与音色是否配置正确。",
		Speed:  1000,
		Format: "mp3",
	})
	if err != nil {
		httpx.Fail(c, httpx.New(http.StatusBadGateway, "tts_preview_failed",
			"试听失败："+clipRunes(err.Error(), 300), nil))
		return
	}
	if len(res.Audio) == 0 {
		httpx.Fail(c, httpx.New(http.StatusBadGateway, "tts_preview_failed", "试听失败：服务商返回空音频", nil))
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "audio/mpeg", res.Audio)
}

// PreviewTTSVoices 读取服务商的官方音色目录，供后台直接选择。
func (d *Deps) PreviewTTSVoices(c *gin.Context) {
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Data == nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	ctx := c.Request.Context()
	cfg := d.draftTTSConfig(ctx, body.Data)
	if !cfg.Enabled {
		httpx.Fail(c, httpx.BadRequest("tts_disabled", "请先启用听书，再获取音色"))
		return
	}
	catalog, err := tts.ListSystemVoices(ctx, cfg)
	if err != nil {
		if errors.Is(err, tts.ErrVoiceCatalogUnsupported) {
			httpx.OK(c, gin.H{
				"supported": false,
				"hint":      tts.VoiceHint(cfg),
			}, "")
			return
		}
		httpx.Fail(c, httpx.New(http.StatusBadGateway, "tts_voices_failed",
			"读取官方音色失败："+clipRunes(err.Error(), 300), nil))
		return
	}
	httpx.OK(c, gin.H{
		"supported": true,
		"source":    catalog.Source,
		"label":     catalog.Label,
		"items":     catalog.Items,
	}, "")
}

// draftTTSConfig 解析表单草稿；掩码或空值的秘密字段沿用已保存的 Key。
func (d *Deps) draftTTSConfig(ctx context.Context, data map[string]any) tts.Config {
	saved := func(key string) any { return d.Setting.Get(ctx, "global", "tts", key, nil) }
	get := func(key string) any {
		v, ok := data[key]
		if !ok || v == nil {
			return saved(key)
		}
		if s, ok := v.(string); ok && (s == "" || s == "***") {
			return saved(key)
		}
		return v
	}
	return tts.ConfigFromValues(get)
}

// clipRunes 截断服务商错误，避免把整段 HTML 错误页塞进提示。
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// ResetDomain 把某域恢复为默认值（删除存储行）。
func (d *Deps) ResetDomain(c *gin.Context) {
	domain := c.Param("domain")
	if _, ok := d.Schema.Domain(domain); !ok {
		httpx.Fail(c, httpx.NotFound("设置域不存在"))
		return
	}
	if err := d.DB.WithContext(c.Request.Context()).Exec("DELETE FROM settings WHERE domain = ?", domain).Error; err != nil {
		httpx.Fail(c, err)
		return
	}
	d.Setting.InvalidateCtx(c.Request.Context())
	httpx.OK(c, nil, "已恢复默认")
}

// sectionEnvelope 把单个 section 包装成前端渲染所需的形状。
//
// 前端 SchemaPage 直接消费 schema.groups（分组数组），因此这里扁平输出，
// 不再套一层按 key 索引的 sections map。
func sectionEnvelope(domain string, sec *schema.Section) gin.H {
	if sec == nil {
		return gin.H{"domain": domain, "title": "", "version": "", "groups": []schema.Group{}}
	}
	return gin.H{
		"domain":  domain,
		"title":   sec.Title,
		"version": sec.Version,
		"groups":  sec.Groups,
	}
}

// CapabilitiesGet 返回能力矩阵。
func (d *Deps) CapabilitiesGet(c *gin.Context) {
	caps, err := d.Setting.DomainValues(c.Request.Context(), "permissions")
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	stored := caps["capabilities"]
	matrix := resolveCapabilities(stored)
	httpx.OK(c, gin.H{
		"definitions": capDefinitions(),
		"columns":     capColumns,
		"user_caps":   matrix,
		"groups":      capGroups(matrix),
	}, "")
}

// CapabilitiesSave 保存能力矩阵。
func (d *Deps) CapabilitiesSave(c *gin.Context) {
	var body struct {
		UserCaps map[string]map[string]any `json:"user_caps"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.UserCaps == nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "无效的能力矩阵数据"))
		return
	}
	clean := cleanCapabilities(body.UserCaps)
	if _, err := d.Setting.SaveSection(c.Request.Context(), "permissions", "capabilities",
		map[string]any{"user_caps": clean}, nil, middleware.UserID(c)); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"user_caps": clean}, "能力矩阵已保存")
}
