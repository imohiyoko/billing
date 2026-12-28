package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/provider/stripe"
)

// loadStripeTax は Stripe の決済画面での税の扱いを読む。
func loadStripeTax(env func(string) string, p *stripe.Provider) error {
	for name, dst := range map[string]*bool{"STRIPE_AUTOMATIC_TAX": &p.AutomaticTax, "STRIPE_TAX_ID_COLLECTION": &p.CollectTaxID} {
		if v := env(name); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return fmt.Errorf("%s must be true or false (got %q)", name, v)
			}
			*dst = b
		}
	}
	for _, id := range strings.Split(env("STRIPE_TAX_RATES"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			p.TaxRates = append(p.TaxRates, id)
		}
	}
	if p.AutomaticTax && len(p.TaxRates) > 0 {
		return errors.New("STRIPE_AUTOMATIC_TAX and STRIPE_TAX_RATES cannot be used together")
	}
	return nil
}

// loadIssuer は billing が発行する請求書の発行者を読む。何も無ければ nil（発行しない）。
func loadIssuer(env func(string) string) (*billing.Issuer, error) {
	name, number := env("BILLING_ISSUER_NAME"), env("BILLING_ISSUER_REGISTRATION_NUMBER")
	rate, rounding := env("BILLING_ISSUER_TAX_RATE"), env("BILLING_ISSUER_TAX_ROUNDING")
	since := env("BILLING_ISSUER_SINCE")
	if name+number+rate+rounding+since == "" {
		return nil, nil
	}
	i := &billing.Issuer{Name: name, RegistrationNumber: number, Rounding: billing.Rounding(rounding)}
	if rounding == "" {
		i.Rounding = billing.RoundFloor
	}
	if since != "" {
		t, err := time.ParseInLocation("2006-01-02", since, time.FixedZone("JST", 9*60*60))
		if err != nil {
			return nil, fmt.Errorf("BILLING_ISSUER_SINCE must be a date such as 2026-12-01 (got %q)", since)
		}
		i.Since = t
	}
	if rate != "" {
		bps, err := billing.ParsePercent(rate)
		if err != nil {
			return nil, fmt.Errorf("BILLING_ISSUER_TAX_RATE: %w", err)
		}
		i.TaxRateBps = bps
	}
	if err := i.Validate(); err != nil {
		return nil, fmt.Errorf("BILLING_ISSUER_*: %w", err)
	}
	return i, nil
}
