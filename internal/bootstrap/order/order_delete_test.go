package orderwiring

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dujiao-next/internal/app/container"
	"github.com/dujiao-next/internal/bootstrap/database/migrations"
	"github.com/dujiao-next/internal/config"
	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/logger"
	affiliatecontract "github.com/dujiao-next/internal/modules/affiliate/contract"
	affiliatedomain "github.com/dujiao-next/internal/modules/affiliate/domain"
	auditlogdomain "github.com/dujiao-next/internal/modules/auditlog/domain"
	cardsecretdomain "github.com/dujiao-next/internal/modules/cardsecret/domain"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	userdomain "github.com/dujiao-next/internal/modules/identity/user/domain"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	ordertransport "github.com/dujiao-next/internal/modules/order/transport/http"
	paymentapp "github.com/dujiao-next/internal/modules/payment/application"
	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"
	procurementdomain "github.com/dujiao-next/internal/modules/procurement/domain"
	resellercontract "github.com/dujiao-next/internal/modules/reseller/contract"
	resellerdomain "github.com/dujiao-next/internal/modules/reseller/domain"
	siteconnectiondomain "github.com/dujiao-next/internal/modules/siteconnection/domain"
	"github.com/dujiao-next/internal/platform/database/gormdb"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type deleteFixture struct {
	t      *testing.T
	db     *gorm.DB
	c      *container.Container
	router *gin.Engine
	super  bool
	seq    int64
}

// newDeleteFixture 用完整迁移后的真实表结构装配容器。SQLite 显式开启外键检查，
// 设置 TEST_POSTGRES_DSN 时改用 PostgreSQL，两者都能暴露漏删关联行的问题。
func newDeleteFixture(t *testing.T) *deleteFixture {
	t.Helper()
	originalDB, originalLog := gormdb.DB, logger.L
	t.Cleanup(func() { gormdb.DB, logger.L = originalDB, originalLog })
	logger.L = zap.NewNop()

	driver, dsn := "postgres", strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
	if dsn == "" {
		driver = "sqlite"
		dsn = "file::memory:?_pragma=foreign_keys(1)"
	}
	require.NoError(t, gormdb.InitDB(driver, dsn, gormdb.DBPoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}, "release"))
	db := gormdb.DB
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, migrations.AutoMigrate())

	cfg := &config.Config{}
	cfg.App.SecretKey = "order-delete-test-secret-with-32-bytes"
	cfg.Web.AdminPath = "/admin"
	c, err := container.NewContainer(cfg)
	require.NoError(t, err)

	f := &deleteFixture{t: t, db: db, c: c, super: true, seq: time.Now().UnixNano()}
	gin.SetMode(gin.TestMode)
	f.router = gin.New()
	f.router.Use(func(ctx *gin.Context) {
		ctx.Set("admin_id", uint(7))
		ctx.Set("username", "root")
		ctx.Set("admin_is_super", f.super)
	})
	ordertransport.RegisterAdminRoutes(f.router, New(c).Admin)
	return f
}

func (f *deleteFixture) create(value interface{}) {
	f.t.Helper()
	require.NoError(f.t, f.db.Create(value).Error)
}

func (f *deleteFixture) unique(prefix string) string {
	f.seq++
	return fmt.Sprintf("%s-%d", prefix, f.seq)
}

func (f *deleteFixture) count(model interface{}, query string, args ...interface{}) int64 {
	f.t.Helper()
	var total int64
	require.NoError(f.t, f.db.Model(model).Where(query, args...).Count(&total).Error)
	return total
}

func amount(value int64) money.Amount { return money.FromDecimal(decimal.NewFromInt(value)) }

// order 创建一个带子订单与订单项的父订单。
func (f *deleteFixture) order(status string, userID uint) (parent, child *orderdomain.Order) {
	f.t.Helper()
	parent = &orderdomain.Order{OrderNo: f.unique("DEL"), UserID: userID, Status: status, Currency: "CNY", OriginalAmount: amount(100), TotalAmount: amount(100)}
	if status != constants.OrderStatusPendingPayment && status != constants.OrderStatusCanceled {
		now := time.Now()
		parent.PaidAt = &now
	}
	f.create(parent)
	child = &orderdomain.Order{OrderNo: parent.OrderNo + "-1", ParentID: &parent.ID, UserID: userID, Status: status, Currency: "CNY", OriginalAmount: amount(100), TotalAmount: amount(100)}
	f.create(child)
	f.create(&orderdomain.OrderItem{OrderID: child.ID, ProductID: 1, SKUID: 1, TitleJSON: jsonmap.JSON{"zh-CN": "x"}, UnitPrice: amount(100), TotalPrice: amount(100), Quantity: 1, FulfillmentType: constants.FulfillmentTypeAuto})
	return parent, child
}

func (f *deleteFixture) payment(orderID uint, status string) *paymentdomain.Payment {
	payment := &paymentdomain.Payment{OrderID: orderID, ChannelID: 1, ProviderType: constants.PaymentProviderEpay, ChannelType: "alipay",
		InteractionMode: constants.PaymentInteractionQR, Amount: amount(100), Currency: "CNY", Status: status, GatewayOrderNo: f.unique("GW")}
	f.create(payment)
	return payment
}

type apiResult struct {
	Code int             `json:"status_code"`
	Data json.RawMessage `json:"data"`
}

func (f *deleteFixture) request(method, path string, body interface{}) apiResult {
	f.t.Helper()
	payload, err := json.Marshal(body)
	require.NoError(f.t, err)
	req := httptest.NewRequest(method, path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	var result apiResult
	require.NoError(f.t, json.Unmarshal(rec.Body.Bytes(), &result), rec.Body.String())
	return result
}

func (f *deleteFixture) delete(orderID uint) apiResult {
	return f.request(http.MethodDelete, fmt.Sprintf("/orders/%d", orderID), nil)
}

func TestDeletePaidOrderPurgesOrderAndKeepsAccounts(t *testing.T) {
	f := newDeleteFixture(t)
	user := &userdomain.User{Email: f.unique("buyer") + "@example.com", PasswordHash: "x", Status: "active"}
	f.create(user)
	parent, child := f.order(constants.OrderStatusCompleted, user.ID)
	payment := f.payment(parent.ID, constants.PaymentStatusSuccess)

	f.create(&fulfillmentdomain.Fulfillment{OrderID: child.ID, Type: constants.FulfillmentTypeAuto, Status: constants.FulfillmentStatusDelivered, Payload: "SECRET"})
	// 软删除的订单项同样占用外键，必须一并清除。
	now := time.Now()
	f.create(&orderdomain.OrderItem{OrderID: child.ID, ProductID: 1, SKUID: 1, TitleJSON: jsonmap.JSON{"zh-CN": "old"}, Quantity: 1, FulfillmentType: "auto", DeletedAt: &now})
	used := &cardsecretdomain.Secret{ProductID: 1, SKUID: 1, Secret: "used", Status: cardsecretdomain.StatusUsed, OrderID: &child.ID}
	reserved := &cardsecretdomain.Secret{ProductID: 1, SKUID: 1, Secret: "reserved", Status: cardsecretdomain.StatusReserved, OrderID: &child.ID}
	f.create(used)
	f.create(reserved)

	profile := &affiliatedomain.Profile{UserID: user.ID, AffiliateCode: f.unique("A")[len("A-")+3:], Status: "active"}
	f.create(profile)
	commission := &affiliatedomain.Commission{AffiliateProfileID: profile.ID, OrderID: parent.ID, CommissionType: "order", CommissionAmount: amount(10), Status: constants.AffiliateCommissionStatusAvailable}
	require.NoError(t, f.db.Omit("Order", "AffiliateProfile").Create(commission).Error)
	reseller := &resellerdomain.Profile{UserID: user.ID, Status: "active"}
	f.create(reseller)
	require.NoError(t, f.db.Omit("Order").Create(&resellerdomain.OrderSnapshot{OrderID: parent.ID, ResellerID: reseller.ID, Domain: "a.example.com", Currency: "CNY", ResellerUserID: user.ID}).Error)
	ledger := &resellerdomain.LedgerEntry{ResellerID: reseller.ID, OrderID: &parent.ID, Type: resellerdomain.LedgerTypeOrderProfit, Amount: amount(5), Currency: "CNY", IdempotencyKey: f.unique("L"), Status: resellerdomain.LedgerStatusAvailable}
	f.create(ledger)
	refund := &orderdomain.OrderRefundRecord{UserID: user.ID, OrderID: parent.ID, Type: "manual", Amount: amount(1), Currency: "CNY"}
	f.create(refund)
	connection := &siteconnectiondomain.Connection{Name: f.unique("conn"), BaseURL: "https://up.example.com", Status: "active"}
	f.create(connection)
	procurement := &procurementdomain.Order{ConnectionID: connection.ID, LocalOrderID: child.ID, LocalOrderNo: child.OrderNo, Status: constants.ProcurementStatusAccepted, Currency: "CNY"}
	f.create(procurement)

	// 采购单未结束：拒绝删除，且不留下任何痕迹。
	require.Equal(t, 400, f.delete(parent.ID).Code)
	require.EqualValues(t, 2, f.count(&orderdomain.Order{}, "id IN ?", []uint{parent.ID, child.ID}))
	require.Zero(t, f.count(&orderdomain.DeletionRecord{}, "order_id = ?", parent.ID))
	require.NoError(t, f.db.Model(procurement).Update("status", constants.ProcurementStatusFulfilled).Error)

	require.Zero(t, f.delete(parent.ID).Code)

	ids := []uint{parent.ID, child.ID}
	require.Zero(t, f.count(&orderdomain.Order{}, "id IN ?", ids))
	for _, model := range []interface{}{&orderdomain.OrderItem{}, &fulfillmentdomain.Fulfillment{}, &resellerdomain.OrderSnapshot{}} {
		require.Zero(t, f.count(model, "order_id IN ?", ids), "%T", model)
	}
	// 账目保留原 order_id 与金额。
	require.EqualValues(t, 1, f.count(&paymentdomain.Payment{}, "id = ? AND order_id = ? AND status = ?", payment.ID, parent.ID, constants.PaymentStatusSuccess))
	require.EqualValues(t, 1, f.count(&affiliatedomain.Commission{}, "id = ? AND order_id = ? AND status = ?", commission.ID, parent.ID, constants.AffiliateCommissionStatusAvailable))
	require.EqualValues(t, 1, f.count(&resellerdomain.LedgerEntry{}, "id = ? AND order_id = ?", ledger.ID, parent.ID))
	require.EqualValues(t, 1, f.count(&procurementdomain.Order{}, "id = ? AND local_order_id = ?", procurement.ID, child.ID))
	// 已售卡密绝不回到可售；仅占用未交付的释放。
	require.EqualValues(t, 1, f.count(&cardsecretdomain.Secret{}, "id = ? AND status = ?", used.ID, cardsecretdomain.StatusUsed))
	require.EqualValues(t, 1, f.count(&cardsecretdomain.Secret{}, "id = ? AND status = ? AND order_id IS NULL", reserved.ID, cardsecretdomain.StatusAvailable))
	// 留痕与审计。
	require.EqualValues(t, 1, f.count(&orderdomain.DeletionRecord{}, "order_id = ? AND order_no = ? AND status = ? AND operator_admin_id = 7", parent.ID, parent.OrderNo, constants.OrderStatusCompleted))
	require.EqualValues(t, 1, f.count(&auditlogdomain.AuthzAuditLog{}, "action = ? AND object = ?", "order_delete", fmt.Sprintf("/admin/orders/%d", parent.ID)))

	// 各账目页仍能按原订单号检索并展示。
	commissions, _, err := f.c.AffiliateRepo.ListCommissions(affiliatecontract.CommissionListFilter{OrderNo: parent.OrderNo, Page: 1, PageSize: 10})
	require.NoError(t, err)
	require.Len(t, commissions, 1)
	require.Equal(t, parent.OrderNo, commissions[0].Order.OrderNo)
	entries, _, err := f.c.ResellerStore.ListAdminResellerLedgerEntries(resellercontract.AdminLedgerListFilter{OrderNo: parent.OrderNo, Page: 1, PageSize: 10})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, parent.OrderNo, entries[0].Order.OrderNo)
	for _, filter := range []ordercontract.RefundRecordListFilter{{OrderNo: parent.OrderNo}, {UserID: user.ID}, {UserKeyword: user.Email}} {
		filter.Page, filter.PageSize = 1, 10
		records, _, err := f.c.OrderStore.ListRefundRecordsAdmin(filter)
		require.NoError(t, err)
		require.Len(t, records, 1)
		require.Equal(t, refund.ID, records[0].ID)
	}

	// 重复删除返回不存在；新订单不会复用已删除的 ID。
	require.Equal(t, 404, f.delete(parent.ID).Code)
	next, _ := f.order(constants.OrderStatusCanceled, 0)
	require.Greater(t, next.ID, child.ID)
}

func TestDeletePendingOrderCancelsFirst(t *testing.T) {
	f := newDeleteFixture(t)
	parent, child := f.order(constants.OrderStatusPendingPayment, 0)
	payment := f.payment(parent.ID, constants.PaymentStatusPending)
	secret := &cardsecretdomain.Secret{ProductID: 1, SKUID: 1, Secret: "s", Status: cardsecretdomain.StatusReserved, OrderID: &child.ID}
	f.create(secret)

	require.Equal(t, 400, f.delete(child.ID).Code, "子订单不能单独删除")
	require.Zero(t, f.delete(parent.ID).Code)
	require.Zero(t, f.count(&orderdomain.Order{}, "id IN ?", []uint{parent.ID, child.ID}))
	require.EqualValues(t, 1, f.count(&cardsecretdomain.Secret{}, "id = ? AND status = ?", secret.ID, cardsecretdomain.StatusAvailable))
	require.EqualValues(t, 1, f.count(&paymentdomain.Payment{}, "id = ? AND status = ?", payment.ID, constants.PaymentStatusExpired))
	require.EqualValues(t, 1, f.count(&orderdomain.DeletionRecord{}, "order_id = ? AND status = ?", parent.ID, constants.OrderStatusPendingPayment))

	// 删除后才到账：记账并标记异常，不报错也不履约；重复回调幂等。
	input := paymentapp.PaymentCallbackInput{PaymentID: payment.ID, OrderNo: payment.GatewayOrderNo, ChannelID: 1, Status: constants.PaymentStatusSuccess, ProviderRef: "REF", Amount: amount(100), Currency: "CNY"}
	wrong := input
	wrong.Amount = amount(1)
	_, err := f.c.PaymentService.HandleCallback(wrong)
	require.ErrorIs(t, err, paymentapp.ErrPaymentAmountMismatch)
	for i := 0; i < 2; i++ {
		updated, err := f.c.PaymentService.HandleCallback(input)
		require.NoError(t, err)
		require.Equal(t, constants.PaymentStatusSuccess, updated.Status)
		require.Equal(t, constants.PaymentExceptionDeletedOrderPaid, updated.ExceptionCode)
		require.NotNil(t, updated.PaidAt)
	}
}

func TestBatchDeleteOrdersReportsFailuresAndRequiresSuperAdmin(t *testing.T) {
	f := newDeleteFixture(t)
	first, _ := f.order(constants.OrderStatusCanceled, 0)
	second, child := f.order(constants.OrderStatusRefunded, 0)
	body := gin.H{"ids": []uint{first.ID, child.ID, second.ID}}

	f.super = false
	require.Equal(t, 403, f.delete(first.ID).Code)
	require.Equal(t, 403, f.request(http.MethodPost, "/orders/batch-delete", body).Code)
	require.EqualValues(t, 2, f.count(&orderdomain.Order{}, "id IN ?", []uint{first.ID, second.ID}))

	f.super = true
	require.Equal(t, 400, f.request(http.MethodPost, "/orders/batch-delete", gin.H{"ids": []uint{}}).Code)
	result := f.request(http.MethodPost, "/orders/batch-delete", body)
	require.Zero(t, result.Code)
	var data struct {
		SuccessCount int                                      `json:"success_count"`
		Failures     []ordertransport.AdminOrderDeleteFailure `json:"failures"`
	}
	require.NoError(t, json.Unmarshal(result.Data, &data))
	require.Equal(t, 2, data.SuccessCount)
	require.Len(t, data.Failures, 1)
	require.Equal(t, child.ID, data.Failures[0].ID)
	require.NotEmpty(t, data.Failures[0].Message)
	require.NotContains(t, data.Failures[0].Message, "error.")
	require.Zero(t, f.count(&orderdomain.Order{}, "id IN ?", []uint{first.ID, second.ID, child.ID}))
}

// TestAutoMigrateDropsOrderForeignKeysOnRetainedAccounts 确认除订单自身附属表外，没有别的外键会挡住物理删除。
func TestAutoMigrateDropsOrderForeignKeysOnRetainedAccounts(t *testing.T) {
	f := newDeleteFixture(t)
	for constraint, model := range map[string]interface{}{
		"fk_affiliate_commissions_order":    &affiliatedomain.Commission{},
		"fk_reseller_ledger_entries_order":  &resellerdomain.LedgerEntry{},
		"fk_procurement_orders_local_order": &procurementdomain.Order{},
	} {
		require.False(t, f.db.Migrator().HasConstraint(model, constraint), constraint)
	}
}
