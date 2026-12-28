package httpapi_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/httpapi"
	"github.com/imohiyoko/billing/provider/stripe"
	"github.com/imohiyoko/billing/store/memory"
)

// 偽の Stripe で、クレジットの購入から、使用、残高、請求書、返金までを通す。
func TestCreditsEndToEnd(t *testing.T) {
	var form url.Values
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		_, _ = io.WriteString(w, `{"url":"https://checkout.stripe.com/c/pay/cs_1"}`)
	}))
	defer fake.Close()
	cat, err := billing.LoadCatalog(strings.NewReader(`{"operations":[{"operation":"agent","meter":"units","units":50}],
		"credits":[{"credit":"1k","provider":"stripe","price":"price_1k","meter":"units","units":1000}]}`))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	p := &stripe.Provider{WebhookSecret: "whsec", SecretKey: "sk", APIBase: fake.URL, Now: clock}
	svc := &billing.Service{Store: memory.New(), Catalog: cat, Sink: &rec{}, Now: clock}
	auth := fakeAuth{
		"org1":  {ID: "u1", OrgID: "org_1", Scopes: []string{httpapi.ScopeUsageRead, httpapi.ScopeCheckout}},
		"org2":  {ID: "u2", OrgID: "org_2", Scopes: []string{httpapi.ScopeUsageRead, httpapi.ScopeCheckout}},
		"usage": {ID: "sa", Scopes: []string{httpapi.ScopeUsage}},
	}
	h := httpapi.Handler(svc, []billing.Provider{p}, httpapi.Options{Authenticators: []httpapi.Authenticator{auth}})
	call := func(method, path, token, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, w.Code, w.Body, want)
		}
		return strings.TrimSpace(w.Body.String())
	}
	webhook := func(typ string, object any) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"id": "evt", "type": typ, "created": now.Unix(), "data": map[string]any{"object": object}})
		mac := hmac.New(sha256.New, []byte("whsec"))
		fmt.Fprintf(mac, "%d.%s", now.Unix(), b)
		req := httptest.NewRequest("POST", "/webhooks/stripe", strings.NewReader(string(b)))
		req.Header.Set("Stripe-Signature", fmt.Sprintf("t=%d,v1=%s", now.Unix(), hex.EncodeToString(mac.Sum(nil))))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("webhook %s = %d %s", typ, w.Code, w.Body)
		}
	}

	buy := `{"provider":"stripe","credit":"1k","quantity":2,"org_id":"org_1","success_url":"https://ok","cancel_url":"https://ng"}`
	call("POST", "/v1/credits/checkout", "usage", buy, http.StatusForbidden)
	call("POST", "/v1/credits/checkout", "org2", buy, http.StatusForbidden)
	if got := call("POST", "/v1/credits/checkout", "org1", buy, 200); got != `{"url":"https://checkout.stripe.com/c/pay/cs_1"}` {
		t.Fatal(got)
	}
	meta, invoiceMeta := map[string]string{}, map[string]string{}
	for k := range form {
		if m, ok := strings.CutPrefix(k, "metadata["); ok {
			meta[strings.TrimSuffix(m, "]")] = form.Get(k)
		}
		if m, ok := strings.CutPrefix(k, "invoice_creation[invoice_data][metadata]["); ok {
			invoiceMeta[strings.TrimSuffix(m, "]")] = form.Get(k)
		}
	}
	session := map[string]any{"id": "cs_1", "mode": "payment", "payment_status": "paid", "payment_intent": "pi_1", "customer": "cus_1",
		"amount_total": 2200, "currency": "jpy", "metadata": meta}
	webhook("checkout.session.completed", session)
	webhook("checkout.session.completed", session) // 再送
	webhook("invoice.paid", map[string]any{"id": "in_1", "status": "paid", "currency": "jpy", "customer": "cus_other", "total": 2200, "metadata": invoiceMeta})
	if inv, ok, _ := svc.Store.Invoice(t.Context(), "stripe:in_1"); !ok || inv.OrgID != "org_1" || inv.PayerOrgID != "org_1" {
		t.Fatalf("invoice = %+v", inv)
	}

	now = now.Add(time.Hour)
	use := `{"events":[{"event_id":"1","org_id":"org_1","operation":"agent","quantity":30},{"event_id":"2","org_id":"org_1","operation":"agent","quantity":20}]}`
	if got := call("POST", "/v1/usage", "usage", use, 200); got != `{"results":[{"event_id":"1","status":"recorded","units":1500,"credit_units":1500},`+
		`{"event_id":"2","status":"recorded","units":1000,"credit_units":500,"uncovered_units":500}]}` {
		t.Fatal(got)
	}
	call("GET", "/v1/credits?org_id=org_1", "org2", "", http.StatusForbidden)
	want := `{"meters":[{"meter":"units","allowed":false,"postpaid":false,"remaining_units":0,"paid_units":0,"free_units":0,"credits":[` +
		`{"id":"stripe:pi_1","kind":"paid","units":2000,"used_units":2000,"refunded_units":0,"remaining_units":0,` +
		`"starts_at":"2026-12-28T10:00:00Z","expires_at":"2027-06-26T10:00:00Z"}]}],"org_id":"org_1"}`
	if got := call("GET", "/v1/credits", "org1", "", 200); got != want {
		t.Fatal(got)
	}

	session["id"], session["payment_intent"] = "cs_2", "pi_2"
	webhook("checkout.session.completed", session)
	webhook("charge.refunded", map[string]any{"payment_intent": "pi_2", "amount": 2200, "amount_refunded": 1100})
	if got := call("GET", "/v1/credits", "org1", "", 200); !strings.Contains(got, `"allowed":true,"postpaid":false,"remaining_units":1000,"paid_units":1000`) {
		t.Fatal(got)
	}
}
