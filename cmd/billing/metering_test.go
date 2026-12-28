package main

import (
	"strings"
	"testing"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/provider/payjp"
	"github.com/imohiyoko/billing/provider/stripe"
)

func TestMeterReporters(t *testing.T) {
	load := func(provider string) *billing.StaticCatalog {
		c, err := billing.LoadCatalog(strings.NewReader(`{"prices":[{"provider":"` + provider + `","price":"u","plan":"p","role":"usage","meter":"m"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	with, without := &stripe.Provider{SecretKey: "rk"}, &stripe.Provider{}
	if m, err := meterReporters(load("stripe"), []billing.Provider{with}); err != nil || m["stripe"] == nil {
		t.Fatal(m, err)
	}
	for name, c := range map[string]struct {
		provider string
		ps       []billing.Provider
	}{
		"no secret key":  {"stripe", []billing.Provider{without}},
		"not configured": {"stripe", nil},
		"payjp":          {"payjp", []billing.Provider{&payjp.Provider{}, with}},
	} {
		if _, err := meterReporters(load(c.provider), c.ps); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	none, _ := billing.LoadCatalog(strings.NewReader(`{"prices":[]}`))
	if m, err := meterReporters(none, nil); err != nil || len(m) != 0 {
		t.Fatal(m, err)
	}
}
