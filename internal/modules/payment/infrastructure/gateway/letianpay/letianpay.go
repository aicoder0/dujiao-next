package letianpay

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dujiao-next/internal/constants"
	"github.com/dujiao-next/internal/modules/payment/infrastructure/gateway/common"

	"github.com/shopspring/decimal"
)

const (
	createOrderPath = "/api/pay/order"
	// GatewayCurrency 乐天支付只支持人民币，金额单位为分。
	GatewayCurrency = "CNY"
)

// 订单状态：0=待支付，1=支付成功，2=支付失败。
const (
	StatePending = 0
	StateSuccess = 1
	StateFailed  = 2
)

var (
	ErrConfigInvalid    = errors.New("letianpay config invalid")
	ErrRequestFailed    = errors.New("letianpay request failed")
	ErrResponseInvalid  = errors.New("letianpay response invalid")
	ErrSignatureInvalid = errors.New("letianpay signature invalid")
)

// Config 是乐天支付渠道配置。
// WayCode 为乐天支付的通道编码（需向上游客服获取），channel_type 仅用于前台展示（wechat/alipay）。
type Config struct {
	GatewayURL  string `json:"gateway_url"`
	MerchantID  string `json:"merchant_id"`
	MerchantKey string `json:"merchant_key"`
	WayCode     string `json:"way_code"`
	NotifyURL   string `json:"notify_url"`
	ReturnURL   string `json:"return_url"`
	common.ExchangeRateConfig
}

// CreateInput 是统一下单输入，AmountCents 单位为分。
type CreateInput struct {
	OutTradeNo  string
	AmountCents int64
	Subject     string
	ClientIP    string
	NotifyURL   string
	ReturnURL   string
}

// CreateResult 是统一下单结果。
type CreateResult struct {
	TradeNo     string
	PayURL      string
	ExpiredTime string
	Raw         map[string]interface{}
}

// CallbackData 是支付通知内容，Amount 为分。
type CallbackData struct {
	Raw           map[string]interface{}
	Sign          string
	MerchantID    string
	TradeNo       string
	OutTradeNo    string
	OriginTradeNo string
	Amount        string
	State         int
}

// ParseConfig 把 channel.ConfigJSON 转为 Config。
func ParseConfig(raw map[string]interface{}) (*Config, error) {
	return common.ParseConfig[Config](raw, ErrConfigInvalid)
}

// Normalize 统一配置字段格式。配置了汇率但未指定目标货币时，目标货币固定为人民币。
func (c *Config) Normalize() {
	if c == nil {
		return
	}
	c.GatewayURL = strings.TrimRight(strings.TrimSpace(c.GatewayURL), "/")
	c.MerchantID = strings.TrimSpace(c.MerchantID)
	c.MerchantKey = strings.TrimSpace(c.MerchantKey)
	c.WayCode = strings.TrimSpace(c.WayCode)
	c.NotifyURL = strings.TrimSpace(c.NotifyURL)
	c.ReturnURL = strings.TrimSpace(c.ReturnURL)
	c.NormalizeExchangeRate()
	if c.ExchangeRate != "" && c.TargetCurrency == "" {
		c.TargetCurrency = GatewayCurrency
	}
}

// ValidateConfig 校验乐天支付必填配置。
func ValidateConfig(cfg *Config) error {
	if cfg == nil {
		return fmt.Errorf("%w: config is nil", ErrConfigInvalid)
	}
	cfg.Normalize()
	checks := []struct {
		field string
		value string
	}{
		{"gateway_url", cfg.GatewayURL},
		{"merchant_id", cfg.MerchantID},
		{"merchant_key", cfg.MerchantKey},
		{"way_code", cfg.WayCode},
	}
	for _, check := range checks {
		if check.value == "" {
			return fmt.Errorf("%w: %s is required", ErrConfigInvalid, check.field)
		}
	}
	if cfg.TargetCurrency != "" && cfg.TargetCurrency != GatewayCurrency {
		return fmt.Errorf("%w: target_currency must be %s", ErrConfigInvalid, GatewayCurrency)
	}
	if cfg.ExchangeRate != "" {
		rate, err := decimal.NewFromString(cfg.ExchangeRate)
		if err != nil || !rate.IsPositive() {
			return fmt.Errorf("%w: exchange_rate is invalid", ErrConfigInvalid)
		}
	}
	return nil
}

// Sign 按乐天支付签名算法生成签名：非空参数按 ASCII 排序拼接后追加 &key=商户密钥，MD5 32 位小写。
func Sign(params map[string]interface{}, merchantKey string) string {
	signText := common.SortedSignString(params)
	if signText != "" {
		signText += "&"
	}
	return common.MD5Hex(signText + "key=" + merchantKey)
}

// CreatePayment 调用统一下单接口。
func CreatePayment(ctx context.Context, cfg *Config, input CreateInput) (*CreateResult, error) {
	if err := ValidateConfig(cfg); err != nil {
		return nil, err
	}
	outTradeNo := strings.TrimSpace(input.OutTradeNo)
	if outTradeNo == "" || input.AmountCents <= 0 {
		return nil, fmt.Errorf("%w: out_trade_no and amount are required", ErrConfigInvalid)
	}
	notifyURL := common.PickFirstNonEmpty(input.NotifyURL, cfg.NotifyURL)
	if notifyURL == "" {
		return nil, fmt.Errorf("%w: notify_url is required", ErrConfigInvalid)
	}
	// 文档 FAQ：subject 必填，可直接传订单号。
	subject := common.PickFirstNonEmpty(input.Subject, outTradeNo)

	payload := map[string]interface{}{
		"mchId":      cfg.MerchantID,
		"wayCode":    cfg.WayCode,
		"subject":    subject,
		"outTradeNo": outTradeNo,
		"amount":     input.AmountCents,
		"notifyUrl":  notifyURL,
		"reqTime":    time.Now().UnixMilli(),
	}
	if clientIP := strings.TrimSpace(input.ClientIP); clientIP != "" {
		payload["clientIp"] = clientIP
	}
	if returnURL := common.PickFirstNonEmpty(input.ReturnURL, cfg.ReturnURL); returnURL != "" {
		payload["returnUrl"] = returnURL
	}
	payload["sign"] = Sign(payload, cfg.MerchantKey)

	respBody, err := postJSON(ctx, cfg.GatewayURL+createOrderPath, payload)
	if err != nil {
		return nil, err
	}
	raw, err := decodeJSON(respBody)
	if err != nil {
		return nil, err
	}
	if code := common.ReadString(raw, "code"); code != "0" {
		return nil, fmt.Errorf("%w: code=%s message=%s", ErrResponseInvalid, code, common.ReadString(raw, "message"))
	}
	data := common.ReadMap(raw, "data")
	if data == nil {
		return nil, fmt.Errorf("%w: missing data", ErrResponseInvalid)
	}
	result := &CreateResult{
		TradeNo:     common.ReadString(data, "tradeNo"),
		PayURL:      common.ReadString(data, "payUrl"),
		ExpiredTime: common.ReadString(data, "expiredTime"),
		Raw:         data,
	}
	if result.TradeNo == "" || result.PayURL == "" {
		return nil, fmt.Errorf("%w: missing tradeNo/payUrl", ErrResponseInvalid)
	}
	return result, nil
}

// ParseCallback 解析支付通知 JSON。数字按原文保留，保证验签与网关一致。
func ParseCallback(body []byte) (*CallbackData, error) {
	raw, err := decodeJSON(body)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty callback payload", ErrResponseInvalid)
	}
	state, err := strconv.Atoi(common.ReadString(raw, "state"))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid state", ErrResponseInvalid)
	}
	return &CallbackData{
		Raw:           raw,
		Sign:          common.ReadString(raw, "sign"),
		MerchantID:    common.ReadString(raw, "mchId"),
		TradeNo:       common.ReadString(raw, "tradeNo"),
		OutTradeNo:    common.ReadString(raw, "outTradeNo"),
		OriginTradeNo: common.ReadString(raw, "originTradeNo"),
		Amount:        common.ReadString(raw, "amount"),
		State:         state,
	}, nil
}

// VerifyCallback 校验通知签名与商户号。签名覆盖全部非空字段，兼容网关后续新增的扩展字段。
func VerifyCallback(cfg *Config, data *CallbackData) error {
	if cfg == nil || data == nil {
		return fmt.Errorf("%w: config or callback is nil", ErrConfigInvalid)
	}
	cfg.Normalize()
	if cfg.MerchantKey == "" {
		return fmt.Errorf("%w: merchant_key is required", ErrConfigInvalid)
	}
	if data.Sign == "" {
		return fmt.Errorf("%w: missing sign", ErrSignatureInvalid)
	}
	expected := Sign(data.Raw, cfg.MerchantKey)
	if subtle.ConstantTimeCompare([]byte(expected), []byte(strings.ToLower(data.Sign))) != 1 {
		return fmt.Errorf("%w: sign mismatch", ErrSignatureInvalid)
	}
	if data.MerchantID != cfg.MerchantID {
		return fmt.Errorf("%w: mchId mismatch", ErrSignatureInvalid)
	}
	if data.OutTradeNo == "" || data.TradeNo == "" {
		return fmt.Errorf("%w: missing outTradeNo/tradeNo", ErrResponseInvalid)
	}
	return nil
}

// ToPaymentStatus 把乐天支付订单状态映射为系统支付状态。
func ToPaymentStatus(state int) string {
	switch state {
	case StateSuccess:
		return constants.PaymentStatusSuccess
	case StateFailed:
		return constants.PaymentStatusFailed
	default:
		return constants.PaymentStatusPending
	}
}

func decodeJSON(body []byte) (map[string]interface{}, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var raw map[string]interface{}
	if err := decoder.Decode(&raw); err != nil {
		return nil, fmt.Errorf("%w: decode json failed", ErrResponseInvalid)
	}
	return raw, nil
}

func postJSON(ctx context.Context, endpoint string, payload map[string]interface{}) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal payload failed", ErrConfigInvalid)
	}
	ctx, cancel := common.WithDefaultTimeout(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: build request failed", ErrRequestFailed)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := (&http.Client{Timeout: common.DefaultTimeout}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRequestFailed, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%w: read response failed", ErrRequestFailed)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("%w: status=%d body=%s", ErrRequestFailed, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}
