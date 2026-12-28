package main

import (
	"testing"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/provider/stripe"
)

func TestLoadTax(t *testing.T) {
	load := func(kv ...string) (config, error) {
		m := map[string]string{"BILLING_CATALOG": "c.json", "STRIPE_WEBHOOK_SECRET": "whsec", "BILLING_SINK": "none"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return load(func(k string) string { return m[k] })
	}
	c, err := load()
	if p := c.providers[0].(*stripe.Provider); err != nil || c.issuer != nil || p.AutomaticTax || p.CollectTaxID || len(p.TaxRates) != 0 {
		t.Fatalf("default: %+v %v", c, err)
	}
	c, err = load("STRIPE_TAX_RATES", "txr_1, txr_2", "STRIPE_TAX_ID_COLLECTION", "true", "BILLING_ISSUER_NAME", "売り手", "BILLING_ISSUER_SINCE", "2026-12-01",
		"BILLING_ISSUER_REGISTRATION_NUMBER", "T1234567890123", "BILLING_ISSUER_TAX_RATE", "10")
	if err != nil {
		t.Fatal(err)
	}
	if p := c.providers[0].(*stripe.Provider); len(p.TaxRates) != 2 || p.TaxRates[1] != "txr_2" || !p.CollectTaxID ||
		c.issuer.TaxRateBps != 1000 || c.issuer.Rounding != billing.RoundFloor ||
		c.issuer.Since.Unix() != 1796050800 {
		t.Fatalf("%+v %+v", p, c.issuer)
	}
	for name, kv := range map[string][]string{
		"both taxes":       {"STRIPE_AUTOMATIC_TAX", "true", "STRIPE_TAX_RATES", "txr_1"},
		"bad bool":         {"STRIPE_AUTOMATIC_TAX", "sure"},
		"rate only":        {"BILLING_ISSUER_TAX_RATE", "10"},
		"number, no rate":  {"BILLING_ISSUER_SINCE", "2026-12-01", "BILLING_ISSUER_NAME", "a", "BILLING_ISSUER_REGISTRATION_NUMBER", "T1234567890123"},
		"bad rate":         {"BILLING_ISSUER_SINCE", "2026-12-01", "BILLING_ISSUER_NAME", "a", "BILLING_ISSUER_TAX_RATE", "10%"},
		"no start date":    {"BILLING_ISSUER_NAME", "a"},
		"bad start date":   {"BILLING_ISSUER_NAME", "a", "BILLING_ISSUER_SINCE", "12/1"},
		"unknown rounding": {"BILLING_ISSUER_SINCE", "2026-12-01", "BILLING_ISSUER_NAME", "a", "BILLING_ISSUER_TAX_ROUNDING", "up"},
	} {
		if _, err := load(kv...); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
