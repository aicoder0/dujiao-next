package tianshuadapter

import (
	"context"
	"errors"
	"fmt"
	"strings"

	gatewaycommon "github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/common"

	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/tianshu"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
)

// tianshuAdapter 是天枢支付的 paymentcontract.GatewayProvider + paymentcontract.GatewayCallbackVerifier 实现。
// 天枢支付回调是 JSON POST（走共享 /payments/callback 入口），不实现 GatewayCapturer / GatewayWebhooker。
type tianshuAdapter struct{}

// NewTianshuAdapter 实例化天枢支付 adapter。
func NewTianshuAdapter() paymentcontract.GatewayProvider { return &tianshuAdapter{} }

var (
	_ paymentcontract.GatewayProvider         = (*tianshuAdapter)(nil)
	_ paymentcontract.GatewayCallbackVerifier = (*tianshuAdapter)(nil)
)

// Type 返回 provider 标识。天枢支付的上游通道由 product 决定，channelType 部分为空。
func (a *tianshuAdapter) Type() string {
	return constants.PaymentProviderTianshu + ":"
}

// isSupportedChannelType channel_type 只用于前台展示，实际上游通道由 config.product 指定。
func isSupportedChannelType(channelType string) bool {
	switch strings.ToLower(strings.TrimSpace(channelType)) {
	case constants.PaymentChannelTypeWechat, constants.PaymentChannelTypeAlipay:
		return true
	default:
		return false
	}
}

func (a *tianshuAdapter) parseConfig(raw jsonmap.JSON) (*tianshu.Config, error) {
	cfg, err := tianshu.ParseConfig(raw)
	if err != nil {
		return nil, mapTianshuError(err)
	}
	if err := tianshu.ValidateConfig(cfg); err != nil {
		return nil, mapTianshuError(err)
	}
	return cfg, nil
}

// ValidateConfig 验证 channel.ConfigJSON 与 channel_type。
func (a *tianshuAdapter) ValidateConfig(raw jsonmap.JSON, channelType string) error {
	if channelType != "" && !isSupportedChannelType(channelType) {
		return fmt.Errorf("%w: tianshu channel_type %s", paymentcontract.ErrGatewayUnsupportedChannel, channelType)
	}
	_, err := a.parseConfig(raw)
	return err
}

// CreatePayment 调用天枢支付下单。qr 与 redirect 模式都使用返回的 url.payUrl。
func (a *tianshuAdapter) CreatePayment(ctx context.Context, raw jsonmap.JSON, input paymentcontract.GatewayCreateInput) (*paymentcontract.GatewayCreateResult, error) {
	if !isSupportedChannelType(input.ChannelType) {
		return nil, fmt.Errorf("%w: tianshu channel_type %s", paymentcontract.ErrGatewayUnsupportedChannel, input.ChannelType)
	}
	cfg, err := a.parseConfig(raw)
	if err != nil {
		return nil, err
	}

	returnURL := gatewaycommon.PickFirstNonEmpty(input.ReturnURL, cfg.ReturnURL)
	returnURL = gatewaycommon.AppendQueryParams(returnURL, input.ReturnURLQuery)

	// 天枢支付金额以人民币分为单位：非人民币订单必须配置汇率换算，否则拒绝下单。
	originalAmount := input.Amount.Decimal.String()
	originalCurrency := strings.ToUpper(strings.TrimSpace(input.Currency))
	payAmount, payCurrency := originalAmount, originalCurrency
	converted := false
	if cfg.NeedsCurrencyConversion() {
		convAmount, convCurrency, convErr := cfg.ConvertAmount(payAmount, payCurrency, 2)
		if convErr != nil {
			return nil, fmt.Errorf("%w: %v", paymentcontract.ErrGatewayConfigInvalid, convErr)
		}
		payAmount, payCurrency = convAmount, convCurrency
		converted = true
	}
	if payCurrency != tianshu.GatewayCurrency {
		return nil, fmt.Errorf("%w: tianshu only supports %s, got %s (configure exchange_rate)", paymentcontract.ErrGatewayConfigInvalid, tianshu.GatewayCurrency, payCurrency)
	}
	amountCents, err := gatewaycommon.AmountToCents(payAmount)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", paymentcontract.ErrGatewayConfigInvalid, err)
	}

	result, err := tianshu.CreatePayment(ctx, cfg, tianshu.CreateInput{
		MchOrderNo:  input.OrderNo,
		AmountCents: amountCents,
		ClientIP:    input.ClientIP,
		Remark:      input.Subject,
		NotifyURL:   input.NotifyURL,
		ReturnURL:   returnURL,
	})
	if err != nil {
		return nil, mapTianshuError(err)
	}

	payload := jsonmap.JSON{}
	for key, value := range result.Raw {
		payload[key] = value
	}
	if converted {
		payload["exchange_rate"] = cfg.ExchangeRate
		payload["original_amount"] = originalAmount
		payload["original_currency"] = originalCurrency
	}

	return &paymentcontract.GatewayCreateResult{
		ProviderRef:  result.SerialOrderNo,
		RedirectURL:  result.PayURL,
		QRCodeURL:    result.PayURL,
		Payload:      payload,
		AmountSent:   payAmount,
		CurrencySent: payCurrency,
	}, nil
}

// VerifyCallback 实现 paymentcontract.GatewayCallbackVerifier。天枢支付回调为 JSON body，form 参数忽略。
func (a *tianshuAdapter) VerifyCallback(raw jsonmap.JSON, _ map[string][]string, body []byte) (*paymentcontract.GatewayCallbackResult, error) {
	cfg, err := tianshu.ParseConfig(raw)
	if err != nil {
		return nil, mapTianshuError(err)
	}
	data, err := tianshu.ParseCallback(body)
	if err != nil {
		return nil, mapTianshuError(err)
	}
	if err := tianshu.VerifyCallback(cfg, data); err != nil {
		return nil, mapTianshuError(err)
	}

	// 文档要求以 realAmount（实际支付金额，分）为准，防止客户改金额支付；
	// 不回退到下单金额 amount：成功通知缺少 realAmount 时金额为零，由业务层按金额不符拒绝。
	amount := money.Amount{}
	if strings.TrimSpace(data.RealAmount) != "" {
		parsed, parseErr := gatewaycommon.CentsToAmount(data.RealAmount)
		if parseErr != nil {
			return nil, fmt.Errorf("%w: %v", paymentcontract.ErrGatewayResponseInvalid, parseErr)
		}
		amount = money.FromDecimal(parsed)
	}

	return &paymentcontract.GatewayCallbackResult{
		OrderNo:     data.MchOrderNo,
		ProviderRef: data.SerialOrderNo,
		Status:      tianshu.ToPaymentStatus(data.PayStatus),
		Amount:      amount,
		Currency:    tianshu.GatewayCurrency,
		PaidAt:      tianshu.ParsePayTime(data.PayTime),
		Payload:     jsonmap.JSON(data.Raw),
	}, nil
}

// mapTianshuError 把 tianshu 包的 sentinel error 映射为 provider 统一错误。
func mapTianshuError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, tianshu.ErrConfigInvalid):
		return fmt.Errorf("%w: %v", paymentcontract.ErrGatewayConfigInvalid, err)
	case errors.Is(err, tianshu.ErrRequestFailed):
		return fmt.Errorf("%w: %v", paymentcontract.ErrGatewayRequestFailed, err)
	case errors.Is(err, tianshu.ErrResponseInvalid):
		return fmt.Errorf("%w: %v", paymentcontract.ErrGatewayResponseInvalid, err)
	case errors.Is(err, tianshu.ErrSignatureInvalid):
		return fmt.Errorf("%w: %v", paymentcontract.ErrGatewaySignatureInvalid, err)
	default:
		return err
	}
}
