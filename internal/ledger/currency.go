package ledger

import "strings"

// exponents are the decimal places of the currencies the app knows (ISO 4217). An amount is stored in the minor unit
// of its currency (VND has none, USD has cents).
var exponents = map[string]int{
	"VND": 0, "JPY": 0, "KRW": 0, "USD": 2, "EUR": 2, "GBP": 2, "AUD": 2, "CAD": 2, "SGD": 2, "CNY": 2, "THB": 2,
	"CHF": 2, "HKD": 2, "NZD": 2, "MYR": 2, "IDR": 2, "PHP": 2, "INR": 2, "TWD": 2,
}

// Exponent returns the decimal places of a currency and whether the currency is known.
func Exponent(code string) (int, bool) {
	e, ok := exponents[strings.ToUpper(code)]
	return e, ok
}

// Known reports whether the currency is one the app knows.
func Known(code string) bool {
	_, ok := exponents[code]
	return ok
}

// Codes lists the known currencies.
func Codes() []string {
	out := make([]string, 0, len(exponents))
	for c := range exponents {
		out = append(out, c)
	}
	return out
}
