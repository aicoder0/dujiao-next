package common

import (
	"fmt"
	"strings"

	"github.com/shopspring/decimal"
)

var centsPerUnit = decimal.NewFromInt(100)

// AmountToCents 把以元为单位的金额字符串转换为整数分。
// 金额必须为正且不超过两位小数，避免向以分计价的网关提交被截断的金额。
func AmountToCents(amount string) (int64, error) {
	value, err := decimal.NewFromString(strings.TrimSpace(amount))
	if err != nil {
		return 0, fmt.Errorf("invalid amount %q", amount)
	}
	if !value.IsPositive() {
		return 0, fmt.Errorf("amount must be positive: %q", amount)
	}
	cents := value.Mul(centsPerUnit)
	if !cents.Equal(cents.Truncate(0)) {
		return 0, fmt.Errorf("amount has more than 2 decimal places: %q", amount)
	}
	return cents.IntPart(), nil
}

// CentsToAmount 把整数分字符串转换为以元为单位的金额。
func CentsToAmount(cents string) (decimal.Decimal, error) {
	value, err := decimal.NewFromString(strings.TrimSpace(cents))
	if err != nil {
		return decimal.Zero, fmt.Errorf("invalid cents %q", cents)
	}
	if !value.Equal(value.Truncate(0)) {
		return decimal.Zero, fmt.Errorf("cents must be an integer: %q", cents)
	}
	return value.Div(centsPerUnit), nil
}
