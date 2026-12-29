package httpapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/httpapi"
	"github.com/imohiyoko/billing/provider/payjp"
	"github.com/imohiyoko/billing/store/memory"
)

func TestInvoiceAPI(t *testing.T) {
	cat, _ := billing.LoadCatalog(strings.NewReader(`{"prices":[{"provider":"payjp","price":"pln_pro","plan":"pro"}]}`))
	svc := &billing.Service{Store: memory.New(), Catalog: cat, Sink: &rec{},
		Issuer: &billing.Issuer{Name: "売り手", RegistrationNumber: "T1234567890123", TaxRateBps: 1000, Rounding: billing.RoundFloor, Since: time.Unix(1798329600, 0)}}
	all := []string{httpapi.ScopeInvoices}
	auth := fakeAuth{"person": {ID: "usr_1", Type: "user", Scopes: all}, "org1": {ID: "sa1", OrgID: "org_1", Scopes: all}, "crm": {ID: "crm", Scopes: all},
		"checkout": {ID: "c", Scopes: []string{httpapi.ScopeCheckout}}}
	h := httpapi.Handler(svc, []billing.Provider{&payjp.Provider{WebhookToken: "whook"}}, httpapi.Options{Authenticators: []httpapi.Authenticator{auth}})
	call := func(method, path, token, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Payjp-Webhook-Token", "whook")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	hook := func(body string) int { c, _ := call("POST", "/webhooks/payjp", "", body); return c }
	charge := func(n int) string {
		return fmt.Sprintf(`{"id":"evnt_c%d","type":"charge.succeeded","created":1798329600,"data":{"id":"ch_%d","amount":1100,"currency":"jpy",
			"subscription":"sub_%d","paid":true,"captured":true,"created":1798329600}}`, n, n, n)
	}
	// 契約より先に支払いが届いたら再送させる
	if c := hook(charge(1)); c != http.StatusInternalServerError {
		t.Fatalf("charge before subscription: %d", c)
	}
	for n := 1; n <= 2; n++ {
		sub := fmt.Sprintf(`{"id":"evnt_s%d","type":"subscription.created","created":1798329600,"data":{"id":"sub_%d","status":"active",
			"plan":{"id":"pln_pro"},"metadata":{"org_id":"org_%d"}}}`, n, n, n)
		if a, b := hook(sub), hook(charge(n)); a != http.StatusOK || b != http.StatusOK {
			t.Fatalf("webhooks: %d %d", a, b)
		}
	}

	list := func(token, query string) (ids []string, next string) {
		t.Helper()
		c, b := call("GET", "/v1/invoices"+query, token, "")
		var out struct {
			Invoices []struct {
				ID    string
				Tax   int64
				Taxes []struct {
					RatePercent string `json:"rate_percent"`
				}
			}
			NextAfter string `json:"next_after"`
		}
		if err := json.Unmarshal([]byte(b), &out); c != http.StatusOK || err != nil {
			t.Fatalf("list %s: %d %s", query, c, b)
		}
		for _, i := range out.Invoices {
			if i.Tax != 100 || i.Taxes[0].RatePercent != "10" {
				t.Errorf("invoice = %+v", i)
			}
			ids = append(ids, i.ID)
		}
		return ids, out.NextAfter
	}
	if ids, next := list("crm", "?limit=1"); len(ids) != 1 || ids[0] != "payjp:ch_2" || next != "payjp:ch_2" {
		t.Fatalf("page 1 = %v %q", ids, next)
	}
	if ids, next := list("crm", "?limit=1&after=payjp:ch_2"); len(ids) != 1 || ids[0] != "payjp:ch_1" || next != "" {
		t.Fatalf("page 2 = %v %q", ids, next)
	}
	if ids, _ := list("crm", "?org_id=org_2"); len(ids) != 1 || ids[0] != "payjp:ch_2" {
		t.Fatalf("org_2 = %v", ids)
	}
	if ids, _ := list("org1", ""); len(ids) != 1 || ids[0] != "payjp:ch_1" { // 省いても自分の Org だけ
		t.Fatalf("own org = %v", ids)
	}
	if ids, _ := list("crm", "?from=2027-01-01T00:00:00%2B09:00"); len(ids) != 0 {
		t.Fatalf("from = %v", ids)
	}
	doc := `{"recipient":"買い手株式会社 御中"}`
	for _, c := range []struct {
		method, path, token, body string
		want                      int
	}{
		{"GET", "/v1/invoices?org_id=org_2", "org1", "", http.StatusForbidden},
		{"GET", "/v1/invoices", "checkout", "", http.StatusForbidden},
		{"GET", "/v1/invoices", "nope", "", http.StatusUnauthorized},
		{"GET", "/v1/invoices?limit=0", "crm", "", http.StatusBadRequest},
		{"GET", "/v1/invoices?from=yesterday", "crm", "", http.StatusBadRequest},
		{"GET", "/v1/invoices?after=payjp:ch_2", "org1", "", http.StatusBadRequest}, // ほかの Org のものと、無いものを区別させない
		{"GET", "/v1/invoices?after=payjp:none", "org1", "", http.StatusBadRequest},
		{"GET", "/v1/invoices/payjp:ch_1", "org1", "", http.StatusOK},
		{"GET", "/v1/invoices/payjp:ch_1", "person", "", http.StatusForbidden}, // org_id の無い人のトークン
		{"POST", "/v1/invoices/payjp:ch_1/document", "person", doc, http.StatusForbidden},
		{"GET", "/v1/invoices", "person", "", http.StatusForbidden},
		{"GET", "/v1/invoices/payjp:ch_2", "org1", "", http.StatusNotFound},
		{"POST", "/v1/invoices/payjp:ch_2/document", "org1", doc, http.StatusNotFound},
		{"POST", "/v1/invoices/payjp:ch_1/document", "org1", `{}`, http.StatusBadRequest},
		{"POST", "/v1/invoices/payjp:ch_1/document", "org1", `{"recipient":"x","description":"うその内容"}`, http.StatusForbidden},
		{"POST", "/v1/invoices/payjp:ch_1/document", "crm", `{"recipient":"x","description":"Pro プラン"}`, http.StatusOK},
	} {
		if got, b := call(c.method, c.path, c.token, c.body); got != c.want {
			t.Errorf("%s %s as %s = %d %s, want %d", c.method, c.path, c.token, got, b, c.want)
		}
	}
	code, b := call("POST", "/v1/invoices/payjp:ch_1/document", "org1", doc)
	var out struct{ HTML string }
	if err := json.Unmarshal([]byte(b), &out); code != http.StatusOK || err != nil || !strings.Contains(out.HTML, "買い手株式会社 御中") {
		t.Fatalf("document: %d %s", code, b)
	}
}
