package stripe

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

// TestStripeMock は、送る内容を Stripe の公式の API の定義と照らす。stripe-mock（https://github.com/stripe/stripe-mock）は、
// 定義に無い項目や、形の違う値を断る。返る中身は見本なので、状態の移り変わりは確かめられない（それは live_test.go）。
//
//	go run github.com/stripe/stripe-mock@v0.208.0 -http-port 12111 &   # 待ち受けが始まってから、次を動かす
//	BILLING_TEST_STRIPE_MOCK=http://127.0.0.1:12111 go test ./provider/stripe
func TestStripeMock(t *testing.T) {
	base := os.Getenv("BILLING_TEST_STRIPE_MOCK")
	if base == "" {
		t.Skip("BILLING_TEST_STRIPE_MOCK is not set")
	}
	ctx := context.Background()
	taxed := &Provider{SecretKey: "sk_test_123", APIBase: base, TaxRates: []string{"txr_1"}}
	auto := &Provider{SecretKey: "sk_test_123", APIBase: base, AutomaticTax: true, CollectTaxID: true}
	meta := map[string]string{billing.MetaOrgID: "org_1", billing.MetaPayerOrgID: "org_1", "customer_ref.salesforce.account": "001"}
	for name, p := range map[string]*Provider{"tax rates": taxed, "automatic tax": auto} {
		for _, customer := range []string{"", "cus_1"} {
			if _, err := p.CreateCheckout(ctx, billing.ProviderCheckout{PriceID: "price_1", Quantity: 3, MachinePriceID: "price_2", MachineQuantity: 2,
				UsagePriceID: "price_3", CustomerID: customer, SuccessURL: "https://app.example/ok", CancelURL: "https://app.example/ng",
				Metadata: meta, ClientReference: "org_1"}); err != nil {
				t.Errorf("%s: checkout: %v", name, err)
			}
			if _, err := p.CreateCreditCheckout(ctx, billing.ProviderCreditCheckout{PriceID: "price_1", Quantity: 2, Coupon: "PRO10", CustomerID: customer,
				SuccessURL: "https://app.example/ok", CancelURL: "https://app.example/ng", Metadata: meta, ClientReference: "org_1"}); err != nil {
				t.Errorf("%s: credit checkout: %v", name, err)
			}
		}
	}
	p := taxed
	if _, err := p.CreatePortal(ctx, "cus_1", "https://app.example/"); err != nil {
		t.Errorf("portal: %v", err)
	}

	// 見本の中身を、今の API の版の形のまま読めること
	n := 0
	if err := p.ListSubscriptions(ctx, func(s billing.Snapshot, err error) {
		n++
		if err != nil || s.SubscriptionID == "" || s.CustomerID == "" || s.PriceID == "" || s.PeriodEnd.IsZero() {
			t.Errorf("subscription = %+v %v", s, err)
		}
	}); err != nil || n == 0 {
		t.Errorf("subscriptions: %d %v", n, err)
	}
	if s, err := p.ReadSubscription(ctx, "sub_1"); err != nil || s.PriceID == "" || s.PeriodEnd.IsZero() {
		t.Errorf("subscription = %+v %v", s, err)
	}
	if err := p.ListInvoices(ctx, time.Now(), func(s billing.InvoiceSnapshot, err error) {
		if err != nil || s.ProviderID == "" || s.CustomerID == "" || s.Currency == "" {
			t.Errorf("invoice = %+v %v", s, err)
		}
	}); err != nil {
		t.Errorf("invoices: %v", err)
	}
	if err := p.ListCredits(ctx, time.Now(), func(billing.CreditSnapshot, error) {}); err != nil {
		t.Errorf("credits: %v", err)
	}
	if _, _, err := p.InvoiceOwner(ctx, billing.InvoiceSnapshot{Kind: billing.InvoiceBill, ProviderID: "in_1"}); err != nil {
		t.Errorf("invoice owner: %v", err)
	}
	if _, err := p.InvoiceURL(ctx, billing.InvoiceCredit, "cn_1"); err != nil { // 請求書の見本は下書きで、PDF が無い
		t.Errorf("credit note url: %v", err)
	}

	c := &Meters{Provider: p}
	if err := c.checkMeter(ctx, "unknown"); err == nil {
		t.Error("an unknown meter was accepted")
	}
	c.m["docs_units"], c.at = nil, time.Now() // 見本のメーターの名前は決まっていないので、確かめたことにする
	if err := c.ReportMeter(ctx, "cus_1", billing.MeterReport{ID: "r1", Meter: "docs_units", Units: 500, OccurredAt: time.Now()}); err != nil {
		t.Errorf("meter event: %v", err)
	}

	newWorld(t, "sk_test_123", base) // live_test.go の準備の呼び出し
}
