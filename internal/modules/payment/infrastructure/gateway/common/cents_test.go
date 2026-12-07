package common

import (
	"testing"

	"github.com/shopspring/decimal"
)

func TestAmountToCents(t *testing.T) {
	valid := map[string]int64{"10": 1000, "10.5": 1050, "10.50": 1050, "0.01": 1, " 199.99 ": 19999}
	for input, want := range valid {
		got, err := AmountToCents(input)
		if err != nil || got != want {
			t.Fatalf("AmountToCents(%q) = %d, %v; want %d", input, got, err, want)
		}
	}
	for _, input := range []string{"", "abc", "0", "-1", "10.005"} {
		if _, err := AmountToCents(input); err == nil {
			t.Fatalf("AmountToCents(%q) should fail", input)
		}
	}
}

func TestCentsToAmount(t *testing.T) {
	got, err := CentsToAmount("1999")
	if err != nil || !got.Equal(decimal.RequireFromString("19.99")) {
		t.Fatalf("CentsToAmount(1999) = %s, %v", got, err)
	}
	for _, input := range []string{"", "abc", "10.5"} {
		if _, err := CentsToAmount(input); err == nil {
			t.Fatalf("CentsToAmount(%q) should fail", input)
		}
	}
}

func TestSortedSignString(t *testing.T) {
	got := SortedSignString(map[string]interface{}{
		"b":      "2",
		"a":      int64(1),
		"sign":   "x",
		"empty":  "",
		"nil":    nil,
		"nested": map[string]interface{}{"k": "v"},
		"flag":   true,
	})
	if got != "a=1&b=2&flag=true" {
		t.Fatalf("SortedSignString = %q", got)
	}
}
