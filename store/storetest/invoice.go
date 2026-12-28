package storetest

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

func testInvoices(t *testing.T, newStore func(*testing.T, *Clock) billing.Store) {
	ctx := context.Background()
	s := newStore(t, &Clock{T: t0})
	save := func(invs ...billing.Invoice) {
		t.Helper()
		err := s.UpdateInvoice(ctx, invs[0].ID, func(billing.Invoice, bool) ([]billing.Invoice, error) { return invs, nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	paid := t0.Add(time.Minute)
	full := billing.Invoice{ID: "payjp:ch_1", Provider: "payjp", ProviderID: "ch_1", Kind: billing.InvoiceBill, SubscriptionID: "payjp:sub_1",
		OrgID: "org_1", PayerOrgID: "org_pay", Status: billing.InvoicePaid, Currency: "jpy", Total: 1100, Tax: 100,
		Taxes:    []billing.TaxLine{{RateBps: 1000, Taxable: 1000, Amount: 100, Inclusive: true}},
		IssuedAt: t0, PaidAt: &paid, OccurredAt: t0, SelfIssued: true, IssuerName: "売り手", Description: "Pro", Refunded: 100}
	credit := billing.Invoice{ID: "payjp:ch_1:refund:100", Kind: billing.InvoiceCredit, OriginalID: full.ID, PayerOrgID: "org_pay",
		IssuedAt: t0.Add(time.Hour), OccurredAt: t0, SelfIssued: true}
	save(full, credit)

	// 番号は種類ごとに 1 から振り、書き直しても変わらない
	got, ok, err := s.Invoice(ctx, full.ID)
	full.Number = "INV-000001"
	if err != nil || !ok || !reflect.DeepEqual(got, full) {
		t.Fatalf("read = %+v %v %v\nwant %+v", got, ok, err, full)
	}
	save(got)
	if got, _, _ := s.Invoice(ctx, full.ID); got.Number != "INV-000001" {
		t.Fatalf("number changed to %q", got.Number)
	}
	if got, _, _ := s.Invoice(ctx, credit.ID); got.Number != "CN-000001" {
		t.Fatalf("credit note number = %q", got.Number)
	}
	if _, ok, err := s.Invoice(ctx, "payjp:none"); ok || err != nil {
		t.Fatalf("unknown invoice: %v %v", ok, err)
	}

	// 失敗したら何も残さず、番号も進めない
	boom := errors.New("boom")
	err = s.UpdateInvoice(ctx, "payjp:ch_x", func(_ billing.Invoice, found bool) ([]billing.Invoice, error) {
		if found {
			t.Error("found an unknown invoice")
		}
		return []billing.Invoice{{ID: "payjp:ch_x", SelfIssued: true}}, boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}

	// 同時に発行しても番号は重ならず、抜けない
	var wg sync.WaitGroup
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		wg.Go(func() {
			err := s.UpdateInvoice(ctx, "p:"+id, func(billing.Invoice, bool) ([]billing.Invoice, error) {
				return []billing.Invoice{{ID: "p:" + id, Kind: billing.InvoiceBill, PayerOrgID: "org_2", IssuedAt: t0, SelfIssued: true}}, nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	// 決済サービスが発行したものには番号を振らない
	save(billing.Invoice{ID: "stripe:in_1", Kind: billing.InvoiceBill, PayerOrgID: "org_2", IssuedAt: t0.Add(-time.Hour)})

	list := func(f billing.InvoiceFilter) (ids []string) {
		t.Helper()
		if f.Limit == 0 {
			f.Limit = 100
		}
		invs, err := s.Invoices(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, inv := range invs {
			ids = append(ids, inv.ID)
		}
		return ids
	}
	numbers := map[string]bool{}
	invs, err := s.Invoices(ctx, billing.InvoiceFilter{PayerOrgID: "org_2", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, inv := range invs {
		numbers[inv.Number] = true
	}
	for _, n := range []string{"", "INV-000002", "INV-000003", "INV-000004", "INV-000005", "INV-000006"} {
		if !numbers[n] {
			t.Errorf("no invoice numbered %q in %v", n, numbers)
		}
	}
	for _, c := range []struct {
		name string
		f    billing.InvoiceFilter
		want []string
	}{
		{"payer", billing.InvoiceFilter{PayerOrgID: "org_pay"}, []string{credit.ID, full.ID}},
		{"page 1", billing.InvoiceFilter{PayerOrgID: "org_2", Limit: 3}, []string{"p:e", "p:d", "p:c"}},
		{"page 2", billing.InvoiceFilter{PayerOrgID: "org_2", After: "p:c"}, []string{"p:b", "p:a", "stripe:in_1"}},
		{"from", billing.InvoiceFilter{From: t0.Add(time.Hour)}, []string{credit.ID}},
		{"to", billing.InvoiceFilter{To: t0}, []string{"stripe:in_1"}},
		{"unknown cursor", billing.InvoiceFilter{After: "nope"}, nil},
	} {
		if got := list(c.f); !slicesEqual(got, c.want) {
			t.Errorf("%s = %v, want %v", c.name, got, c.want)
		}
	}
	if n := len(list(billing.InvoiceFilter{})); n != 8 {
		t.Errorf("all = %d", n)
	}
}
