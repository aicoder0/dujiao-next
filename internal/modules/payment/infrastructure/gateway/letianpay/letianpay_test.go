package letianpay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dujiao-next/internal/constants"
)

func testConfig(gatewayURL string) *Config {
	return &Config{
		GatewayURL:  gatewayURL,
		MerchantID:  "M1623984572",
		MerchantKey: "abc123456",
		WayCode:     "901",
		NotifyURL:   "https://shop.example.com/api/v1/payments/callback",
	}
}

func TestSignMatchesDocumentAlgorithm(t *testing.T) {
	// 文档签名示例参数；期望值为 md5("amount=10000&mchId=...&reqTime=1622016572190&key=abc123456")。
	// 注意：文档给出的 694da7a4... 只是示例占位值，与其签名串的真实 MD5 不一致。
	params := map[string]interface{}{
		"mchId":      "M1623984572",
		"amount":     10000,
		"outTradeNo": "T10010202111230232",
		"reqTime":    int64(1622016572190),
		"notifyUrl":  "https://www.test.com/notify.htm",
	}
	if got := Sign(params, "abc123456"); got != "b76600dd259d073ee06029e563110ca7" {
		t.Fatalf("sign = %s", got)
	}
}

func TestSignSkipsSignEmptyAndNestedValues(t *testing.T) {
	base := map[string]interface{}{"mchId": "M1", "amount": json.Number("100")}
	withNoise := map[string]interface{}{
		"mchId":   "M1",
		"amount":  json.Number("100"),
		"sign":    "ignored",
		"body":    "",
		"extra":   nil,
		"sdkData": map[string]interface{}{"bankName": "x"},
	}
	if Sign(base, "k") != Sign(withNoise, "k") {
		t.Fatal("sign must ignore sign/empty/nested fields")
	}
}

func TestValidateConfig(t *testing.T) {
	if err := ValidateConfig(testConfig("https://pay.example.com")); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	missingWayCode := testConfig("https://pay.example.com")
	missingWayCode.WayCode = ""
	if err := ValidateConfig(missingWayCode); !errors.Is(err, ErrConfigInvalid) {
		t.Fatalf("missing way_code should be rejected, got %v", err)
	}
	wrongTarget := testConfig("https://pay.example.com")
	wrongTarget.TargetCurrency, wrongTarget.ExchangeRate = "USD", "7.2"
	if err := ValidateConfig(wrongTarget); !errors.Is(err, ErrConfigInvalid) {
		t.Fatalf("non-CNY target currency should be rejected, got %v", err)
	}
	rateOnly := testConfig("https://pay.example.com")
	rateOnly.ExchangeRate = "7.2"
	if err := ValidateConfig(rateOnly); err != nil || rateOnly.TargetCurrency != GatewayCurrency {
		t.Fatalf("exchange_rate without target should default to CNY, err=%v target=%s", err, rateOnly.TargetCurrency)
	}
}

func TestCreatePayment(t *testing.T) {
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != createOrderPath {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("content type = %s", ct)
		}
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		if err := decoder.Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"操作成功","sign":"","data":{"mchId":"M1623984572","tradeNo":"P100","outTradeNo":"DJP1","amount":1000,"payUrl":"https://pay.example.com/p/P100","expiredTime":1786095487256}}`))
	}))
	defer srv.Close()

	result, err := CreatePayment(context.Background(), testConfig(srv.URL), CreateInput{
		OutTradeNo:  "DJP1",
		AmountCents: 1000,
		Subject:     "测试商品",
		ClientIP:    "1.2.3.4",
		ReturnURL:   "https://shop.example.com/pay",
	})
	if err != nil {
		t.Fatalf("create payment: %v", err)
	}
	if result.TradeNo != "P100" || result.PayURL != "https://pay.example.com/p/P100" {
		t.Fatalf("unexpected result: %+v", result)
	}
	if gotBody["amount"].(json.Number).String() != "1000" || gotBody["wayCode"] != "901" || gotBody["clientIp"] != "1.2.3.4" {
		t.Fatalf("unexpected request body: %v", gotBody)
	}
	if gotBody["sign"] != Sign(gotBody, "abc123456") {
		t.Fatal("request signature does not verify")
	}
}

func TestCreatePaymentRejectsGatewayError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":1001,"message":"签名失败"}`))
	}))
	defer srv.Close()

	_, err := CreatePayment(context.Background(), testConfig(srv.URL), CreateInput{OutTradeNo: "DJP1", AmountCents: 100})
	if !errors.Is(err, ErrResponseInvalid) || !strings.Contains(err.Error(), "签名失败") {
		t.Fatalf("expected response error with gateway message, got %v", err)
	}
}

func signedCallback(t *testing.T, fields map[string]interface{}, key string) []byte {
	t.Helper()
	fields["sign"] = Sign(fields, key)
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal callback: %v", err)
	}
	return body
}

func callbackFields() map[string]interface{} {
	return map[string]interface{}{
		"mchId":      "M1623984572",
		"tradeNo":    "P100",
		"outTradeNo": "DJP1",
		"amount":     1000,
		"subject":    "测试商品",
		"state":      1,
		"notifyTime": int64(1622016572190),
		"newField":   "future-extension",
	}
}

func TestParseAndVerifyCallback(t *testing.T) {
	cfg := testConfig("https://pay.example.com")
	data, err := ParseCallback(signedCallback(t, callbackFields(), "abc123456"))
	if err != nil {
		t.Fatalf("parse callback: %v", err)
	}
	if err := VerifyCallback(cfg, data); err != nil {
		t.Fatalf("verify callback: %v", err)
	}
	if data.OutTradeNo != "DJP1" || data.TradeNo != "P100" || data.Amount != "1000" || data.State != StateSuccess {
		t.Fatalf("unexpected callback data: %+v", data)
	}
}

func TestVerifyCallbackRejectsTampering(t *testing.T) {
	cfg := testConfig("https://pay.example.com")

	wrongKey, _ := ParseCallback(signedCallback(t, callbackFields(), "other-key"))
	if err := VerifyCallback(cfg, wrongKey); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("wrong key should fail, got %v", err)
	}

	tampered := strings.Replace(string(signedCallback(t, callbackFields(), "abc123456")), `"amount":1000`, `"amount":1`, 1)
	tamperedData, _ := ParseCallback([]byte(tampered))
	if err := VerifyCallback(cfg, tamperedData); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("tampered amount should fail, got %v", err)
	}

	otherMerchant := callbackFields()
	otherMerchant["mchId"] = "M-OTHER"
	otherData, _ := ParseCallback(signedCallback(t, otherMerchant, "abc123456"))
	if err := VerifyCallback(cfg, otherData); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("merchant mismatch should fail, got %v", err)
	}
}

func TestToPaymentStatus(t *testing.T) {
	cases := map[int]string{
		StatePending: constants.PaymentStatusPending,
		StateSuccess: constants.PaymentStatusSuccess,
		StateFailed:  constants.PaymentStatusFailed,
		9:            constants.PaymentStatusPending,
	}
	for state, want := range cases {
		if got := ToPaymentStatus(state); got != want {
			t.Fatalf("ToPaymentStatus(%d) = %s, want %s", state, got, want)
		}
	}
}
