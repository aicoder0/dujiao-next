package paymentcallback_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	letianpayadapter "github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/adapters/letianpay"
	tianshuadapter "github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/adapters/tianshu"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/letianpay"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/tianshu"

	paymentapp "github.com/dujiao-next/internal/modules/payment/application"
	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	paymentgormstore "github.com/dujiao-next/internal/modules/payment/infrastructure/gormstore"

	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordergormstore "github.com/dujiao-next/internal/modules/order/infrastructure/gormstore"

	productdomain "github.com/dujiao-next/internal/modules/catalog/product/domain"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"

	userdomain "github.com/dujiao-next/internal/modules/identity/user/domain"

	"github.com/dujiao-next/internal/constants"
	paymentprovider "github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/provider"
	paymentcallback "github.com/dujiao-next/internal/modules/payment/transport/http/callback"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const (
	cnyCallbackGatewayOrderNo = "DJP8801"
	cnyCallbackProviderRef    = "UPSTREAM-8801"
	cnyCallbackMerchantID     = "10008"
	cnyCallbackMerchantKey    = "merchant-secret"
)

type cnyCallbackFixture struct {
	orderRepo   ordercontract.Store
	paymentRepo paymentcontract.Store
	handler     *paymentcallback.Handler
	order       *orderdomain.Order
	payment     *paymentdomain.Payment
}

// newCNYCallbackFixture 构造一笔 88.00 CNY 待支付订单，渠道为指定的人民币分计价网关。
func newCNYCallbackFixture(t *testing.T, providerType string, config jsonmap.JSON, adapter paymentcontract.GatewayProvider) *cnyCallbackFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)

	dsn := fmt.Sprintf("file:payment_callback_%s_%d?mode=memory&cache=shared", providerType, time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(
		&userdomain.User{},
		&productdomain.Product{},
		&productdomain.ProductSKU{},
		&orderdomain.Order{},
		&orderdomain.OrderItem{},
		&fulfillmentdomain.Fulfillment{},
		&paymentdomain.PaymentChannel{},
		&paymentdomain.Payment{},
	); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	user := &userdomain.User{
		Email:        providerType + "-callback@example.com",
		PasswordHash: "hash",
		Status:       constants.UserStatusActive,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := db.Create(user).Error; err != nil {
		t.Fatalf("create user failed: %v", err)
	}
	total := money.FromDecimal(decimal.NewFromInt(88))
	zero := money.FromDecimal(decimal.Zero)
	order := &orderdomain.Order{
		OrderNo:                 "DJ" + strings.ToUpper(providerType) + "001",
		UserID:                  user.ID,
		Status:                  constants.OrderStatusPendingPayment,
		Currency:                "CNY",
		OriginalAmount:          total,
		DiscountAmount:          zero,
		PromotionDiscountAmount: zero,
		TotalAmount:             total,
		WalletPaidAmount:        zero,
		OnlinePaidAmount:        total,
		RefundedAmount:          zero,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if err := db.Create(order).Error; err != nil {
		t.Fatalf("create order failed: %v", err)
	}
	channel := &paymentdomain.PaymentChannel{
		Name:            providerType,
		ProviderType:    providerType,
		ChannelType:     constants.PaymentChannelTypeWechat,
		InteractionMode: constants.PaymentInteractionRedirect,
		FeeRate:         zero,
		ConfigJSON:      config,
		IsActive:        true,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(channel).Error; err != nil {
		t.Fatalf("create channel failed: %v", err)
	}
	payment := &paymentdomain.Payment{
		OrderID:         order.ID,
		ChannelID:       channel.ID,
		ProviderType:    channel.ProviderType,
		ChannelType:     channel.ChannelType,
		InteractionMode: channel.InteractionMode,
		Amount:          total,
		FeeRate:         zero,
		FeeAmount:       zero,
		Currency:        "CNY",
		Status:          constants.PaymentStatusPending,
		ProviderRef:     cnyCallbackProviderRef,
		GatewayOrderNo:  cnyCallbackGatewayOrderNo,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := db.Create(payment).Error; err != nil {
		t.Fatalf("create payment failed: %v", err)
	}

	orderRepo := ordergormstore.New(db, "test-guest-credential-secret-with-32-bytes")
	paymentRepo := paymentgormstore.New(db, "test-guest-credential-secret-with-32-bytes")
	channelRepo := paymentgormstore.NewChannelStore(db)

	registry := paymentprovider.NewRegistry()
	registry.Register(providerType, "", adapter)

	paymentService := paymentapp.NewPaymentService(paymentapp.PaymentServiceOptions{
		OrderStore:              orderRepo,
		ProductRepo:             productgormstore.NewProductStore(db),
		ProductSKURepo:          productgormstore.NewSKUStore(db),
		PaymentStore:            paymentRepo,
		ChannelStore:            channelRepo,
		ExpireMinutes:           15,
		PaymentProviderRegistry: registry,
	})

	return &cnyCallbackFixture{
		orderRepo:   orderRepo,
		paymentRepo: paymentRepo,
		handler:     paymentcallback.NewHandler(callbackServiceTestAdapter{payments: paymentService}, paymentRepo, channelRepo, nil),
		order:       order,
		payment:     payment,
	}
}

func (f *cnyCallbackFixture) post(t *testing.T, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/payments/callback", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	f.handler.PaymentCallback(c)
	return w
}

func (f *cnyCallbackFixture) assertState(t *testing.T, wantPayment, wantOrder string) {
	t.Helper()
	payment, err := f.paymentRepo.GetByID(f.payment.ID)
	if err != nil || payment == nil || payment.Status != wantPayment {
		t.Fatalf("payment status want %s, got %+v (err=%v)", wantPayment, payment, err)
	}
	order, err := f.orderRepo.GetByID(f.order.ID)
	if err != nil || order == nil || order.Status != wantOrder {
		t.Fatalf("order status want %s, got %+v (err=%v)", wantOrder, order, err)
	}
}

func newLetianPayCallbackFixture(t *testing.T) *cnyCallbackFixture {
	return newCNYCallbackFixture(t, constants.PaymentProviderLetianPay, jsonmap.JSON{
		"gateway_url":  "https://letianpay.example.com",
		"merchant_id":  cnyCallbackMerchantID,
		"merchant_key": cnyCallbackMerchantKey,
		"way_code":     "901",
		"notify_url":   "https://api.example.com/api/v1/payments/callback",
	}, letianpayadapter.NewLetianPayAdapter())
}

func letianPayCallbackBody(amountCents int, state int) []byte {
	fields := map[string]interface{}{
		"mchId":      cnyCallbackMerchantID,
		"tradeNo":    cnyCallbackProviderRef,
		"outTradeNo": cnyCallbackGatewayOrderNo,
		"amount":     amountCents,
		"subject":    "测试商品",
		"state":      state,
		"notifyTime": int64(1622016572190),
	}
	fields["sign"] = letianpay.Sign(fields, cnyCallbackMerchantKey)
	body, _ := json.Marshal(fields)
	return body
}

func TestPaymentCallbackHandlesLetianPay(t *testing.T) {
	fixture := newLetianPayCallbackFixture(t)
	w := fixture.post(t, letianPayCallbackBody(8800, letianpay.StateSuccess))
	if w.Code != http.StatusOK || w.Body.String() != constants.LetianPayCallbackSuccess {
		t.Fatalf("unexpected response %d %q", w.Code, w.Body.String())
	}
	fixture.assertState(t, constants.PaymentStatusSuccess, constants.OrderStatusPaid)

	// 网关重复通知必须幂等并继续返回 SUCCESS，避免网关无限重试。
	if w := fixture.post(t, letianPayCallbackBody(8800, letianpay.StateSuccess)); w.Body.String() != constants.LetianPayCallbackSuccess {
		t.Fatalf("duplicate notify response %q", w.Body.String())
	}
}

func TestPaymentCallbackRejectsLetianPayAmountMismatch(t *testing.T) {
	fixture := newLetianPayCallbackFixture(t)
	w := fixture.post(t, letianPayCallbackBody(8700, letianpay.StateSuccess))
	if w.Body.String() != constants.LetianPayCallbackFail {
		t.Fatalf("expected FAIL, got %q", w.Body.String())
	}
	fixture.assertState(t, constants.PaymentStatusPending, constants.OrderStatusPendingPayment)
}

func newTianshuCallbackFixture(t *testing.T) *cnyCallbackFixture {
	return newCNYCallbackFixture(t, constants.PaymentProviderTianshu, jsonmap.JSON{
		"gateway_url":  "https://tianshu.example.com",
		"merchant_id":  cnyCallbackMerchantID,
		"merchant_key": cnyCallbackMerchantKey,
		"product":      "wechat",
		"notify_url":   "https://api.example.com/api/v1/payments/callback",
	}, tianshuadapter.NewTianshuAdapter())
}

func tianshuCallbackBody(payStatus string, realAmount interface{}) []byte {
	fields := map[string]interface{}{
		"mchKey":        cnyCallbackMerchantID,
		"mchOrderNo":    cnyCallbackGatewayOrderNo,
		"serialOrderNo": cnyCallbackProviderRef,
		"nonce":         "abcdef123456",
		"payStatus":     payStatus,
		"amount":        8800,
		"payTime":       "2026/12/07 10:00:00",
		"timestamp":     int64(1636972859708),
	}
	if realAmount != nil {
		fields["realAmount"] = realAmount
	}
	fields["sign"] = tianshu.Sign(fields, cnyCallbackMerchantKey)
	body, _ := json.Marshal(fields)
	return body
}

func TestPaymentCallbackHandlesTianshu(t *testing.T) {
	fixture := newTianshuCallbackFixture(t)
	w := fixture.post(t, tianshuCallbackBody(tianshu.PayStatusSuccess, 8800))
	if w.Code != http.StatusOK || w.Body.String() != constants.TianshuCallbackSuccess {
		t.Fatalf("unexpected response %d %q", w.Code, w.Body.String())
	}
	fixture.assertState(t, constants.PaymentStatusSuccess, constants.OrderStatusPaid)
}

func TestPaymentCallbackRejectsTianshuUnderpaidRealAmount(t *testing.T) {
	fixture := newTianshuCallbackFixture(t)
	w := fixture.post(t, tianshuCallbackBody(tianshu.PayStatusSuccess, 100))
	if w.Body.String() != constants.TianshuCallbackFail {
		t.Fatalf("expected FAIL, got %q", w.Body.String())
	}
	fixture.assertState(t, constants.PaymentStatusPending, constants.OrderStatusPendingPayment)
}

func TestPaymentCallbackRejectsTianshuSuccessWithoutRealAmount(t *testing.T) {
	fixture := newTianshuCallbackFixture(t)
	w := fixture.post(t, tianshuCallbackBody(tianshu.PayStatusSuccess, nil))
	if w.Body.String() != constants.TianshuCallbackFail {
		t.Fatalf("expected FAIL, got %q", w.Body.String())
	}
	fixture.assertState(t, constants.PaymentStatusPending, constants.OrderStatusPendingPayment)
}

func TestPaymentCallbackTianshuTestStatusDoesNotPayOrder(t *testing.T) {
	fixture := newTianshuCallbackFixture(t)
	fixture.post(t, tianshuCallbackBody(tianshu.PayStatusTest, 8800))
	fixture.assertState(t, constants.PaymentStatusPending, constants.OrderStatusPendingPayment)
}
