package letianpayadapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/letianpay"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/shopspring/decimal"
)

func validConfig(gatewayURL string) jsonmap.JSON {
	return jsonmap.JSON{
		"gateway_url":  gatewayURL,
		"merchant_id":  "M1",
		"merchant_key": "secret",
		"way_code":     "901",
		"notify_url":   "https://shop.example.com/api/v1/payments/callback",
		"return_url":   "https://shop.example.com/pay",
	}
}

func TestLetianPayAdapter_Type(t *testing.T) {
	if got := NewLetianPayAdapter().Type(); got != constants.PaymentProviderLetianPay+":" {
		t.Fatalf("Type() = %q", got)
	}
}

func TestLetianPayAdapter_ValidateConfig(t *testing.T) {
	a := NewLetianPayAdapter()
	if err := a.ValidateConfig(jsonmap.JSON{}, ""); !errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) {
		t.Fatalf("empty config want ErrGatewayConfigInvalid, got %v", err)
	}
	if err := a.ValidateConfig(validConfig("https://pay.example.com"), "usdt"); !errors.Is(err, paymentcontract.ErrGatewayUnsupportedChannel) {
		t.Fatalf("usdt channel want ErrGatewayUnsupportedChannel, got %v", err)
	}
	for _, channelType := range []string{constants.PaymentChannelTypeWechat, constants.PaymentChannelTypeAlipay} {
		if err := a.ValidateConfig(validConfig("https://pay.example.com"), channelType); err != nil {
			t.Fatalf("channel %s rejected: %v", channelType, err)
		}
	}
}

func TestLetianPayAdapter_CreatePaymentRejectsForeignCurrencyWithoutRate(t *testing.T) {
	_, err := NewLetianPayAdapter().CreatePayment(context.Background(), validConfig("http://127.0.0.1:1"), paymentcontract.GatewayCreateInput{
		OrderNo:     "DJP1",
		Amount:      money.FromDecimal(decimal.RequireFromString("10.00")),
		Currency:    "USD",
		ChannelType: constants.PaymentChannelTypeWechat,
	})
	if !errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) {
		t.Fatalf("USD without exchange_rate want ErrGatewayConfigInvalid, got %v", err)
	}
}

func TestLetianPayAdapter_CreatePaymentConvertsToCents(t *testing.T) {
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		_ = decoder.Decode(&gotBody)
		_, _ = w.Write([]byte(`{"code":0,"message":"ok","data":{"tradeNo":"P100","outTradeNo":"DJP1","amount":7200,"payUrl":"https://pay.example.com/p/P100"}}`))
	}))
	defer srv.Close()

	cfg := validConfig(srv.URL)
	cfg["exchange_rate"] = "7.2"
	result, err := NewLetianPayAdapter().CreatePayment(context.Background(), cfg, paymentcontract.GatewayCreateInput{
		OrderNo:        "DJP1",
		Subject:        "测试商品",
		Amount:         money.FromDecimal(decimal.RequireFromString("10.00")),
		Currency:       "USD",
		ClientIP:       "1.2.3.4",
		ChannelType:    constants.PaymentChannelTypeAlipay,
		ReturnURLQuery: map[string]string{"letianpay_return": "1"},
	})
	if err != nil {
		t.Fatalf("create payment: %v", err)
	}
	if gotBody["amount"].(json.Number).String() != "7200" {
		t.Fatalf("amount cents = %v, want 7200", gotBody["amount"])
	}
	if gotBody["returnUrl"] != "https://shop.example.com/pay?letianpay_return=1" {
		t.Fatalf("returnUrl = %v", gotBody["returnUrl"])
	}
	if result.ProviderRef != "P100" || result.RedirectURL != "https://pay.example.com/p/P100" || result.QRCodeURL != result.RedirectURL {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.AmountSent != "72" || result.CurrencySent != "CNY" {
		t.Fatalf("amount/currency sent = %s %s", result.AmountSent, result.CurrencySent)
	}
	if result.Payload["original_currency"] != "USD" || result.Payload["exchange_rate"] != "7.2" {
		t.Fatalf("missing conversion audit payload: %v", result.Payload)
	}
}

func TestLetianPayAdapter_CreatePaymentRejectsSubCentAmount(t *testing.T) {
	// money.FromDecimal 会四舍五入到两位小数，这里直接构造 Amount 以覆盖适配器自身的分位校验。
	_, err := NewLetianPayAdapter().CreatePayment(context.Background(), validConfig("http://127.0.0.1:1"), paymentcontract.GatewayCreateInput{
		OrderNo:     "DJP1",
		Amount:      money.Amount{Decimal: decimal.RequireFromString("10.005")},
		Currency:    "CNY",
		ChannelType: constants.PaymentChannelTypeWechat,
	})
	if !errors.Is(err, paymentcontract.ErrGatewayConfigInvalid) {
		t.Fatalf("sub-cent amount want ErrGatewayConfigInvalid, got %v", err)
	}
}

func TestLetianPayAdapter_VerifyCallback(t *testing.T) {
	fields := map[string]interface{}{
		"mchId":      "M1",
		"tradeNo":    "P100",
		"outTradeNo": "DJP1",
		"amount":     1050,
		"subject":    "测试商品",
		"state":      letianpay.StateSuccess,
		"notifyTime": int64(1622016572190),
	}
	fields["sign"] = letianpay.Sign(fields, "secret")
	body, _ := json.Marshal(fields)

	result, err := NewLetianPayAdapter().(paymentcontract.GatewayCallbackVerifier).VerifyCallback(validConfig("https://pay.example.com"), nil, body)
	if err != nil {
		t.Fatalf("verify callback: %v", err)
	}
	if result.OrderNo != "DJP1" || result.ProviderRef != "P100" || result.Status != constants.PaymentStatusSuccess {
		t.Fatalf("unexpected result: %+v", result)
	}
	if !result.Amount.Decimal.Equal(decimal.RequireFromString("10.50")) || result.Currency != "CNY" {
		t.Fatalf("amount/currency = %s %s", result.Amount.String(), result.Currency)
	}

	fields["sign"] = "bad"
	badBody, _ := json.Marshal(fields)
	if _, err := NewLetianPayAdapter().(paymentcontract.GatewayCallbackVerifier).VerifyCallback(validConfig("https://pay.example.com"), nil, badBody); !errors.Is(err, paymentcontract.ErrGatewaySignatureInvalid) {
		t.Fatalf("bad sign want ErrGatewaySignatureInvalid, got %v", err)
	}
}

func TestLetianPayAdapter_MapError(t *testing.T) {
	cases := []struct {
		in   error
		want error
	}{
		{letianpay.ErrConfigInvalid, paymentcontract.ErrGatewayConfigInvalid},
		{letianpay.ErrRequestFailed, paymentcontract.ErrGatewayRequestFailed},
		{letianpay.ErrResponseInvalid, paymentcontract.ErrGatewayResponseInvalid},
		{letianpay.ErrSignatureInvalid, paymentcontract.ErrGatewaySignatureInvalid},
	}
	for _, tc := range cases {
		if got := mapLetianPayError(tc.in); !errors.Is(got, tc.want) {
			t.Fatalf("mapLetianPayError(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
