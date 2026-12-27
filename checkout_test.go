package billing_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

type nonCheckout struct{}

func (nonCheckout) Name() string                       { return "payjp" }
func (nonCheckout) Capabilities() billing.Capabilities { return billing.Capabilities{} }
func (nonCheckout) ParseWebhook(http.Header, []byte) ([]billing.Snapshot, error) {
	return nil, nil
}

type checkoutProvider struct {
	nonCheckout
	got billing.ProviderCheckout
}

func (c *checkoutProvider) Name() string { return "stripe" }
func (c *checkoutProvider) CreateCheckout(_ context.Context, req billing.ProviderCheckout) (string, error) {
	c.got = req
	return "https://pay/checkout", nil
}
func (c *checkoutProvider) CreatePortal(_ context.Context, customerID, _ string) (string, error) {
	return "https://pay/portal/" + customerID, nil
}

func TestCheckout(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	fc := &checkoutProvider{}
	providers := map[string]billing.Provider{"stripe": fc, "payjp": nonCheckout{}}
	req := billing.CheckoutRequest{Provider: "stripe", PlanID: "pro", Quantity: 5, OrgID: "org_1",
		SuccessURL: "https://ok", CancelURL: "https://ng",
		CustomerRefs:     []billing.ExternalRef{{System: "salesforce", Kind: "account", ID: "001"}},
		SubscriptionRefs: []billing.ExternalRef{{System: "salesforce", Kind: "opportunity", ID: "006"}}}

	u, err := e.svc.Checkout(ctx, providers, req)
	if err != nil || u != "https://pay/checkout" {
		t.Fatalf("%q %v", u, err)
	}
	g := fc.got
	if g.PriceID != "price_pro" || g.Quantity != 5 || g.CustomerID != "" || g.ClientReference != "org_1" ||
		g.Metadata["org_id"] != "org_1" || g.Metadata["payer_org_id"] != "org_1" ||
		g.Metadata["customer_ref.salesforce.account"] != "001" || g.Metadata["subscription_ref.salesforce.opportunity"] != "006" {
		t.Fatalf("checkout = %+v", g)
	}

	// 顧客ができた後は、同じ決済サービスの顧客で作る
	snap := billing.Snapshot{Provider: "stripe", EventID: "evt_c", OccurredAt: e.now.Add(time.Hour), SubscriptionID: "sub_1",
		CustomerID: "cus_1", PriceID: "price_pro", Quantity: 5, State: billing.SubActive, Metadata: map[string]string{"org_id": "org_1"}}
	if err := e.svc.Apply(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Checkout(ctx, providers, req); err != nil || fc.got.CustomerID != "cus_1" {
		t.Fatalf("reuse customer: %+v %v", fc.got, err)
	}
	if u, err := e.svc.Portal(ctx, providers, "stripe", "org_1", "https://back"); err != nil || u != "https://pay/portal/cus_1" {
		t.Fatalf("portal: %q %v", u, err)
	}

	for name, c := range map[string]struct {
		mut  func(*billing.CheckoutRequest)
		want error
	}{
		"unknown provider": {func(r *billing.CheckoutRequest) { r.Provider = "nope" }, billing.ErrInvalid},
		"no checkout":      {func(r *billing.CheckoutRequest) { r.Provider = "payjp" }, billing.ErrUnsupported},
		"no org":           {func(r *billing.CheckoutRequest) { r.OrgID = "" }, billing.ErrInvalid},
		"unknown plan":     {func(r *billing.CheckoutRequest) { r.PlanID = "nope" }, billing.ErrInvalid},
		"long ref key": {func(r *billing.CheckoutRequest) {
			r.CustomerRefs = []billing.ExternalRef{{System: strings.Repeat("s", 30), Kind: "account", ID: "1"}}
		}, billing.ErrInvalid},
		"empty ref": {func(r *billing.CheckoutRequest) {
			r.SubscriptionRefs = []billing.ExternalRef{{System: "x"}}
		}, billing.ErrInvalid},
	} {
		r := req
		c.mut(&r)
		if _, err := e.svc.Checkout(ctx, providers, r); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := e.svc.Portal(ctx, providers, "stripe", "org_none", "https://back"); !errors.Is(err, billing.ErrNotFound) {
		t.Errorf("portal without customer: %v", err)
	}
}
