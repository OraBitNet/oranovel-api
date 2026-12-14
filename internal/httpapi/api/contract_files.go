// 合同归档相关的文件型接口：签署凭证 PDF 与合同归档 CSV。
//
// 这些端点返回的是附件而不是 JSON 信封：PDF/CSV 是给人和外部系统看的文件，
// 再包一层信封反而没法直接下载。错误仍走统一信封（JSON），调用方据
// Content-Type 区分。
package api

import (
	"bytes"
	"encoding/csv"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/signing"
)

// StudioContractCertificate 下载作者本人合同的签署凭证 PDF。
//
// GET /api/v1/user/studio/contracts/:id/certificate
//
// 归属校验与作者侧详情一致：不是本人的合同返回 403，不暴露编号是否存在。
func (d *Deps) StudioContractCertificate(c *gin.Context) {
	svc, uid, ok := d.requireContractStudio(c)
	if !ok {
		return
	}
	contractID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	contract, ok := d.ownContract(c, svc, contractID, uid)
	if !ok {
		return
	}
	pdf, err := svc.CertificatePDF(c.Request.Context(), contractID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	writeCertificatePDF(c, contract.ContractUUID, pdf)
}

// AdminContractCertificate 下载后台合同的签署凭证 PDF。
//
// GET /api/v1/admin/contracts/applications/:id/certificate
func (d *Deps) AdminContractCertificate(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	contractID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	row, err := svc.GetReviewRow(c.Request.Context(), contractID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	pdf, err := svc.CertificatePDF(c.Request.Context(), contractID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	writeCertificatePDF(c, row.ContractUUID, pdf)
}

// AdminExportContracts 导出合同归档 CSV。
//
// GET /api/v1/admin/contracts/export?status=&from=YYYY-MM-DD&to=YYYY-MM-DD
//
// from/to 按合同创建时间过滤，左闭右开（to 当天含全天）。
func (d *Deps) AdminExportContracts(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	status := strings.TrimSpace(c.Query("status"))
	if status != "" && !signing.ValidContractStatus(status) {
		httpx.Fail(c, httpx.BadRequest("invalid_status", "合同状态取值无效"))
		return
	}
	from, ok := parseDateQuery(c, "from")
	if !ok {
		return
	}
	to, ok := parseDateQuery(c, "to")
	if !ok {
		return
	}
	if from != nil && to != nil {
		if !to.After(*from) {
			httpx.Fail(c, httpx.BadRequest("invalid_range", "结束日期必须晚于开始日期"))
			return
		}
	}
	var toExclusive *time.Time
	if to != nil {
		end := to.AddDate(0, 0, 1)
		toExclusive = &end
	}

	rows, err := svc.ArchiveRows(c.Request.Context(), signing.ArchiveFilter{
		Status: status, From: from, To: toExclusive,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	payload, err := renderContractArchiveCSV(rows)
	if err != nil {
		httpx.Fail(c, err)
		return
	}

	d.auditEvent(c, AuditEvent{
		Action:     "contract.archive.export",
		TargetType: "author_contract",
		Payload: map[string]any{
			"status": status,
			"from":   queryOrEmpty(from),
			"to":     queryOrEmpty(to),
			"rows":   len(rows),
		},
	})

	filename := "contract-archive-" + time.Now().UTC().Format("20060102-150405") + ".csv"
	c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "text/csv; charset=utf-8", payload)
}

// renderContractArchiveCSV 生成带 UTF-8 BOM 的 CSV（Excel 直接打开不乱码）。
func renderContractArchiveCSV(rows []signing.ReviewRow) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("\uFEFF")

	w := csv.NewWriter(&buf)
	w.UseCRLF = true
	header := []string{
		"合同编号", "作者ID", "作者", "模板", "模板版本", "状态",
		"独家", "分成比例(%)", "结算周期", "保底稿酬(元)",
		"申请时间", "审核时间", "生效时间", "到期时间", "终止时间",
		"解约原因", "审核备注",
	}
	if err := w.Write(header); err != nil {
		return nil, err
	}
	for i := range rows {
		r := &rows[i]
		record := []string{
			r.ContractUUID,
			strconv.FormatInt(r.AuthorID, 10),
			r.AuthorName,
			r.TemplateTitle,
			strconv.Itoa(r.TemplateVersion),
			contractStatusLabel(r.Status),
			boolText(r.Exclusive),
			formatBasisPoints(r.RevenueShareBP),
			r.SettlementCycle,
			formatMinor(r.MinGuaranteeMinor),
			csvTime(r.AppliedAt),
			csvTime(r.ReviewedAt),
			csvTime(r.EffectiveAt),
			csvTime(r.ExpiresAt),
			csvTime(r.TerminatedAt),
			r.TerminateReason,
			r.ReviewNote,
		}
		if err := w.Write(record); err != nil {
			return nil, err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeCertificatePDF 写出附件响应。
func writeCertificatePDF(c *gin.Context, contractUUID string, pdf []byte) {
	if len(pdf) == 0 {
		httpx.Fail(c, httpx.NotFound("签署凭证暂不可用"))
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+certificateFileName(contractUUID)+`"`)
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "application/pdf", pdf)
}

// certificateFileName 只保留拉丁字母、数字与连字符，避免头部注入。
func certificateFileName(uuid string) string {
	uuid = strings.TrimSpace(uuid)
	var b strings.Builder
	for _, r := range uuid {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "contract.pdf"
	}
	return "contract-" + b.String() + ".pdf"
}

func formatBasisPoints(bp int) string {
	if bp <= 0 {
		return ""
	}
	return strconv.FormatFloat(float64(bp)/100, 'f', 2, 64)
}

func formatMinor(minor int64) string {
	return strconv.FormatFloat(float64(minor)/100, 'f', 2, 64)
}

func boolText(v bool) string {
	if v {
		return "是"
	}
	return "否"
}

func csvTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}

func queryOrEmpty(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format("2006-01-02")
}
