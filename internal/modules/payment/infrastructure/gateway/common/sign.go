package common

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
)

// SignScalar 把待签名参数值格式化为字符串。
// nil、空字符串以及 map/切片等非标量值返回 false，表示该参数不参与签名。
// 字符串原样返回、不做 trim，与网关按原值签名保持一致；
// 回调 JSON 需用 json.Decoder.UseNumber 解码，保证数字按原文参与签名。
func SignScalar(value interface{}) (string, bool) {
	switch v := value.(type) {
	case nil:
		return "", false
	case string:
		return v, v != ""
	case json.Number:
		return v.String(), v.String() != ""
	case bool:
		return strconv.FormatBool(v), true
	case int:
		return strconv.Itoa(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	default:
		return "", false
	}
}

// SortedSignString 按参数名 ASCII 升序拼接 key=value&key=value，跳过 sign 与不参与签名的值。
func SortedSignString(params map[string]interface{}) string {
	keys := make([]string, 0, len(params))
	values := make(map[string]string, len(params))
	for key, value := range params {
		if key == "sign" {
			continue
		}
		text, ok := SignScalar(value)
		if !ok {
			continue
		}
		keys = append(keys, key)
		values[key] = text
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+values[key])
	}
	return strings.Join(parts, "&")
}

// MD5Hex 返回小写十六进制 MD5 摘要。
func MD5Hex(text string) string {
	sum := md5.Sum([]byte(text))
	return hex.EncodeToString(sum[:])
}
