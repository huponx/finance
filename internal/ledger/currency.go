package ledger

import "github.com/huponx/gocommon/currency"

// The table of currencies lives in gocommon/currency so every service shares it; these wrappers keep the names the
// finance code already uses.

// Exponent returns the decimal places of a currency and whether the currency is known.
func Exponent(code string) (int, bool) { return currency.Exponent(code) }

// Known reports whether the currency is one the app knows.
func Known(code string) bool { return currency.Known(code) }

// Codes lists the known currencies.
func Codes() []string { return currency.Codes() }
