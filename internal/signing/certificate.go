package signing

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CertificatePDF 生成合同的签署凭证 PDF。
//
// 内容取自合同行、模板快照标题、双方签署留痕与事件流；不包含收款账户等
// terms_json 明细——凭证用于举证「双方签了哪一版、什么时候签的」，
// 不是结算单据。
//
// 鉴权由调用方负责：作者侧先校验归属，管理端走 contract.view。
func (s *Service) CertificatePDF(ctx context.Context, contractID int64) ([]byte, error) {
	detail, err := s.GetAdminDetail(ctx, contractID)
	if err != nil {
		return nil, err
	}
	return RenderCertificatePDF(detail), nil
}

const (
	certPageWidth  = 595.0 // A4 纵向，单位 pt
	certPageHeight = 842.0
	certMargin     = 50.0
)

// certLine 是凭证里的一行文字。size 为字号，gap 为段前额外间距。
type certLine struct {
	text string
	size float64
	gap  float64
}

// RenderCertificatePDF 把合同详情渲染成 PDF 字节。
//
// 使用 PDF 标准 CJK 字体 STSong-Light + UniGB-UCS2-H：不内嵌字体，
// 阅读器按标准字体集渲染，生成的文件只有几 KB，也不需要引入第三方依赖。
func RenderCertificatePDF(d *AdminDetail) []byte {
	if d == nil {
		return nil
	}
	pages := paginateCertLines(certificateLines(d))
	return assembleCertificatePDF(pages)
}

// certificateLines 组织凭证正文。所有内容单行传入，换行由排版层处理。
func certificateLines(d *AdminDetail) []certLine {
	c := &d.Contract
	out := []certLine{
		{text: "作品签约签署凭证", size: 16},
		{text: "本凭证由平台系统根据合同签署记录自动生成，用于证明双方就下列合同条款完成电子签署的事实。", size: 9, gap: 6},
		{text: "一、合同信息", size: 12, gap: 14},
		{text: "合同编号：" + c.ContractUUID, size: 10},
		{text: "合同状态：" + statusLabel(c.Status), size: 10},
		{text: fmt.Sprintf("合同模板：%s（第 %d 版）", d.TemplateTitle, c.TemplateVersion), size: 10},
		{text: fmt.Sprintf("签约作者：%s（用户 #%d）", d.AuthorName, c.AuthorID), size: 10},
		{text: "授权形式：" + yesNo(c.Exclusive, "独家授权", "非独家授权"), size: 10},
		{text: "分成比例：" + basisPointsText(c.RevenueShareBP), size: 10},
		{text: "结算周期：" + settlementCycleText(c.SettlementCycle), size: 10},
		{text: "保底稿酬：" + minorMoneyText(c.MinGuaranteeMinor), size: 10},
		{text: "条款哈希：" + c.BodyHash, size: 10},
		{text: "二、关键时间", size: 12, gap: 14},
		{text: "申请时间：" + certTime(c.AppliedAt), size: 10},
		{text: "审核时间：" + certTime(c.ReviewedAt), size: 10},
		{text: "生效时间：" + certTime(c.EffectiveAt), size: 10},
		{text: "到期时间：" + certTime(c.ExpiresAt), size: 10},
		{text: "终止时间：" + certTime(c.TerminatedAt), size: 10},
	}
	if c.ReviewNote != "" {
		out = append(out, certLine{text: "审核备注：" + c.ReviewNote, size: 10})
	}
	if c.TerminateReason != "" {
		out = append(out, certLine{text: "解约原因：" + c.TerminateReason, size: 10})
	}

	out = append(out, certLine{text: "三、签署留痕", size: 12, gap: 14})
	if len(d.Signatures) == 0 {
		out = append(out, certLine{text: "暂无签署记录。", size: 10})
	}
	authorHash, platformHash := "", ""
	for _, sig := range d.Signatures {
		switch sig.SignerRole {
		case SignerRoleAuthor:
			authorHash = sig.BodyHash
		case SignerRolePlatform:
			platformHash = sig.BodyHash
		}
		out = append(out,
			certLine{text: fmt.Sprintf("%s签署：%s · %s", signerRoleText(sig.SignerRole),
				signMethodText(sig.Method), certTime(&sig.SignedAt)), size: 10, gap: 4},
			certLine{text: "签署正文哈希：" + sig.BodyHash, size: 10},
		)
		if sig.IP != nil && *sig.IP != "" {
			out = append(out, certLine{text: "来源 IP：" + *sig.IP, size: 10})
		}
		if sig.UA != "" {
			out = append(out, certLine{text: "设备标识：" + sig.UA, size: 9})
		}
	}
	if authorHash != "" && platformHash != "" {
		verdict := "不一致，请立即核查"
		if authorHash == platformHash {
			verdict = "一致"
		}
		out = append(out, certLine{
			text: fmt.Sprintf("双方签署正文哈希比对结果：%s。", verdict), size: 10, gap: 6,
		})
	}

	out = append(out, certLine{text: "四、合同事件流", size: 12, gap: 14})
	if len(d.Events) == 0 {
		out = append(out, certLine{text: "暂无事件记录。", size: 10})
	}
	for _, event := range d.Events {
		text := fmt.Sprintf("%s · %s", certTime(&event.CreatedAt), contractEventText(event.Event))
		if event.Note != "" {
			text += " · " + event.Note
		}
		out = append(out, certLine{text: text, size: 9, gap: 2})
	}

	out = append(out,
		certLine{text: "本凭证由系统自动生成，签署记录不可修改、不可删除。", size: 9, gap: 14},
		certLine{text: "生成时间：" + time.Now().UTC().Format("2006-01-02 15:04:05") + "（UTC）", size: 9},
	)
	return out
}

// certificateSegments 把带段前间距的行按可用宽度折行，段前间距只保留在首行。
func certificateSegments(lines []certLine) []certLine {
	usable := certPageWidth - 2*certMargin
	out := make([]certLine, 0, len(lines))
	for _, ln := range lines {
		wrapped := wrapCertLine(ln.text, ln.size, usable)
		for i, part := range wrapped {
			gap := 0.0
			if i == 0 {
				gap = ln.gap
			}
			out = append(out, certLine{text: part, size: ln.size, gap: gap})
		}
	}
	return out
}

// paginateCertLines 按行高切页，返回每页的行集合。
func paginateCertLines(lines []certLine) [][]certLine {
	segments := certificateSegments(lines)
	pages := make([][]certLine, 0, 2)
	current := make([]certLine, 0, 40)
	y := certPageHeight - certMargin
	for _, ln := range segments {
		need := ln.size * 1.5
		if len(current) > 0 {
			need += ln.gap
		}
		if y-need < certMargin && len(current) > 0 {
			pages = append(pages, current)
			current = make([]certLine, 0, 40)
			y = certPageHeight - certMargin
			need = ln.size * 1.5
		}
		current = append(current, ln)
		y -= need
	}
	if len(current) > 0 {
		pages = append(pages, current)
	}
	if len(pages) == 0 {
		pages = append(pages, []certLine{})
	}
	return pages
}

// certPageContent 生成一页的内容流。坐标系与 paginateCertLines 的递减规则一致。
func certPageContent(lines []certLine) string {
	var b strings.Builder
	b.WriteString("BT\n")
	y := certPageHeight - certMargin
	for i, ln := range lines {
		gap := 0.0
		if i > 0 {
			gap = ln.gap
		}
		y -= gap + ln.size*1.5
		b.WriteString("/F1 ")
		b.WriteString(strconv.FormatFloat(ln.size, 'f', 2, 64))
		b.WriteString(" Tf 1 0 0 1 ")
		b.WriteString(strconv.FormatFloat(certMargin, 'f', 2, 64))
		b.WriteString(" ")
		b.WriteString(strconv.FormatFloat(y, 'f', 2, 64))
		b.WriteString(" Tm <")
		b.WriteString(certHexUTF16(ln.text))
		b.WriteString("> Tj\n")
	}
	b.WriteString("ET")
	return b.String()
}

// assembleCertificatePDF 组装 PDF 对象、xref 与 trailer。
func assembleCertificatePDF(pages [][]certLine) []byte {
	n := len(pages)
	pageObj := func(i int) int { return 3 + i }
	contentObj := func(i int) int { return 3 + n + i }
	fontObj := 3 + 2*n
	cidFontObj := fontObj + 1
	descObj := fontObj + 2
	total := descObj

	objs := make([]string, total+1)

	var kids strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			kids.WriteString(" ")
		}
		kids.WriteString(strconv.Itoa(pageObj(i)))
		kids.WriteString(" 0 R")
	}
	objs[1] = "<< /Type /Catalog /Pages 2 0 R >>"
	objs[2] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", kids.String(), n)

	for i := 0; i < n; i++ {
		objs[pageObj(i)] = fmt.Sprintf(
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f] /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>",
			certPageWidth, certPageHeight, fontObj, contentObj(i))
		stream := certPageContent(pages[i])
		objs[contentObj(i)] = fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream)
	}

	objs[fontObj] = fmt.Sprintf(
		"<< /Type /Font /Subtype /Type0 /BaseFont /STSong-Light /Encoding /UniGB-UCS2-H /DescendantFonts [%d 0 R] >>",
		cidFontObj)
	objs[cidFontObj] = fmt.Sprintf(
		"<< /Type /Font /Subtype /CIDFontType0 /BaseFont /STSong-Light /CIDSystemInfo << /Registry (Adobe) /Ordering (GB1) /Supplement 2 >> /FontDescriptor %d 0 R /DW 1000 >>",
		descObj)
	objs[descObj] = "<< /Type /FontDescriptor /FontName /STSong-Light /Flags 6 /FontBBox [-25 -254 1000 880] /ItalicAngle 0 /Ascent 880 /Descent -120 /CapHeight 880 /StemV 93 >>"

	var buf bytes.Buffer
	// 第二行是 PDF 规范的二进制标记，提醒传输工具不要做文本转换。
	buf.WriteString("%PDF-1.4\n%\xE2\xE3\xCF\xD3\n")
	offsets := make([]int, total+1)
	for i := 1; i <= total; i++ {
		offsets[i] = buf.Len()
		buf.WriteString(strconv.Itoa(i))
		buf.WriteString(" 0 obj\n")
		buf.WriteString(objs[i])
		buf.WriteString("\nendobj\n")
	}
	xrefStart := buf.Len()
	buf.WriteString("xref\n0 ")
	buf.WriteString(strconv.Itoa(total + 1))
	buf.WriteString("\n0000000000 65535 f \n")
	for i := 1; i <= total; i++ {
		buf.WriteString(fmt.Sprintf("%010d 00000 n \n", offsets[i]))
	}
	buf.WriteString("trailer\n<< /Size ")
	buf.WriteString(strconv.Itoa(total + 1))
	buf.WriteString(" /Root 1 0 R >>\nstartxref\n")
	buf.WriteString(strconv.Itoa(xrefStart))
	buf.WriteString("\n%%EOF\n")
	return buf.Bytes()
}

// wrapCertLine 按估算字宽折行。
//
// 字体不带 /W 宽度表，所有字形都按 /DW 1000 即 1 em 渲染，因此这里对
// 中英文一律按 1 em 估算——宁可早换行，也不能把长哈希与 UA 顶出右边距。
func wrapCertLine(text string, size, maxWidth float64) []string {
	if text == "" {
		return []string{""}
	}
	var out []string
	var current []rune
	width := 0.0
	flush := func() {
		out = append(out, string(current))
		current = current[:0]
		width = 0
	}
	for _, r := range text {
		if width+size > maxWidth && len(current) > 0 {
			flush()
		}
		current = append(current, r)
		width += size
	}
	if len(current) > 0 {
		flush()
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

// certHexUTF16 把文本转成 UCS-2 十六进制串（UniGB-UCS2-H 的编码格式）。
//
// 超出基本平面的字符（emoji 等）在标准 CJK 字体里没有字形，替换成问号，
// 避免输出半个代理对把整行文本弄坏。
func certHexUTF16(s string) string {
	var b strings.Builder
	b.Grow(len(s) * 4)
	for _, r := range s {
		if r < 0x20 || r > 0xFFFF {
			r = '?'
		}
		b.WriteString(fmt.Sprintf("%04X", r))
	}
	return b.String()
}

func certTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "—"
	}
	return t.UTC().Format("2006-01-02 15:04:05") + "（UTC）"
}

func yesNo(flag bool, yes, no string) string {
	if flag {
		return yes
	}
	return no
}

// basisPointsText 把万分比转成百分比，与前端 shareText 口径一致。
func basisPointsText(bp int) string {
	if bp <= 0 {
		return "—"
	}
	percent := float64(bp) / 100
	return strconv.FormatFloat(percent, 'f', -1, 64) + "%"
}

func minorMoneyText(minor int64) string {
	if minor <= 0 {
		return "无"
	}
	return fmt.Sprintf("¥%.2f", float64(minor)/100)
}

func settlementCycleText(v string) string {
	switch v {
	case "monthly":
		return "按月结算"
	case "quarterly":
		return "按季结算"
	case "yearly":
		return "按年结算"
	}
	return v
}

func signerRoleText(v string) string {
	if v == SignerRolePlatform {
		return "平台"
	}
	return "作者"
}

func signMethodText(v string) string {
	switch v {
	case SignMethodSmsOTP:
		return "短信验证码"
	case SignMethodEmailOTP:
		return "邮箱验证码"
	case SignMethodPassword:
		return "后台签署"
	case SignMethodUpload:
		return "上传签署件"
	}
	return v
}

func contractEventText(v string) string {
	switch v {
	case "submitted":
		return "提交申请"
	case "withdrawn":
		return "撤回申请"
	case "approved":
		return "审核通过"
	case "rejected":
		return "审核驳回"
	case "signed":
		return "作者签署"
	case "activated":
		return "平台签署并生效"
	case "terminate_requested":
		return "申请解约"
	case "terminated":
		return "合同终止"
	case "terminate_rejected":
		return "解约驳回"
	case "expired":
		return "合同到期"
	case "expiry_reminder":
		return "到期提醒"
	}
	return v
}
