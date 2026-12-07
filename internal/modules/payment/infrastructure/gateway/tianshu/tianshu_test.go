package tianshu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dujiao-next/internal/constants"
)

const testSecret = "kys-IPuCLXXG6w-leKkrD4ObK"

func testConfig(gatewayURL string) *Config {
	return &Config{
		GatewayURL:  gatewayURL,
		MerchantID:  "10008",
		MerchantKey: testSecret,
		Product:     "wechat",
		NotifyURL:   "https://shop.example.com/api/v1/payments/callback",
	}
}

func TestSignMatchesDocumentExample(t *testing.T) {
	// 文档签名示例：参数串末尾直接拼接秘钥（无 &key=），再 MD5。
	params := map[string]interface{}{
		"mchOrderNo": "order000000000001",
		"mchKey":     "10008",
		"timestamp":  int64(1636972859708),
		"product":    "wechat",
		"amount":     20000,
		"nonce":      "9663d619bb64e95c86d3f00456698400",
		"notifyUrl":  "http://www.xxx.com/notify/url",
	}
	if got := Sign(params, testSecret); got != "14299aaa6bcb2a4e8bcbbf3f764782c9" {
		t.Fatalf("sign = %s", got)
	}
}

func TestSignSkipsNullAndNestedValues(t *testing.T) {
	base := map[string]interface{}{"mchKey": "10008", "amount": json.Number("20000")}
	withNoise := map[string]interface{}{
		"mchKey":     "10008",
		"amount":     json.Number("20000"),
		"realAmount": nil,
		"attach":     "",
		"url":        map[string]interface{}{"payUrl": "x"},
		"sign":       "ignored",
	}
	if Sign(base, "k") != Sign(withNoise, "k") {
		t.Fatal("sign must ignore sign/null/empty/nested fields")
	}
}

func TestCreatePayment(t *testing.T) {
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != createOrderPath {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		if err := decoder.Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		_, _ = w.Write([]byte(`{"code":"200","msg":"请求成功","data":{"mchKey":"10008","mchOrderNo":"DJP1","serialOrderNo":"PAY0WECHAT1","product":"wechat","amount":20000,"realAmount":null,"payStatus":"PROCESSING","url":{"payUrl":"https://pay.example.com/wechat/PAY0WECHAT1.html","expire":1636978641883,"expireTime":"2021/11/15 20:17:21"},"createTime":"2021/11/15 20:12:21","payTime":null}}`))
	}))
	defer srv.Close()

	now := time.UnixMilli(1636972859708)
	result, err := CreatePayment(context.Background(), testConfig(srv.URL), CreateInput{
		MchOrderNo:  "DJP1",
		AmountCents: 20000,
		ClientIP:    "1.2.3.4",
		ReturnURL:   "https://shop.example.com/pay",
	}, WithNowFunc(func() time.Time { return now }), WithNonceFunc(func() string { return "nonce-123456" }))
	if err != nil {
		t.Fatalf("create payment: %v", err)
	}
	if result.SerialOrderNo != "PAY0WECHAT1" || result.PayURL != "https://pay.example.com/wechat/PAY0WECHAT1.html" || result.PayStatus != PayStatusProcessing {
		t.Fatalf("unexpected result: %+v", result)
	}
	if gotBody["timestamp"].(json.Number).String() != "1636972859708" || gotBody["nonce"] != "nonce-123456" || gotBody["userIp"] != "1.2.3.4" {
		t.Fatalf("unexpected request body: %v", gotBody)
	}
	if gotBody["sign"] != Sign(gotBody, testSecret) {
		t.Fatal("request signature does not verify")
	}
}

func TestCreatePaymentRejectsGatewayError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":"304","msg":"非法的请求 IP"}`))
	}))
	defer srv.Close()

	_, err := CreatePayment(context.Background(), testConfig(srv.URL), CreateInput{MchOrderNo: "DJP1", AmountCents: 100})
	if !errors.Is(err, ErrResponseInvalid) || !strings.Contains(err.Error(), "非法的请求 IP") {
		t.Fatalf("expected response error with gateway message, got %v", err)
	}
}

func callbackFields() map[string]interface{} {
	return map[string]interface{}{
		"mchKey":        "10008",
		"mchOrderNo":    "DJP1",
		"serialOrderNo": "PAY0WECHAT1",
		"nonce":         "BzPdZr#WfSImpHjp",
		"payStatus":     "SUCCESS",
		"amount":        20000,
		"realAmount":    20000,
		"payTime":       "2021/10/31 17:00:27",
		"timestamp":     int64(1636972859708),
	}
}

func signedCallback(t *testing.T, fields map[string]interface{}, secret string) []byte {
	t.Helper()
	fields["sign"] = Sign(fields, secret)
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal callback: %v", err)
	}
	return body
}

func TestParseAndVerifyCallback(t *testing.T) {
	data, err := ParseCallback(signedCallback(t, callbackFields(), testSecret))
	if err != nil {
		t.Fatalf("parse callback: %v", err)
	}
	if err := VerifyCallback(testConfig("https://pay.example.com"), data); err != nil {
		t.Fatalf("verify callback: %v", err)
	}
	if data.MchOrderNo != "DJP1" || data.SerialOrderNo != "PAY0WECHAT1" || data.RealAmount != "20000" || data.PayStatus != PayStatusSuccess {
		t.Fatalf("unexpected callback data: %+v", data)
	}
	paidAt := ParsePayTime(data.PayTime)
	if paidAt == nil || paidAt.Format(payTimeLayout) != "2021/10/31 17:00:27" {
		t.Fatalf("unexpected paid at: %v", paidAt)
	}
}

func TestVerifyCallbackAcceptsUppercaseSign(t *testing.T) {
	fields := callbackFields()
	fields["sign"] = strings.ToUpper(Sign(fields, testSecret))
	body, _ := json.Marshal(fields)
	data, _ := ParseCallback(body)
	if err := VerifyCallback(testConfig("https://pay.example.com"), data); err != nil {
		t.Fatalf("uppercase sign should verify: %v", err)
	}
}

func TestVerifyCallbackRejectsTampering(t *testing.T) {
	cfg := testConfig("https://pay.example.com")

	tampered := strings.Replace(string(signedCallback(t, callbackFields(), testSecret)), `"realAmount":20000`, `"realAmount":1`, 1)
	tamperedData, _ := ParseCallback([]byte(tampered))
	if err := VerifyCallback(cfg, tamperedData); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("tampered realAmount should fail, got %v", err)
	}

	otherMerchant := callbackFields()
	otherMerchant["mchKey"] = "99999"
	otherData, _ := ParseCallback(signedCallback(t, otherMerchant, testSecret))
	if err := VerifyCallback(cfg, otherData); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("merchant mismatch should fail, got %v", err)
	}
}

func TestToPaymentStatus(t *testing.T) {
	cases := map[string]string{
		PayStatusProcessing: constants.PaymentStatusPending,
		PayStatusSuccess:    constants.PaymentStatusSuccess,
		PayStatusFail:       constants.PaymentStatusFailed,
		PayStatusException:  constants.PaymentStatusFailed,
		PayStatusClose:      constants.PaymentStatusFailed,
		PayStatusTimeout:    constants.PaymentStatusExpired,
		PayStatusTest:       constants.PaymentStatusPending,
		"success":           constants.PaymentStatusSuccess,
	}
	for status, want := range cases {
		if got := ToPaymentStatus(status); got != want {
			t.Fatalf("ToPaymentStatus(%s) = %s, want %s", status, got, want)
		}
	}
}
