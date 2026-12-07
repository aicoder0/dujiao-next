package tianshuadapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/tianshu"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
)

func validConfig(gatewayURL string) jsonmap.JSON {
	return jsonmap.JSON{
		"gateway_url":  gatewayURL,
		"merchant_id":  "10008",
		"merchant_key": "secret",
		"product":      "wechat",
		"notify_url":   "https://shop.example.com/api/v1/payments/callback",
		"return_url":   "https://shop.example.com/pay",
	}
}

func verifier() paymentcontract.GatewayCallbackVerifier {
	return NewTianshuAdapter().(paymentcontract.GatewayCallbackVerifier)
}

func signedBody(fields map[string]interface{}) []byte {
	fields["sign"] = tianshu.Sign(fields, "secret")
	body, _ := json.Marshal(fields)
	return body
}

func callbackFields() map[string]interface{} {
	return map[string]interface{}{
		"mchKey":        "10008",
		"mchOrderNo":    "DJP1",
		"serialOrderNo": "PAY1",
		"nonce":         "abcdefgh",
		"payStatus":     "SUCCESS",
		"amount":        20000,
		"realAmount":    20000,
		"payTime":       "2021/10/31 17:00:27",
		"timestamp":     int64(1636972859708),
	}
}

func TestTianshuAdapter_Type(t *testing.T) {
	if got := NewTianshuAdapter().Type(); got != constants.PaymentProviderTianshu+":" {
		t.Fatalf("Type() = %q", got)
	}
}

func TestTianshuAdapter_ValidateConfig(t *testing.T) {
	a := NewTianshuAdapter()
	if err := a.ValidateConfig(jsonmap.JSON{}, ""); !errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) {
		t.Fatalf("empty config want ErrGatewayConfigInvalid, got %v", err)
	}
	if err := a.ValidateConfig(validConfig("https://pay.example.com"), "paypal"); !errors.Is(err, paymentcontract.ErrGatewayUnsupportedChannel) {
		t.Fatalf("paypal channel want ErrGatewayUnsupportedChannel, got %v", err)
	}
	if err := a.ValidateConfig(validConfig("https://pay.example.com"), constants.PaymentChannelTypeWechat); err != nil {
		t.Fatalf("wechat channel rejected: %v", err)
	}
}

func TestTianshuAdapter_CreatePaymentRejectsForeignCurrencyWithoutRate(t *testing.T) {
	_, err := NewTianshuAdapter().CreatePayment(context.Background(), validConfig("http://127.0.0.1:1"), paymentcontract.GatewayCreateInput{
		OrderNo:     "DJP1",
		Amount:      money.FromDecimal(decimal.RequireFromString("10.00")),
		Currency:    "USD",
		ChannelType: constants.PaymentChannelTypeWechat,
	})
	if !errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) {
		t.Fatalf("USD without exchange_rate want ErrGatewayConfigInvalid, got %v", err)
	}
}

func TestTianshuAdapter_CreatePayment(t *testing.T) {
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		_ = decoder.Decode(&gotBody)
		_, _ = w.Write([]byte(`{"code":"200","msg":"请求成功","data":{"mchOrderNo":"DJP1","serialOrderNo":"PAY1","amount":1999,"payStatus":"PROCESSING","url":{"payUrl":"https://pay.example.com/PAY1.html"}}}`))
	}))
	defer srv.Close()

	result, err := NewTianshuAdapter().CreatePayment(context.Background(), validConfig(srv.URL), paymentcontract.GatewayCreateInput{
		OrderNo:     "DJP1",
		Subject:     "测试商品",
		Amount:      money.FromDecimal(decimal.RequireFromString("19.99")),
		Currency:    "cny",
		ClientIP:    "1.2.3.4",
		ChannelType: constants.PaymentChannelTypeWechat,
	})
	if err != nil {
		t.Fatalf("create payment: %v", err)
	}
	if gotBody["amount"].(json.Number).String() != "1999" || gotBody["product"] != "wechat" || gotBody["mchKey"] != "10008" {
		t.Fatalf("unexpected request body: %v", gotBody)
	}
	if result.ProviderRef != "PAY1" || result.RedirectURL != "https://pay.example.com/PAY1.html" || result.CurrencySent != "CNY" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestTianshuAdapter_VerifyCallbackUsesRealAmount(t *testing.T) {
	fields := callbackFields()
	fields["realAmount"] = 19990
	result, err := verifier().VerifyCallback(validConfig("https://pay.example.com"), nil, signedBody(fields))
	if err != nil {
		t.Fatalf("verify callback: %v", err)
	}
	if result.OrderNo != "DJP1" || result.ProviderRef != "PAY1" || result.Status != constants.PaymentStatusSuccess || result.PaidAt == nil {
		t.Fatalf("unexpected result: %+v", result)
	}
	// realAmount 与下单 amount 不一致时以 realAmount 为准，交由业务层拒绝。
	if !result.Amount.Decimal.Equal(decimal.RequireFromString("199.90")) || result.Currency != "CNY" {
		t.Fatalf("amount/currency = %s %s", result.Amount.String(), result.Currency)
	}
}

func TestTianshuAdapter_VerifyCallbackWithoutRealAmountHasZeroAmount(t *testing.T) {
	fields := callbackFields()
	delete(fields, "realAmount")
	result, err := verifier().VerifyCallback(validConfig("https://pay.example.com"), nil, signedBody(fields))
	if err != nil {
		t.Fatalf("verify callback: %v", err)
	}
	if !result.Amount.Decimal.IsZero() {
		t.Fatalf("amount must not fall back to order amount, got %s", result.Amount.String())
	}
}

func TestTianshuAdapter_VerifyCallbackTestStatusIsNotSuccess(t *testing.T) {
	fields := callbackFields()
	fields["payStatus"] = tianshu.PayStatusTest
	result, err := verifier().VerifyCallback(validConfig("https://pay.example.com"), nil, signedBody(fields))
	if err != nil {
		t.Fatalf("verify callback: %v", err)
	}
	if result.Status == constants.PaymentStatusSuccess {
		t.Fatal("TEST status must not be treated as success")
	}
}

func TestTianshuAdapter_VerifyCallbackRejectsBadSign(t *testing.T) {
	fields := callbackFields()
	fields["sign"] = "bad"
	body, _ := json.Marshal(fields)
	if _, err := verifier().VerifyCallback(validConfig("https://pay.example.com"), nil, body); !errors.Is(err, paymentcontract.ErrGatewaySignatureInvalid) {
		t.Fatalf("bad sign want ErrGatewaySignatureInvalid, got %v", err)
	}
}

func TestTianshuAdapter_MapError(t *testing.T) {
	cases := []struct {
		in   error
		want error
	}{
		{tianshu.ErrConfigInvalid, paymentcontract.ErrGatewayConfigInvalid},
		{tianshu.ErrRequestFailed, paymentcontract.ErrGatewayRequestFailed},
		{tianshu.ErrResponseInvalid, paymentcontract.ErrGatewayResponseInvalid},
		{tianshu.ErrSignatureInvalid, paymentcontract.ErrGatewaySignatureInvalid},
	}
	for _, tc := range cases {
		if got := mapTianshuError(tc.in); !errors.Is(got, tc.want) {
			t.Fatalf("mapTianshuError(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
