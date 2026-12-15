package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/membership"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// decodeEnvelopeErrCode 解析失败信封里的机器可读错误码。
func decodeEnvelopeErrCode(t *testing.T, body []byte) (string, string) {
	t.Helper()
	var env struct {
		Success bool   `json:"success"`
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if env.Success {
		t.Fatal("期望失败信封，实际 success=true")
	}
	if env.Error == nil {
		t.Fatal("失败信封缺少 error 字段")
	}
	return env.Error.Code, env.Message
}

// TestCreateRechargeOrderPassesCouponCode 守住充值下单把 coupon_code 透传给
// 订单服务这一环。
//
// 用一个「未装配优惠券挂载点」的订单服务（discount == nil）：只要 handler
// 把非空 CouponCode 传进 payment.Create，就会在建单事务之前命中
// coupon_unavailable(503)。若 coupon_code 没有被透传，请求会走到真正的建单
// 路径（本用例没有数据库），结果不会是 503。因此「得到 coupon_unavailable」
// 就等价于券码被正确透传。
func TestCreateRechargeOrderPassesCouponCode(t *testing.T) {
	gin.SetMode(gin.TestMode)

	registry := payment.NewRegistry()
	registry.Register(payment.NewMockGateway(true))
	d := &Deps{
		Orders:   payment.NewService(payment.Options{}), // 无 discount 挂载点
		Gateways: registry,
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	body := `{"amount":"10.00","payment_method":"mock","coupon_code":"SAVE5"}`
	c.Request = httptest.NewRequest(http.MethodPost, "/me/recharge", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Idempotency-Key", "recharge-coupon-1")
	c.Set("session_user_id", int64(7))

	d.CreateRechargeOrder(c)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("券码透传后应命中 coupon_unavailable(503)，实际状态码 %d，响应 %s", w.Code, w.Body.String())
	}
	code, _ := decodeEnvelopeErrCode(t, w.Body.Bytes())
	if code != "coupon_unavailable" {
		t.Fatalf("期望 coupon_unavailable，实际 %q", code)
	}
}

// TestPurchaseVipRequestKeyFromIdempotencyHeader 守住会员购买的幂等键兜底：
// body 不带 request_key 时，PurchaseVip 应回退到 Idempotency-Key 请求头，
// 并以非空幂等键传给 Membership（否则网关建单与余额去重都会失效）。
//
// Membership 是具体类型 *membership.Service，内部建单依赖真实 DB，无法在纯
// 单测中注入桩；这里按 handler 的取值方式装配请求，直接验证其使用的
// vipRequestKey 解析结果，覆盖「body 缺省 + 头存在」这条兜底路径。
func TestPurchaseVipRequestKeyFromIdempotencyHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/me/vip/purchase",
		strings.NewReader(`{"plan_id":1,"payment_method":"mock"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Idempotency-Key", "vip-idem-1")

	var body struct {
		RequestKey string `json:"request_key"`
	}
	if err := json.NewDecoder(c.Request.Body).Decode(&body); err != nil {
		t.Fatalf("解析请求体失败: %v", err)
	}
	requestKey := vipRequestKey(body.RequestKey, c.GetHeader("Idempotency-Key"))
	if requestKey == "" {
		t.Fatal("body 缺省 request_key 时应从 Idempotency-Key 头回退，实际为空")
	}
	if requestKey != "vip-idem-1" {
		t.Fatalf("幂等键应为头部值 vip-idem-1，实际 %q", requestKey)
	}
}

// TestPurchaseVipInvalidMethodRejected 校验未知支付方式返回 400「支付方式无效」。
//
// 该分支在取套餐（需要数据库）之前完成，因此用空依赖即可覆盖。
func TestPurchaseVipInvalidMethodRejected(t *testing.T) {
	gin.SetMode(gin.TestMode)
	d := &Deps{Membership: membership.NewService(nil, nil, nil, nil)}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/me/vip/purchase",
		strings.NewReader(`{"plan_id":1,"payment_method":"cash"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("session_user_id", int64(7))

	d.PurchaseVip(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("非法支付方式应返回 400，实际 %d，响应 %s", w.Code, w.Body.String())
	}
	code, _ := decodeEnvelopeErrCode(t, w.Body.Bytes())
	if code != "invalid_method" {
		t.Fatalf("期望 invalid_method，实际 %q", code)
	}
}

// TestPurchaseVipUnavailableGatewayRejected 校验现金方式取不到已配置网关时
// 返回 400「当前支付方式不可用」。
func TestPurchaseVipUnavailableGatewayRejected(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// 空网关注册表：wechat 取不到网关。
	d := &Deps{
		Membership: membership.NewService(nil, nil, nil, nil),
		Gateways:   payment.NewRegistry(),
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/me/vip/purchase",
		strings.NewReader(`{"plan_id":1,"payment_method":"wechat","coupon_code":"SAVE5"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("session_user_id", int64(7))

	d.PurchaseVip(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("网关不可用应返回 400，实际 %d，响应 %s", w.Code, w.Body.String())
	}
	code, _ := decodeEnvelopeErrCode(t, w.Body.Bytes())
	if code != "method_unavailable" {
		t.Fatalf("期望 method_unavailable，实际 %q", code)
	}
}
