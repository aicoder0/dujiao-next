package paymentcallbackhttp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dujiao-next/internal/constants"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	"github.com/gin-gonic/gin"
)

func newJSONCallbackHandler(providerType string, handled *bool) *Handler {
	return NewHandler(
		stubCallbackService{fn: func(channel *paymentdomain.PaymentChannel, _ map[string][]string, _ []byte) (*paymentdomain.Payment, error) {
			*handled = true
			return &paymentdomain.Payment{ID: 1, Status: constants.PaymentStatusSuccess}, nil
		}},
		stubCallbackPayments{"DJP1": {ID: 1, ChannelID: 7, GatewayOrderNo: "DJP1"}},
		stubCallbackChannels{7: {ID: 7, ProviderType: providerType}},
		&stubAlertRecorder{},
	)
}

func performJSONCallback(h *Handler, body string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/payments/callback", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	h.PaymentCallback(c)
	return w
}

const (
	letianPayCallbackBody = `{"mchId":"M1","tradeNo":"P100","outTradeNo":"DJP1","amount":1000,"subject":"s","state":1,"notifyTime":1622016572190,"sign":"abc"}`
	tianshuCallbackBody   = `{"mchKey":10008,"mchOrderNo":"DJP1","serialOrderNo":"PAY1","nonce":"abcdefgh","payStatus":"SUCCESS","amount":1000,"realAmount":1000,"timestamp":1636972859708,"sign":"abc"}`
)

func TestPaymentCallbackDispatchesLetianPay(t *testing.T) {
	handled := false
	w := performJSONCallback(newJSONCallbackHandler(constants.PaymentProviderLetianPay, &handled), letianPayCallbackBody)
	if !handled || w.Code != http.StatusOK || w.Body.String() != constants.LetianPayCallbackSuccess {
		t.Fatalf("handled=%v status=%d body=%q", handled, w.Code, w.Body.String())
	}
}

func TestPaymentCallbackDispatchesTianshuWithNumericMchKey(t *testing.T) {
	handled := false
	w := performJSONCallback(newJSONCallbackHandler(constants.PaymentProviderTianshu, &handled), tianshuCallbackBody)
	if !handled || w.Code != http.StatusOK || w.Body.String() != constants.TianshuCallbackSuccess {
		t.Fatalf("handled=%v status=%d body=%q", handled, w.Code, w.Body.String())
	}
}

func TestPaymentCallbackRejectsProviderMismatch(t *testing.T) {
	handled := false
	// 乐天支付格式的回调落到天枢渠道的支付单上，必须拒绝且不进入验签处理。
	w := performJSONCallback(newJSONCallbackHandler(constants.PaymentProviderTianshu, &handled), letianPayCallbackBody)
	if handled || w.Body.String() != constants.LetianPayCallbackFail {
		t.Fatalf("handled=%v body=%q", handled, w.Body.String())
	}
}
