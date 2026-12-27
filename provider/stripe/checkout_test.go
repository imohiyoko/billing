package stripe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/imohiyoko/billing"
)

func TestCheckoutAndPortal(t *testing.T) {
	var form url.Values
	var path, auth string
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form, path, auth = r.PostForm, r.URL.Path, r.Header.Get("Authorization")
		if fail {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"No such price"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"cs_1","url":"https://checkout.stripe.com/c/pay/cs_1"}`))
	}))
	defer srv.Close()
	p := &Provider{SecretKey: "sk_test", APIBase: srv.URL, Client: srv.Client()}
	ctx := context.Background()

	u, err := p.CreateCheckout(ctx, billing.ProviderCheckout{PriceID: "price_pro", Quantity: 3, CustomerID: "cus_1",
		SuccessURL: "https://app.example/ok", CancelURL: "https://app.example/ng", ClientReference: "org_pay",
		Metadata: map[string]string{"org_id": "org_1", "customer_ref.salesforce.account": "001"}})
	if err != nil || u != "https://checkout.stripe.com/c/pay/cs_1" {
		t.Fatalf("%q %v", u, err)
	}
	if path != "/v1/checkout/sessions" || auth != "Bearer sk_test" || form.Get("mode") != "subscription" ||
		form.Get("line_items[0][price]") != "price_pro" || form.Get("line_items[0][quantity]") != "3" ||
		form.Get("customer") != "cus_1" || form.Get("client_reference_id") != "org_pay" ||
		form.Get("subscription_data[metadata][org_id]") != "org_1" ||
		form.Get("subscription_data[metadata][customer_ref.salesforce.account]") != "001" {
		t.Fatalf("path=%s form=%v", path, form)
	}

	if form.Get("line_items[1][price]") != "" {
		t.Fatalf("second item without machine seats: %v", form)
	}
	if _, err := p.CreateCheckout(ctx, billing.ProviderCheckout{PriceID: "price_pro", Quantity: 3, MachinePriceID: "price_sa",
		MachineQuantity: 2, SuccessURL: "https://app.example/ok", CancelURL: "https://app.example/ng"}); err != nil {
		t.Fatal(err)
	}
	if form.Get("line_items[1][price]") != "price_sa" || form.Get("line_items[1][quantity]") != "2" {
		t.Fatalf("machine seats item: %v", form)
	}

	u, err = p.CreatePortal(ctx, "cus_1", "https://app.example/back")
	if err != nil || path != "/v1/billing_portal/sessions" || form.Get("customer") != "cus_1" || form.Get("return_url") != "https://app.example/back" {
		t.Fatalf("portal: %q %v %s %v", u, err, path, form)
	}

	fail = true
	if _, err := p.CreatePortal(ctx, "cus_1", "x"); err == nil || !strings.Contains(err.Error(), "No such price") {
		t.Fatalf("error: %v", err)
	}
	if _, err := (&Provider{}).CreatePortal(ctx, "cus_1", "x"); err == nil {
		t.Fatal("no secret key accepted")
	}
}
