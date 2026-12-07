package tianshu

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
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
	createOrderPath = "/api/v1/payment/init"
	// GatewayCurrency 天枢支付金额以人民币分为单位。
	GatewayCurrency = "CNY"
	// payTimeLayout 是回调 payTime 的格式（yyyy/MM/dd HH:mm:ss）。
	payTimeLayout         = "2006/01/02 15:04:05"
	defaultNonceByteCount = 16
)

// 订单状态，下单 / 回调 / 查询通用。
const (
	PayStatusProcessing = "PROCESSING"
	PayStatusSuccess    = "SUCCESS"
	PayStatusFail       = "FAIL"
	PayStatusTimeout    = "TIMEOUT"
	PayStatusException  = "EXCEPTION"
	PayStatusClose      = "CLOSE"
	PayStatusTest       = "TEST"
)

var (
	ErrConfigInvalid    = errors.New("tianshu config invalid")
	ErrRequestFailed    = errors.New("tianshu request failed")
	ErrResponseInvalid  = errors.New("tianshu response invalid")
	ErrSignatureInvalid = errors.New("tianshu signature invalid")
)

// Config 是天枢支付渠道配置。
// MerchantID 对应文档中的 mchKey（商户 ID），MerchantKey 是商户秘钥；
// Product 为天枢支付的通道编码，channel_type 仅用于前台展示（wechat/alipay）。
type Config struct {
	GatewayURL  string `json:"gateway_url"`
	MerchantID  string `json:"merchant_id"`
	MerchantKey string `json:"merchant_key"`
	Product     string `json:"product"`
	NotifyURL   string `json:"notify_url"`
	ReturnURL   string `json:"return_url"`
	common.ExchangeRateConfig
}

// CreateInput 是支付下单输入，AmountCents 单位为分。
type CreateInput struct {
	MchOrderNo  string
	AmountCents int64
	ClientIP    string
	Remark      string
	NotifyURL   string
	ReturnURL   string
}

// CreateResult 是支付下单结果。
type CreateResult struct {
	SerialOrderNo string
	PayURL        string
	PayStatus     string
	Raw           map[string]interface{}
}

// CallbackData 是支付结果通知内容，Amount / RealAmount 为分。
type CallbackData struct {
	Raw           map[string]interface{}
	Sign          string
	MerchantID    string
	MchOrderNo    string
	SerialOrderNo string
	PayStatus     string
	Amount        string
	RealAmount    string
	PayTime       string
}

type createOptions struct {
	now   func() time.Time
	nonce func() string
}

// Option 覆盖下单时钟 / nonce，主要用于测试。
type Option func(*createOptions)

func WithNowFunc(fn func() time.Time) Option {
	return func(opts *createOptions) {
		if fn != nil {
			opts.now = fn
		}
	}
}

func WithNonceFunc(fn func() string) Option {
	return func(opts *createOptions) {
		if fn != nil {
			opts.nonce = fn
		}
	}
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
	c.Product = strings.TrimSpace(c.Product)
	c.NotifyURL = strings.TrimSpace(c.NotifyURL)
	c.ReturnURL = strings.TrimSpace(c.ReturnURL)
	c.NormalizeExchangeRate()
	if c.ExchangeRate != "" && c.TargetCurrency == "" {
		c.TargetCurrency = GatewayCurrency
	}
}

// ValidateConfig 校验天枢支付必填配置。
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
		{"product", cfg.Product},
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

// Sign 按天枢支付签名算法生成签名：非空标量参数按 ASCII 排序拼接后，
// 末尾直接拼接商户秘钥（中间无连接符），再 MD5。
func Sign(params map[string]interface{}, merchantKey string) string {
	return common.MD5Hex(common.SortedSignString(params) + merchantKey)
}

// CreatePayment 调用支付下单接口。
func CreatePayment(ctx context.Context, cfg *Config, input CreateInput, options ...Option) (*CreateResult, error) {
	if err := ValidateConfig(cfg); err != nil {
		return nil, err
	}
	mchOrderNo := strings.TrimSpace(input.MchOrderNo)
	if mchOrderNo == "" || input.AmountCents <= 0 {
		return nil, fmt.Errorf("%w: mch_order_no and amount are required", ErrConfigInvalid)
	}
	notifyURL := common.PickFirstNonEmpty(input.NotifyURL, cfg.NotifyURL)
	if notifyURL == "" {
		return nil, fmt.Errorf("%w: notify_url is required", ErrConfigInvalid)
	}
	opts := createOptions{now: time.Now, nonce: generateNonce}
	for _, option := range options {
		if option != nil {
			option(&opts)
		}
	}

	payload := map[string]interface{}{
		"mchKey":     cfg.MerchantID,
		"product":    cfg.Product,
		"mchOrderNo": mchOrderNo,
		"amount":     input.AmountCents,
		"nonce":      opts.nonce(),
		"timestamp":  opts.now().UnixMilli(),
		"notifyUrl":  notifyURL,
	}
	if returnURL := common.PickFirstNonEmpty(input.ReturnURL, cfg.ReturnURL); returnURL != "" {
		payload["returnUrl"] = returnURL
	}
	if clientIP := strings.TrimSpace(input.ClientIP); clientIP != "" {
		payload["userIp"] = clientIP
	}
	if remark := strings.TrimSpace(input.Remark); remark != "" {
		payload["remark"] = remark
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
	if code := common.ReadString(raw, "code"); code != "200" {
		return nil, fmt.Errorf("%w: code=%s msg=%s", ErrResponseInvalid, code, common.ReadString(raw, "msg"))
	}
	data := common.ReadMap(raw, "data")
	if data == nil {
		return nil, fmt.Errorf("%w: missing data", ErrResponseInvalid)
	}
	result := &CreateResult{
		SerialOrderNo: common.ReadString(data, "serialOrderNo"),
		PayURL:        common.ReadString(common.ReadMap(data, "url"), "payUrl"),
		PayStatus:     strings.ToUpper(common.ReadString(data, "payStatus")),
		Raw:           data,
	}
	if result.SerialOrderNo == "" || result.PayURL == "" {
		return nil, fmt.Errorf("%w: missing serialOrderNo/payUrl", ErrResponseInvalid)
	}
	return result, nil
}

// ParseCallback 解析支付结果通知 JSON。数字按原文保留，保证验签与网关一致。
func ParseCallback(body []byte) (*CallbackData, error) {
	raw, err := decodeJSON(body)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty callback payload", ErrResponseInvalid)
	}
	return &CallbackData{
		Raw:           raw,
		Sign:          common.ReadString(raw, "sign"),
		MerchantID:    common.ReadString(raw, "mchKey"),
		MchOrderNo:    common.ReadString(raw, "mchOrderNo"),
		SerialOrderNo: common.ReadString(raw, "serialOrderNo"),
		PayStatus:     strings.ToUpper(common.ReadString(raw, "payStatus")),
		Amount:        common.ReadString(raw, "amount"),
		RealAmount:    common.ReadString(raw, "realAmount"),
		PayTime:       common.ReadString(raw, "payTime"),
	}, nil
}

// VerifyCallback 校验通知签名与商户号。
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
	// 文档：签名摘要不区分大小写。
	if !strings.EqualFold(Sign(data.Raw, cfg.MerchantKey), data.Sign) {
		return fmt.Errorf("%w: sign mismatch", ErrSignatureInvalid)
	}
	if data.MerchantID != cfg.MerchantID {
		return fmt.Errorf("%w: mchKey mismatch", ErrSignatureInvalid)
	}
	if data.MchOrderNo == "" || data.SerialOrderNo == "" {
		return fmt.Errorf("%w: missing mchOrderNo/serialOrderNo", ErrResponseInvalid)
	}
	return nil
}

// ToPaymentStatus 把天枢支付订单状态映射为系统支付状态。
// 只有 SUCCESS 视为支付成功；TEST（测试冲正）等未知状态保持待支付，不推进订单。
func ToPaymentStatus(payStatus string) string {
	switch strings.ToUpper(strings.TrimSpace(payStatus)) {
	case PayStatusSuccess:
		return constants.PaymentStatusSuccess
	case PayStatusFail, PayStatusException, PayStatusClose:
		return constants.PaymentStatusFailed
	case PayStatusTimeout:
		return constants.PaymentStatusExpired
	default:
		return constants.PaymentStatusPending
	}
}

// ParsePayTime 解析回调 payTime（yyyy/MM/dd HH:mm:ss，按服务器本地时区）。
func ParsePayTime(raw string) *time.Time {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil
	}
	parsed, err := time.ParseInLocation(payTimeLayout, text, time.Local)
	if err != nil {
		return nil
	}
	return &parsed
}

func generateNonce() string {
	buf := make([]byte, defaultNonceByteCount)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(buf)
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
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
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
