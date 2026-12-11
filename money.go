// Money type. Currency appended exactly once, only in String().
package main

import (
	"strconv"
	"strings"
)

type Money struct {
	Amount   string
	Currency string
}

func (m Money) Valid() bool {
	if m.Amount == "" || m.Currency == "" {
		return false
	}
	switch m.Amount {
	case "0", "0.0", "0.00", "0.000":
		return false
	}
	return true
}

func (m Money) String() string {
	if !m.Valid() {
		return "?"
	}
	return m.Amount + " " + m.Currency
}

func (m Money) AmountFloat() float64 {
	f, _ := strconv.ParseFloat(m.Amount, 64)
	return f
}

type moneyValueConstraint struct {
	Typename string `json:"__typename"`
	Value    struct {
		Amount       string `json:"amount"`
		CurrencyCode string `json:"currencyCode"`
	} `json:"value"`
}

func (c *moneyValueConstraint) ToMoney() (Money, bool) {
	if c == nil {
		return Money{}, false
	}
	m := Money{
		Amount:   strings.TrimSpace(c.Value.Amount),
		Currency: strings.TrimSpace(c.Value.CurrencyCode),
	}
	return m, m.Valid()
}

type proposalPriceFields struct {
	CheckoutTotal                  *moneyValueConstraint `json:"checkoutTotal"`
	Total                          *moneyValueConstraint `json:"total"`
	SubtotalBeforeTaxesAndShipping *moneyValueConstraint `json:"subtotalBeforeTaxesAndShipping"`
	SubtotalBeforeReductions       *moneyValueConstraint `json:"subtotalBeforeReductions"`
}

func pickFromProposal(p proposalPriceFields) (Money, string, bool) {
	type cand struct {
		src string
		c   *moneyValueConstraint
	}
	for _, x := range []cand{
		{"checkoutTotal", p.CheckoutTotal},
		{"total", p.Total},
		{"subtotalBeforeTaxesAndShipping", p.SubtotalBeforeTaxesAndShipping},
		{"subtotalBeforeReductions", p.SubtotalBeforeReductions},
	} {
		if m, ok := x.c.ToMoney(); ok {
			return m, x.src, true
		}
	}
	return Money{}, "", false
}
