package signing

import (
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 主合同状态表：合法边每一条都要能过，非法边一条都不能漏。
func TestCanTransitionContract(t *testing.T) {
	allowed := map[string][]string{
		ContractDraft:               {ContractPendingReview},
		ContractPendingReview:       {ContractRejected, ContractPendingSign},
		ContractRejected:            {ContractPendingReview},
		ContractPendingSign:         {ContractPendingPlatformSign, ContractRejected},
		ContractPendingPlatformSign: {ContractActive},
		ContractActive:              {ContractTerminating, ContractExpired},
		ContractTerminating:         {ContractTerminated, ContractActive},
		ContractTerminated:          {},
		ContractExpired:             {},
	}
	all := []string{
		ContractDraft, ContractPendingReview, ContractRejected, ContractPendingSign,
		ContractPendingPlatformSign, ContractActive, ContractTerminating,
		ContractTerminated, ContractExpired,
	}
	for from, nexts := range allowed {
		permitted := make(map[string]bool, len(nexts))
		for _, to := range nexts {
			permitted[to] = true
			if !CanTransitionContract(from, to) {
				t.Errorf("%s -> %s 应当允许", from, to)
			}
			if err := TransitionContract(from, to); err != nil {
				t.Errorf("%s -> %s 不应返回错误：%v", from, to, err)
			}
		}
		for _, to := range all {
			if permitted[to] {
				continue
			}
			if CanTransitionContract(from, to) {
				t.Errorf("%s -> %s 不应允许", from, to)
			}
		}
	}
}

func TestCanTransitionGrant(t *testing.T) {
	allowed := map[string][]string{
		GrantPending: {GrantActive, GrantRevoked},
		GrantActive:  {GrantRevoked, GrantExpired},
		GrantRevoked: {},
		GrantExpired: {},
	}
	all := []string{GrantPending, GrantActive, GrantRevoked, GrantExpired}
	for from, nexts := range allowed {
		permitted := make(map[string]bool, len(nexts))
		for _, to := range nexts {
			permitted[to] = true
			if !CanTransitionGrant(from, to) {
				t.Errorf("授权 %s -> %s 应当允许", from, to)
			}
			if err := TransitionGrant(from, to); err != nil {
				t.Errorf("授权 %s -> %s 不应返回错误：%v", from, to, err)
			}
		}
		for _, to := range all {
			if permitted[to] {
				continue
			}
			if CanTransitionGrant(from, to) {
				t.Errorf("授权 %s -> %s 不应允许", from, to)
			}
		}
	}
}

// 未知状态不能作为迁移起点或终点。
func TestTransitionUnknownStatus(t *testing.T) {
	if CanTransitionContract("", ContractPendingReview) {
		t.Fatal("空状态不应允许迁移")
	}
	if CanTransitionContract("bogus", ContractActive) {
		t.Fatal("未知状态不应允许迁移")
	}
	if CanTransitionGrant("active", "bogus") {
		t.Fatal("未知终态不应允许迁移")
	}
}

// 非法迁移必须带信封错误码，前端据此提示，不能是裸 error。
func TestTransitionConflictCode(t *testing.T) {
	err := TransitionContract(ContractDraft, ContractActive)
	if err == nil {
		t.Fatal("draft -> active 应当报错")
	}
	if ae := httpx.FromError(err); ae.Code != "contract_invalid_transition" {
		t.Fatalf("主合同非法迁移错误码 = %q，期望 contract_invalid_transition", ae.Code)
	}
	err = TransitionGrant(GrantRevoked, GrantActive)
	if err == nil {
		t.Fatal("revoked -> active 应当报错")
	}
	if ae := httpx.FromError(err); ae.Code != "grant_invalid_transition" {
		t.Fatalf("授权非法迁移错误码 = %q，期望 grant_invalid_transition", ae.Code)
	}
}

func TestValidContractStatus(t *testing.T) {
	for _, v := range []string{
		"", ContractDraft, ContractPendingReview, ContractRejected, ContractPendingSign,
		ContractPendingPlatformSign, ContractActive, ContractTerminating,
		ContractTerminated, ContractExpired,
	} {
		if !ValidContractStatus(v) {
			t.Errorf("ValidContractStatus(%q) = false", v)
		}
	}
	for _, v := range []string{"active ", "ACTIVE", "terminated_by_platform", "signed", GrantPending} {
		if ValidContractStatus(v) {
			t.Errorf("ValidContractStatus(%q) = true", v)
		}
	}
}

func TestValidGrantStatus(t *testing.T) {
	for _, v := range []string{"", GrantPending, GrantActive, GrantRevoked, GrantExpired} {
		if !ValidGrantStatus(v) {
			t.Errorf("ValidGrantStatus(%q) = false", v)
		}
	}
	for _, v := range []string{"suspended", "PENDING", "active "} {
		if ValidGrantStatus(v) {
			t.Errorf("ValidGrantStatus(%q) = true", v)
		}
	}
}

func TestValidTemplateKind(t *testing.T) {
	for _, v := range []string{TemplateKindAuthorMain, TemplateKindBookGrant} {
		if !ValidTemplateKind(v) {
			t.Errorf("ValidTemplateKind(%q) = false", v)
		}
	}
	// 空串不是合法类型：写模板时必须显式给。
	for _, v := range []string{"", "author", "book", "book_grant "} {
		if ValidTemplateKind(v) {
			t.Errorf("ValidTemplateKind(%q) = true", v)
		}
	}
}

func TestValidGrantScope(t *testing.T) {
	for _, v := range []string{GrantScopeExclusive, GrantScopeNonExclusive} {
		if !ValidGrantScope(v) {
			t.Errorf("ValidGrantScope(%q) = false", v)
		}
	}
	for _, v := range []string{"", "EXCLUSIVE", "non-exclusive", "shared"} {
		if ValidGrantScope(v) {
			t.Errorf("ValidGrantScope(%q) = true", v)
		}
	}
}

func TestValidSignMethod(t *testing.T) {
	for _, v := range []string{SignMethodSmsOTP, SignMethodEmailOTP, SignMethodPassword, SignMethodUpload} {
		if !ValidSignMethod(v) {
			t.Errorf("ValidSignMethod(%q) = false", v)
		}
	}
	for _, v := range []string{"", "sms", "wechat", "SMS_OTP"} {
		if ValidSignMethod(v) {
			t.Errorf("ValidSignMethod(%q) = true", v)
		}
	}
}

func TestHashBody(t *testing.T) {
	if got := hashBody(""); got != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Errorf("空正文哈希 = %q", got)
	}
	if hashBody("ab") == hashBody("ab ") {
		t.Error("正文不同时哈希应不同")
	}
}

func TestTermMonths(t *testing.T) {
	cases := []struct {
		terms []byte
		want  int
	}{
		{nil, defaultTermMonths},
		{[]byte(`{"term_months":12}`), 12},
		{[]byte(`{"term_months":0}`), defaultTermMonths},
		{[]byte(`{"term_months":-6}`), defaultTermMonths},
		{[]byte(`{"term_months":"x"}`), defaultTermMonths},
		{[]byte(`{`), defaultTermMonths},
	}
	for _, c := range cases {
		if got := termMonths(c.terms); got != c.want {
			t.Errorf("termMonths(%s) = %d，期望 %d", string(c.terms), got, c.want)
		}
	}
}

func TestValidApply(t *testing.T) {
	if err := validateApply(ApplyInput{TemplateID: 1, RevenueShareBP: 6000}); err != nil {
		t.Errorf("合法入参返回错误：%v", err)
	}
	for _, in := range []ApplyInput{
		{TemplateID: 0},
		{TemplateID: 1, RevenueShareBP: -1},
		{TemplateID: 1, RevenueShareBP: 10001},
		{TemplateID: 1, RevenueShareBP: 5000, MinGuaranteeMinor: -1},
		{TemplateID: 1, RevenueShareBP: 5000, TermsJSON: []byte(`{`)},
	} {
		if err := validateApply(in); err == nil {
			t.Errorf("非法入参 %+v 未返回错误", in)
		}
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := truncateRunes("签名", 5); got != "签名" {
		t.Errorf("未超长时被截断：%q", got)
	}
	if got := truncateRunes("签署合同", 2); got != "签署" {
		t.Errorf("按字符截断失败：%q", got)
	}
}
