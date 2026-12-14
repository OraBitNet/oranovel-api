package signing

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 凭证 PDF 必须是结构完整的 PDF：文件头、xref 偏移、结束标记都要对得上。
// 这里不解析内容流，只验证「阅读器能不能打开」所依赖的结构。
func TestRenderCertificatePDFStructure(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	ip := "203.0.113.7"
	detail := sampleCertificateDetail(now, ip)

	pdf := RenderCertificatePDF(detail)
	if len(pdf) == 0 {
		t.Fatal("未生成 PDF 字节")
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF-1.4")) {
		t.Fatalf("PDF 头不正确: %q", pdf[:16])
	}
	text := string(pdf)
	if !strings.HasSuffix(strings.TrimSpace(text), "%%EOF") {
		t.Fatal("缺少 EOF 结束标记")
	}

	// startxref 指向的偏移必须正好是 xref 表。
	idx := strings.LastIndex(text, "startxref")
	if idx < 0 {
		t.Fatal("缺少 startxref")
	}
	rest := strings.TrimSpace(text[idx+len("startxref"):])
	line := strings.Fields(rest)[0]
	offset, err := strconv.Atoi(line)
	if err != nil {
		t.Fatalf("startxref 偏移不是整数: %q", line)
	}
	if offset <= 0 || offset >= len(pdf) {
		t.Fatalf("startxref 偏移越界: %d", offset)
	}
	if got := string(pdf[offset : offset+4]); got != "xref" {
		t.Fatalf("startxref 未指向 xref 表，实际为 %q", got)
	}

	// 每页内容流都要在对象表里出现。
	for _, marker := range []string{"/Type /Page ", "STSong-Light", "/Encoding /UniGB-UCS2-H"} {
		if !strings.Contains(text, marker) {
			t.Fatalf("PDF 缺少 %q", marker)
		}
	}
}

// 凭证正文必须能读到合同编号与双方签署哈希，否则举证价值为零。
func TestCertificateLinesContainEvidence(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	ip := "203.0.113.7"
	detail := sampleCertificateDetail(now, ip)

	var plain strings.Builder
	for _, ln := range certificateLines(detail) {
		plain.WriteString(ln.text)
		plain.WriteString("\n")
	}
	body := plain.String()
	for _, want := range []string{
		detail.Contract.ContractUUID,
		detail.AuthorName,
		detail.TemplateTitle,
		detail.Contract.BodyHash,
		"双方签署正文哈希比对结果：一致",
		"提交申请",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("凭证正文缺少 %q", want)
		}
	}
}

// 超长备注必须分页，不能整段挤在一页外面。
func TestRenderCertificatePDFPaginates(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	ip := "203.0.113.7"
	detail := sampleCertificateDetail(now, ip)
	detail.Events = append(detail.Events, ContractEvent{
		ID: 99, ContractID: detail.Contract.ID, Event: EventRejected,
		ActorRole: SignerRolePlatform, Note: strings.Repeat("审核备注", 400),
		CreatedAt: now,
	})

	pages := paginateCertLines(certificateLines(detail))
	if len(pages) < 2 {
		t.Fatalf("超长内容未分页，页数=%d", len(pages))
	}
	pdf := RenderCertificatePDF(detail)
	if !strings.Contains(string(pdf), "/Count "+strconv.Itoa(len(pages))) {
		t.Fatalf("PDF 页数与排版结果不一致，期望 %d 页", len(pages))
	}
}

func sampleCertificateDetail(now time.Time, ip string) *AdminDetail {
	effective := now
	expires := now.AddDate(1, 0, 0)
	hash := strings.Repeat("ab", 32)
	authorName := "张三"
	templateTitle := "作者主合同（标准版）"
	return &AdminDetail{
		Contract: AuthorContract{
			ID:              7,
			ContractUUID:    "11111111-2222-3333-4444-555555555555",
			AuthorID:        42,
			TemplateVersion: 3,
			BodyHash:        hash,
			Status:          ContractActive,
			Exclusive:       true,
			RevenueShareBP:  5500,
			SettlementCycle: "monthly",
			EffectiveAt:     &effective,
			ExpiresAt:       &expires,
			AppliedAt:       &now,
			ReviewedAt:      &now,
			CreatedAt:       now,
			UpdatedAt:       now,
		},
		AuthorName:    authorName,
		TemplateTitle: templateTitle,
		Signatures: []ContractSignature{
			{
				ID: 1, ContractID: 7, SignerID: 42, SignerRole: SignerRoleAuthor,
				Method: SignMethodSmsOTP, BodyHash: hash, IP: &ip, UA: "Mozilla/5.0",
				SignedAt: now,
			},
			{
				ID: 2, ContractID: 7, SignerID: 1, SignerRole: SignerRolePlatform,
				Method: SignMethodPassword, BodyHash: hash, IP: &ip, UA: "internal-console",
				SignedAt: now.Add(time.Minute),
			},
		},
		Events: []ContractEvent{
			{
				ID: 1, ContractID: 7, Event: EventSubmitted, ActorID: 42,
				ActorRole: SignerRoleAuthor, Note: "首次提交", CreatedAt: now,
			},
			{
				ID: 2, ContractID: 7, Event: EventActivated, ActorID: 1,
				ActorRole: SignerRolePlatform, Note: "平台完成签署", CreatedAt: now.Add(time.Minute),
			},
		},
	}
}
