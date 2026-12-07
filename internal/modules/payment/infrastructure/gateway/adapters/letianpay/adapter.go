package letianpayadapter

import (
	"context"
	"errors"
	"fmt"
	"strings"

	gatewaycommon "github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/common"

	paymentcontract "github.com/dujiao-next/internal/modules/payment/contract"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/letianpay"
	"github.com/dujiao-next/internal/shared/jsonmap"
	"github.com/dujiao-next/internal/shared/money"
)

// letianPayAdapter 是乐天支付的 paymentcontract.GatewayProvider + paymentcontract.GatewayCallbackVerifier 实现。
// 乐天支付回调是 JSON POST（走共享 /payments/callback 入口），不实现 GatewayCapturer / GatewayWebhooker。
type letianPayAdapter struct{}

// NewLetianPayAdapter 实例化乐天支付 adapter。
func NewLetianPayAdapter() paymentcontract.GatewayProvider { return &letianPayAdapter{} }

var (
	_ paymentcontract.GatewayProvider         = (*letianPayAdapter)(nil)
	_ paymentcontract.GatewayCallbackVerifier = (*letianPayAdapter)(nil)
)

// Type 返回 provider 标识。乐天支付的上游通道由 way_code 决定，channelType 部分为空。
func (a *letianPayAdapter) Type() string {
	return constants.PaymentProviderLetianPay + ":"
}

// isSupportedChannelType channel_type 只用于前台展示，实际上游通道由 config.way_code 指定。
func isSupportedChannelType(channelType string) bool {
	switch strings.ToLower(strings.TrimSpace(channelType)) {
	case constants.PaymentChannelTypeWechat, constants.PaymentChannelTypeAlipay:
		return true
	default:
		return false
	}
}

func (a *letianPayAdapter) parseConfig(raw jsonmap.JSON) (*letianpay.Config, error) {
	cfg, err := letianpay.ParseConfig(raw)
	if err != nil {
		return nil, mapLetianPayError(err)
	}
	if err := letianpay.ValidateConfig(cfg); err != nil {
		return nil, mapLetianPayError(err)
	}
	return cfg, nil
}

// ValidateConfig 验证 channel.ConfigJSON 与 channel_type。
func (a *letianPayAdapter) ValidateConfig(raw jsonmap.JSON, channelType string) error {
	if channelType != "" && !isSupportedChannelType(channelType) {
		return fmt.Errorf("%w: letianpay channel_type %s", paymentcontract.ErrGatewayUnsupportedChannel, channelType)
	}
	_, err := a.parseConfig(raw)
	return err
}

// CreatePayment 调用乐天支付统一下单。qr 与 redirect 模式都使用返回的 payUrl。
func (a *letianPayAdapter) CreatePayment(ctx context.Context, raw jsonmap.JSON, input paymentcontract.GatewayCreateInput) (*paymentcontract.GatewayCreateResult, error) {
	if !isSupportedChannelType(input.ChannelType) {
		return nil, fmt.Errorf("%w: letianpay channel_type %s", paymentcontract.ErrGatewayUnsupportedChannel, input.ChannelType)
	}
	cfg, err := a.parseConfig(raw)
	if err != nil {
		return nil, err
	}

	returnURL := gatewaycommon.PickFirstNonEmpty(input.ReturnURL, cfg.ReturnURL)
	returnURL = gatewaycommon.AppendQueryParams(returnURL, input.ReturnURLQuery)

	// 乐天支付只收人民币分：非人民币订单必须配置汇率换算，否则拒绝下单，避免把外币金额当人民币提交。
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
	if payCurrency != letianpay.GatewayCurrency {
		return nil, fmt.Errorf("%w: letianpay only supports %s, got %s (configure exchange_rate)", paymentcontract.ErrGatewayConfigInvalid, letianpay.GatewayCurrency, payCurrency)
	}
	amountCents, err := gatewaycommon.AmountToCents(payAmount)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", paymentcontract.ErrGatewayConfigInvalid, err)
	}

	result, err := letianpay.CreatePayment(ctx, cfg, letianpay.CreateInput{
		OutTradeNo:  input.OrderNo,
		AmountCents: amountCents,
		Subject:     input.Subject,
		ClientIP:    input.ClientIP,
		NotifyURL:   input.NotifyURL,
		ReturnURL:   returnURL,
	})
	if err != nil {
		return nil, mapLetianPayError(err)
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
		ProviderRef:  result.TradeNo,
		RedirectURL:  result.PayURL,
		QRCodeURL:    result.PayURL,
		Payload:      payload,
		AmountSent:   payAmount,
		CurrencySent: payCurrency,
	}, nil
}

// VerifyCallback 实现 paymentcontract.GatewayCallbackVerifier。乐天支付回调为 JSON body，form 参数忽略。
func (a *letianPayAdapter) VerifyCallback(raw jsonmap.JSON, _ map[string][]string, body []byte) (*paymentcontract.GatewayCallbackResult, error) {
	cfg, err := letianpay.ParseConfig(raw)
	if err != nil {
		return nil, mapLetianPayError(err)
	}
	data, err := letianpay.ParseCallback(body)
	if err != nil {
		return nil, mapLetianPayError(err)
	}
	if err := letianpay.VerifyCallback(cfg, data); err != nil {
		return nil, mapLetianPayError(err)
	}

	// 回调 amount 为分；网关确认实付与下单金额一致后才通知成功，业务层再与 payment.Amount 严格比对。
	amount := money.Amount{}
	if strings.TrimSpace(data.Amount) != "" {
		parsed, parseErr := gatewaycommon.CentsToAmount(data.Amount)
		if parseErr != nil {
			return nil, fmt.Errorf("%w: %v", paymentcontract.ErrGatewayResponseInvalid, parseErr)
		}
		amount = money.FromDecimal(parsed)
	}

	return &paymentcontract.GatewayCallbackResult{
		OrderNo:     data.OutTradeNo,
		ProviderRef: data.TradeNo,
		Status:      letianpay.ToPaymentStatus(data.State),
		Amount:      amount,
		Currency:    letianpay.GatewayCurrency,
		Payload:     jsonmap.JSON(data.Raw),
	}, nil
}

// mapLetianPayError 把 letianpay 包的 sentinel error 映射为 provider 统一错误。
func mapLetianPayError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, letianpay.ErrConfigInvalid):
		return fmt.Errorf("%w: %v", paymentcontract.ErrGatewayConfigInvalid, err)
	case errors.Is(err, letianpay.ErrRequestFailed):
		return fmt.Errorf("%w: %v", paymentcontract.ErrGatewayRequestFailed, err)
	case errors.Is(err, letianpay.ErrResponseInvalid):
		return fmt.Errorf("%w: %v", paymentcontract.ErrGatewayResponseInvalid, err)
	case errors.Is(err, letianpay.ErrSignatureInvalid):
		return fmt.Errorf("%w: %v", paymentcontract.ErrGatewaySignatureInvalid, err)
	default:
		return err
	}
}
