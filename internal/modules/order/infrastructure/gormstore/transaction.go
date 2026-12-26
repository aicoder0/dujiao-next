package gormstore

import (
	"strings"
	"time"

	paymentdomain "github.com/dujiao-next/internal/modules/payment/domain"

	affiliatecontract "github.com/dujiao-next/internal/modules/affiliate/contract"
	affiliategormstore "github.com/dujiao-next/internal/modules/affiliate/infrastructure/gormstore"
	cardsecretcontract "github.com/dujiao-next/internal/modules/cardsecret/contract"
	cardsecretgormstore "github.com/dujiao-next/internal/modules/cardsecret/infrastructure/gormstore"
	productcontract "github.com/dujiao-next/internal/modules/catalog/product/contract"
	productgormstore "github.com/dujiao-next/internal/modules/catalog/product/store/gormstore"
	couponcontract "github.com/dujiao-next/internal/modules/coupon/contract"
	coupongormstore "github.com/dujiao-next/internal/modules/coupon/infrastructure/gormstore"
	fulfillmentcontract "github.com/dujiao-next/internal/modules/fulfillment/contract"
	fulfillmentgormstore "github.com/dujiao-next/internal/modules/fulfillment/infrastructure/gormstore"
	ordercontract "github.com/dujiao-next/internal/modules/order/contract"
	resellercontract "github.com/dujiao-next/internal/modules/reseller/contract"
	resellergormstore "github.com/dujiao-next/internal/modules/reseller/infrastructure/gormstore"
	walletcontract "github.com/dujiao-next/internal/modules/wallet/contract"
	walletgormstore "github.com/dujiao-next/internal/modules/wallet/infrastructure/gormstore"

	"github.com/dujiao-next/internal/constants"

	"gorm.io/gorm"

	downstreamcallbackdomain "github.com/dujiao-next/internal/modules/downstreamcallback/domain"
	fulfillmentdomain "github.com/dujiao-next/internal/modules/fulfillment/domain"
	orderdomain "github.com/dujiao-next/internal/modules/order/domain"
	procurementdomain "github.com/dujiao-next/internal/modules/procurement/domain"
	resellerdomain "github.com/dujiao-next/internal/modules/reseller/domain"
)

type transaction struct {
	db                    *gorm.DB
	guestCredentialSecret []byte
}

var _ ordercontract.Transaction = transaction{}

// UseTransaction 把调用方已打开的数据库事务适配为订单工作单元。
// 跨领域工作流通过该入口保持同库原子性，同时不把 GORM 暴露给订单应用层。
func UseTransaction(tx *gorm.DB, guestCredentialSecret string) ordercontract.Transaction {
	if tx == nil {
		return nil
	}
	secret := []byte(strings.TrimSpace(guestCredentialSecret))
	if len(secret) == 0 {
		panic("order transaction: guest credential secret is required")
	}
	return useTransaction(tx, secret)
}

func useTransaction(tx *gorm.DB, guestCredentialSecret []byte) ordercontract.Transaction {
	if tx == nil {
		return nil
	}
	return transaction{db: tx, guestCredentialSecret: guestCredentialSecret}
}

func (tx transaction) Orders() ordercontract.Store {
	return &Store{db: tx.db, guestCredentialSecret: tx.guestCredentialSecret}
}

func (tx transaction) Products() productcontract.Repository {
	return productgormstore.NewProductStore(tx.db)
}

func (tx transaction) ProductSKUs() productcontract.SKURepository {
	return productgormstore.NewSKUStore(tx.db)
}

func (tx transaction) CardSecrets() cardsecretcontract.Repository {
	return cardsecretgormstore.New(tx.db)
}

func (tx transaction) Coupons() couponcontract.Repository {
	return coupongormstore.New(tx.db)
}

func (tx transaction) CouponUsages() couponcontract.UsageRepository {
	return coupongormstore.NewUsageStore(tx.db)
}

func (tx transaction) Fulfillments() fulfillmentcontract.Store {
	return fulfillmentgormstore.New(tx.db)
}

func (tx transaction) Wallets() walletcontract.Transaction {
	return walletgormstore.UseTransaction(tx.db)
}

func (tx transaction) Affiliates() affiliatecontract.Store {
	return affiliategormstore.New(tx.db)
}

func (tx transaction) ResellerOrders() ordercontract.ResellerOrderStore {
	return resellergormstore.New(tx.db)
}

func (tx transaction) ResellerAccounting() resellercontract.AccountingLedgerStore {
	return resellergormstore.New(tx.db)
}

func (tx transaction) ExpirePendingPaymentsByOrderIDs(orderIDs []uint, expiredAt time.Time) (int64, error) {
	if len(orderIDs) == 0 {
		return 0, nil
	}
	result := tx.db.Model(&paymentdomain.Payment{}).
		Where("deleted_at IS NULL AND order_id IN ? AND status IN ?", orderIDs, []string{constants.PaymentStatusInitiated, constants.PaymentStatusPending}).
		Updates(map[string]interface{}{
			"status":     constants.PaymentStatusExpired,
			"expired_at": expiredAt,
			"updated_at": expiredAt,
		})
	return result.RowsAffected, result.Error
}

func (s *Store) WithinTransaction(fn func(ordercontract.Transaction) error) error {
	if fn == nil {
		return nil
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		return fn(useTransaction(tx, s.guestCredentialSecret))
	})
}

// HasActiveProcurement 判断订单是否仍有未结束的采购单（可能已在上游扣款或随时会提交）。
func (tx transaction) HasActiveProcurement(orderIDs []uint) (bool, error) {
	if len(orderIDs) == 0 {
		return false, nil
	}
	var count int64
	err := tx.db.Model(&procurementdomain.Order{}).
		Where("deleted_at IS NULL AND local_order_id IN ? AND status IN ?", orderIDs, []string{
			constants.ProcurementStatusPending,
			constants.ProcurementStatusSubmitted,
			constants.ProcurementStatusAccepted,
			constants.ProcurementStatusFailed,
		}).
		Count(&count).Error
	return count > 0, err
}

// PurgeOrders 写入删除留痕，并物理删除订单及只服务于订单本身的附属数据。
//
// 支付、退款、钱包流水、佣金、分销流水、优惠券使用、采购单与已售卡密属于账目或凭证，全部保留。
// records 必须按“子订单在前、父订单在后”排列，以满足 orders.parent_id 自引用外键。
func (tx transaction) PurgeOrders(records []orderdomain.DeletionRecord) error {
	if len(records) == 0 {
		return nil
	}
	orderIDs := make([]uint, 0, len(records))
	for _, record := range records {
		orderIDs = append(orderIDs, record.OrderID)
	}
	if err := tx.db.Create(&records).Error; err != nil {
		return err
	}
	for _, model := range []interface{}{
		&orderdomain.OrderItem{},
		&fulfillmentdomain.Fulfillment{},
		&resellerdomain.OrderSnapshot{},
		&downstreamcallbackdomain.OrderRef{},
	} {
		if err := tx.db.Unscoped().Where("order_id IN ?", orderIDs).Delete(model).Error; err != nil {
			return err
		}
	}
	for _, orderID := range orderIDs {
		if err := tx.db.Unscoped().Where("id = ?", orderID).Delete(&orderdomain.Order{}).Error; err != nil {
			return err
		}
	}
	return nil
}
