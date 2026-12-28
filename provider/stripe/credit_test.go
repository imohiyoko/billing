package stripe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

func TestCreditCheckoutForm(t *testing.T) {
	var form url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		_, _ = w.Write([]byte(`{"url":"https://checkout.stripe.com/c/pay/cs_1"}`))
	}))
	defer srv.Close()
	p := &Provider{SecretKey: "sk_test", APIBase: srv.URL, TaxRates: []string{"txr_1"}}
	req := billing.ProviderCreditCheckout{PriceID: "price_c", Quantity: 2, Coupon: "PRO", CustomerID: "cus_1", SuccessURL: "s", CancelURL: "c", ClientReference: "org_p",
		Metadata: map[string]string{"org_id": "org_1", "payer_org_id": "org_p", "credit_units": "200"}}
	if _, err := p.CreateCreditCheckout(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	want := url.Values{"mode": {"payment"}, "line_items[0][price]": {"price_c"}, "line_items[0][quantity]": {"2"}, "line_items[0][tax_rates][0]": {"txr_1"},
		"discounts[0][coupon]": {"PRO"}, "customer": {"cus_1"}, "client_reference_id": {"org_p"}, "success_url": {"s"}, "cancel_url": {"c"},
		"invoice_creation[enabled]": {"true"}, "invoice_creation[invoice_data][metadata][org_id]": {"org_1"},
		"invoice_creation[invoice_data][metadata][payer_org_id]": {"org_p"},
		"metadata[org_id]": {"org_1"}, "metadata[payer_org_id]": {"org_p"}, "metadata[credit_units]": {"200"}}
	if form.Encode() != want.Encode() {
		t.Fatalf("form = %v", form)
	}
	p.AutomaticTax, req.Untaxed, req.Coupon = true, true, ""
	if _, err := p.CreateCreditCheckout(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"line_items[0][tax_rates][0]", "automatic_tax[enabled]", "customer_update[address]", "discounts[0][coupon]"} {
		if form.Has(k) {
			t.Errorf("untaxed form has %s", k)
		}
	}
}

func TestParseCreditWebhook(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	p := &Provider{WebhookSecret: "whsec", Now: func() time.Time { return now }}
	parse := func(typ, object string) ([]billing.CreditSnapshot, error) {
		body := []byte(`{"id":"evt","type":"` + typ + `","created":1799999999,"data":{"object":` + object + `}}`)
		h := http.Header{}
		h.Set("Stripe-Signature", sign("whsec", now, string(body)))
		return p.ParseCreditWebhook(h, body)
	}
	session := func(mode, status, pi, units string, amount string) string {
		return `{"id":"cs_1","mode":"` + mode + `","payment_status":"` + status + `","payment_intent":` + pi + `,"customer":"cus_1","amount_total":` + amount +
			`,"currency":"jpy","metadata":{` + units + `}}`
	}
	units := `"credit_units":"100"`
	for name, c := range map[string]struct {
		typ, object string
		payment     string // 空なら無視する
	}{
		"paid":              {"checkout.session.completed", session("payment", "paid", `"pi_1"`, units, "1100"), "pi_1"},
		"paid later":        {"checkout.session.async_payment_succeeded", session("payment", "paid", `"pi_1"`, units, "1100"), "pi_1"},
		"free":              {"checkout.session.completed", session("payment", "no_payment_required", `null`, units, "0"), "cs_1"},
		"not yet paid":      {"checkout.session.completed", session("payment", "unpaid", `"pi_1"`, units, "1100"), ""},
		"subscription":      {"checkout.session.completed", session("subscription", "paid", `null`, units, "1100"), ""},
		"not credits":       {"checkout.session.completed", session("payment", "paid", `"pi_1"`, "", "1100"), ""},
		"expired":           {"checkout.session.expired", session("payment", "unpaid", `null`, units, "1100"), ""},
		"refund":            {"charge.refunded", `{"payment_intent":"pi_1","amount":1100,"amount_refunded":550}`, "pi_1"},
		"refund without pi": {"charge.refunded", `{"payment_intent":null,"amount":1100,"amount_refunded":550}`, ""},
	} {
		got, err := parse(c.typ, c.object)
		if err != nil || len(got) == 0 != (c.payment == "") || len(got) == 1 && got[0].PaymentID != c.payment {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
	if _, err := parse("checkout.session.completed", session("payment", "paid", `null`, units, "1100")); err == nil {
		t.Error("paid without a payment intent: no error")
	}
	if _, err := p.ParseCreditWebhook(http.Header{}, []byte(`{}`)); err == nil {
		t.Error("unsigned: no error")
	}
	got, _ := parse("charge.refunded", `{"payment_intent":"pi_1","amount":1100,"amount_refunded":550}`)
	if *got[0].Refund != (billing.CreditRefund{Refunded: 550, Total: 1100}) || got[0].OccurredAt.Unix() != 1799999999 || got[0].Purchase != nil {
		t.Fatalf("%+v", got[0])
	}
}

func TestListCredits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v1/checkout/sessions" || q.Get("status") != "complete" || q.Get("expand[]") != "data.payment_intent.latest_charge" {
			t.Errorf("%s %v", r.URL.Path, q)
		}
		_, _ = w.Write([]byte(`{"data":[
			{"id":"cs_0","mode":"subscription","payment_status":"paid"},
			{"id":"cs_1","mode":"payment","payment_status":"paid","created":5,"amount_total":1100,"metadata":{"credit_units":"100"},
			 "payment_intent":{"id":"pi_1","latest_charge":{"amount":1100,"amount_refunded":1100}}},
			{"id":"cs_2","mode":"payment","payment_status":"paid","amount_total":1100,"metadata":{"credit_units":"100"},"payment_intent":{}}]}`))
	}))
	defer srv.Close()
	p := &Provider{SecretKey: "sk_test", APIBase: srv.URL}
	var ok []billing.CreditSnapshot
	bad := 0
	if err := p.ListCredits(context.Background(), time.Now(), func(s billing.CreditSnapshot, err error) {
		if err != nil {
			bad++
			return
		}
		ok = append(ok, s)
	}); err != nil {
		t.Fatal(err)
	}
	if bad != 1 || len(ok) != 1 || ok[0].PaymentID != "pi_1" || ok[0].Refund.Refunded != 1100 || ok[0].Purchase.At.Unix() != 5 {
		t.Fatalf("%d %+v", bad, ok)
	}
}
