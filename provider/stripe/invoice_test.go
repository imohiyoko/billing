package stripe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

const (
	newInvoice = `{"id":"in_1","number":"A-1","status":"paid","currency":"jpy","customer":"cus_1","total":1100,"created":1798329000,
 "effective_at":null,"status_transitions":{"finalized_at":1798329600,"paid_at":1798329700},
 "total_taxes":[{"amount":100,"taxable_amount":1000,"tax_behavior":"exclusive","type":"tax_rate_details","tax_rate_details":{"tax_rate":"txr_1"}}],
 "parent":{"type":"subscription_details","subscription_details":{"subscription":"sub_1","metadata":{"org_id":"org_1"}}}}`
	oldInvoice = `{"id":"in_1","number":"A-1","status":"paid","currency":"jpy","customer":"cus_1","total":1100,"created":1798329000,
 "status_transitions":{"finalized_at":1798329600,"paid_at":1798329700},"subscription":"sub_1","subscription_details":{"metadata":{"org_id":"org_1"}},
 "total_tax_amounts":[{"amount":100,"taxable_amount":1000,"inclusive":false,"tax_rate":"txr_1"}]}`
	note = `{"id":"cn_1","number":"A-1-CN-01","invoice":"in_1","status":"issued","currency":"jpy","customer":"cus_1","total":1100,"created":1798329800,
 "total_taxes":[{"amount":100,"taxable_amount":1000,"tax_behavior":"inclusive","tax_rate_details":{"tax_rate":"txr_1"}}]}`
)

func parseInvoice(t *testing.T, typ, object string) []billing.InvoiceSnapshot {
	t.Helper()
	body := `{"id":"evt_1","type":"` + typ + `","created":1798329600,"data":{"object":` + object + `}}`
	p := &Provider{WebhookSecret: "whsec_test", Now: func() time.Time { return now }}
	snaps, err := p.ParseInvoiceWebhook(http.Header{"Stripe-Signature": {sign("whsec_test", now, body)}}, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return snaps
}

func TestParseInvoiceWebhook(t *testing.T) {
	tax := billing.TaxLine{RateID: "txr_1", Taxable: 1000, Amount: 100}
	for name, object := range map[string]string{"new api": newInvoice, "old api": oldInvoice} {
		snaps := parseInvoice(t, "invoice.paid", object)
		if len(snaps) != 1 {
			t.Fatalf("%s: %v", name, snaps)
		}
		if s := snaps[0]; s.ProviderID != "in_1" || s.SubscriptionID != "sub_1" || s.Metadata["org_id"] != "org_1" || s.Status != billing.InvoicePaid ||
			s.Total != 1100 || len(s.Taxes) != 1 || s.Taxes[0] != tax || s.IssuedAt.Unix() != 1798329600 || s.PaidAt.Unix() != 1798329700 || s.Unissued {
			t.Errorf("%s = %+v", name, s)
		}
	}
	tax.Inclusive = true
	if s := parseInvoice(t, "credit_note.created", note); len(s) != 1 || s[0].Kind != billing.InvoiceCredit || s[0].OriginalID != "in_1" ||
		s[0].Total != 1100 || s[0].Taxes[0] != tax || s[0].Status != billing.InvoiceIssued {
		t.Errorf("credit note = %+v", s)
	}
	for typ, object := range map[string]string{
		"invoice.created":               `{"id":"in_1","status":"draft"}`,
		"invoice.upcoming":              `{"status":"draft"}`,
		"invoice_payment.paid":          `{"id":"inpay_1","status":"paid"}`,
		"customer.subscription.updated": `{"id":"sub_1"}`,
	} {
		if s := parseInvoice(t, typ, object); len(s) != 0 {
			t.Errorf("%s = %+v", typ, s)
		}
	}
}

func TestListInvoicesAndURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/invoices":
			if r.URL.Query().Get("created[gte]") != "1793145600" { // 60 日前
				t.Errorf("query = %s", r.URL.RawQuery)
			}
			w.Write([]byte(`{"data":[` + newInvoice + `,{"id":"in_2","status":"draft"},{"id":"in_3","status":"weird"}],"has_more":false}`))
		case "/v1/credit_notes":
			w.Write([]byte(`{"data":[` + note + `],"has_more":false}`))
		case "/v1/invoices/in_1":
			w.Write([]byte(strings.Replace(newInvoice, "{", `{"invoice_pdf":"https://pay.stripe.com/in_1.pdf",`, 1)))
		case "/v1/credit_notes/cn_1":
			w.Write([]byte(`{"id":"cn_1","pdf":"https://pay.stripe.com/cn_1.pdf"}`))
		default:
			t.Errorf("unexpected %s", r.URL)
		}
	}))
	defer srv.Close()
	p := &Provider{SecretKey: "rk", APIBase: srv.URL, Client: srv.Client()}
	var ids []string
	errs := 0
	err := p.ListInvoices(context.Background(), now, func(s billing.InvoiceSnapshot, err error) {
		if err != nil {
			errs++
			return
		}
		ids = append(ids, s.ProviderID)
	})
	if err != nil || errs != 1 || strings.Join(ids, ",") != "in_1,cn_1" {
		t.Fatalf("ids = %v errs = %d err = %v", ids, errs, err)
	}
	sub, meta, err := p.InvoiceOwner(context.Background(), billing.InvoiceSnapshot{Kind: billing.InvoiceCredit, ProviderID: "cn_1", OriginalID: "in_1"})
	if err != nil || sub != "sub_1" || meta["org_id"] != "org_1" {
		t.Errorf("owner = %q %v %v", sub, meta, err)
	}
	for kind, id := range map[billing.InvoiceKind]string{billing.InvoiceBill: "in_1", billing.InvoiceCredit: "cn_1"} {
		if u, err := p.InvoiceURL(context.Background(), kind, id); err != nil || u != "https://pay.stripe.com/"+id+".pdf" {
			t.Errorf("%s: %q %v", id, u, err)
		}
	}
}

func TestCheckoutTax(t *testing.T) {
	var form url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		_, _ = w.Write([]byte(`{"url":"https://checkout"}`))
	}))
	defer srv.Close()
	keys := []string{"automatic_tax[enabled]", "subscription_data[default_tax_rates][0]", "tax_id_collection[enabled]", "customer_update[address]", "customer_update[name]"}
	for _, c := range []struct {
		name     string
		p        Provider
		customer string
		want     [5]string
	}{
		{"off", Provider{}, "cus_1", [5]string{}},
		{"automatic, new customer", Provider{AutomaticTax: true}, "", [5]string{"true"}},
		{"automatic, known customer", Provider{AutomaticTax: true}, "cus_1", [5]string{"true", "", "", "auto"}},
		{"rates and tax id", Provider{TaxRates: []string{"txr_1"}, CollectTaxID: true}, "cus_1", [5]string{"", "txr_1", "true", "auto", "auto"}},
	} {
		c.p.SecretKey, c.p.APIBase, c.p.Client = "sk", srv.URL, srv.Client()
		if _, err := c.p.CreateCheckout(context.Background(), billing.ProviderCheckout{PriceID: "p", Quantity: 1, CustomerID: c.customer}); err != nil {
			t.Fatal(err)
		}
		for i, k := range keys {
			if form.Get(k) != c.want[i] {
				t.Errorf("%s: %s = %q, want %q", c.name, k, form.Get(k), c.want[i])
			}
		}
	}
}
