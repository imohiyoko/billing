package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/httpapi"
	"github.com/imohiyoko/billing/provider/payjp"
	"github.com/imohiyoko/billing/store/memory"
)

type rec struct{ ops []billing.Op }

func (r *rec) Apply(_ context.Context, op billing.Op) error {
	r.ops = append(r.ops, op)
	return nil
}

func TestWebhookToSink(t *testing.T) {
	cat, _ := billing.LoadCatalog(strings.NewReader(`{"prices":[{"provider":"payjp","price":"pln_pro","plan":"pro"}]}`))
	sink := &rec{}
	svc := &billing.Service{Store: memory.New(), Catalog: cat, Sink: sink}
	h := handler(t, svc, []billing.Provider{&payjp.Provider{WebhookToken: "whook_test"}}, httpapi.Options{})

	post := func(path, token, body string) int {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("X-Payjp-Webhook-Token", token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	body := `{"id":"evnt_1","type":"subscription.created","created":1798329600,
	 "data":{"id":"sub_1","status":"active","plan":{"id":"pln_pro"},"metadata":{"org_id":"org_1"}}}`

	if c := post("/webhooks/payjp", "bad", body); c != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", c)
	}
	if c := post("/webhooks/stripe", "whook_test", body); c != http.StatusNotFound {
		t.Fatalf("unknown provider: %d", c)
	}
	unknown := strings.Replace(body, "pln_pro", "pln_x", 1)
	if c := post("/webhooks/payjp", "whook_test", unknown); c != http.StatusInternalServerError {
		t.Fatalf("unknown price: %d", c)
	}
	if c := post("/webhooks/payjp", "whook_test", body); c != http.StatusOK {
		t.Fatalf("ok: %d", c)
	}
	if _, err := svc.Dispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.ops) != 1 || sink.ops[0].Kind != billing.OpGrant || sink.ops[0].PlanID != "pro" {
		t.Fatalf("ops = %+v", sink.ops)
	}
}

type portalOnly struct{ payjp.Provider }

func (portalOnly) CreateCheckout(context.Context, billing.ProviderCheckout) (string, error) {
	return "https://pay/checkout", nil
}
func (portalOnly) CreatePortal(context.Context, string, string) (string, error) {
	return "https://pay/portal", nil
}

func TestCheckoutAPI(t *testing.T) {
	cat, _ := billing.LoadCatalog(strings.NewReader(`{"prices":[{"provider":"payjp","price":"pln_pro","plan":"pro"}]}`))
	svc := &billing.Service{Store: memory.New(), Catalog: cat, Sink: &rec{}}
	h := handler(t, svc, []billing.Provider{&portalOnly{}}, httpapi.Options{APIKey: "key"})
	call := func(path, key, body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	ok := `{"provider":"payjp","plan_id":"pro","org_id":"org_1","success_url":"https://ok","cancel_url":"https://ng",
	 "customer_refs":[{"system":"crm","kind":"account","id":"a1"}]}`
	if c, _ := call("/v1/checkout", "", ok); c != http.StatusUnauthorized {
		t.Fatalf("no key: %d", c)
	}
	if c, _ := call("/v1/checkout", "wrong", ok); c != http.StatusUnauthorized {
		t.Fatalf("wrong key: %d", c)
	}
	if c, b := call("/v1/checkout", "key", ok); c != http.StatusOK || !strings.Contains(b, "https://pay/checkout") {
		t.Fatalf("ok: %d %s", c, b)
	}
	if c, _ := call("/v1/checkout", "key", `{"provider":"payjp","unknown":1}`); c != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", c)
	}
	if c, _ := call("/v1/checkout", "key", `{"provider":"payjp","plan_id":"pro"}`); c != http.StatusBadRequest {
		t.Fatalf("missing fields: %d", c)
	}
	if c, _ := call("/v1/portal", "key", `{"provider":"payjp","org_id":"org_1","return_url":"https://back"}`); c != http.StatusNotFound {
		t.Fatalf("portal without customer: %d", c)
	}

	// 鍵が無ければ API は出さない
	h = httpapi.Handler(svc, []billing.Provider{&portalOnly{}}, httpapi.Options{})
	if c, _ := call("/v1/checkout", "key", ok); c != http.StatusNotFound {
		t.Fatalf("disabled: %d", c)
	}
}

type fakeAuth map[string]httpapi.Caller

func (f fakeAuth) Authenticate(_ context.Context, token string) (httpapi.Caller, error) {
	if token == "down" {
		return httpapi.Caller{}, errors.New("iam is down")
	}
	if token == "weak" {
		return httpapi.Caller{}, &httpapi.StepUpError{Challenge: `Bearer error="insufficient_user_authentication"`}
	}
	c, ok := f[token]
	if !ok {
		return httpapi.Caller{}, httpapi.ErrUnauthenticated
	}
	return c, nil
}

func TestTokenAuth(t *testing.T) {
	cat, _ := billing.LoadCatalog(strings.NewReader(`{"prices":[{"provider":"payjp","price":"pln_pro","plan":"pro"}]}`))
	svc := &billing.Service{Store: memory.New(), Catalog: cat, Sink: &rec{}}
	auth := fakeAuth{
		"crm":    {ID: "sa_crm", Scopes: []string{httpapi.ScopeCheckout, httpapi.ScopePortal}},
		"portal": {ID: "sa_portal", Scopes: []string{httpapi.ScopePortal}},
		"person": {ID: "usr_1", Type: "user", Scopes: []string{httpapi.ScopeCheckout}},
		"org1":   {ID: "sa_org1", OrgID: "org_1", Scopes: []string{httpapi.ScopeCheckout}},
	}
	h := handler(t, svc, []billing.Provider{&portalOnly{}}, httpapi.Options{APIKey: "key", Authenticators: []httpapi.Authenticator{auth}})
	call := func(token, body string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/checkout", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	body := func(org, payer string) string {
		return `{"provider":"payjp","plan_id":"pro","org_id":"` + org + `","payer_org_id":"` + payer +
			`","success_url":"https://ok","cancel_url":"https://ng"}`
	}
	for _, c := range []struct {
		token, org, payer string
		want              int
	}{
		{"key", "org_9", "", http.StatusOK},           // 固定の鍵はどの Org も
		{"crm", "org_9", "", http.StatusOK},           // Org に属さないサービスアカウントはどの Org も
		{"portal", "org_1", "", http.StatusForbidden}, // スコープが足りない
		{"person", "org_1", "", http.StatusForbidden}, // org_id の無い人のトークン
		{"org1", "org_1", "", http.StatusOK},
		{"org1", "org_2", "", http.StatusForbidden},      // 別の Org
		{"org1", "org_1", "org_2", http.StatusForbidden}, // 負担する相手も自分の Org だけ
		{"nope", "org_1", "", http.StatusUnauthorized},
		{"down", "org_1", "", http.StatusServiceUnavailable},
	} {
		if got := call(c.token, body(c.org, c.payer)); got != c.want {
			t.Errorf("%s %s/%s = %d, want %d", c.token, c.org, c.payer, got, c.want)
		}
	}

	// ログインの強さが足りないトークンは、やり直し方を返す
	req := httptest.NewRequest(http.MethodPost, "/v1/checkout", strings.NewReader(body("org_1", "")))
	req.Header.Set("Authorization", "Bearer weak")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != `Bearer error="insufficient_user_authentication"` ||
		!strings.Contains(w.Body.String(), "insufficient_user_authentication") {
		t.Errorf("step-up: %d %v %s", w.Code, w.Header(), w.Body)
	}

	// 固定の鍵が無くても、トークンだけで API を出せる
	h = handler(t, svc, []billing.Provider{&portalOnly{}}, httpapi.Options{Authenticators: []httpapi.Authenticator{auth}})
	if got := call("crm", body("org_1", "")); got != http.StatusOK {
		t.Fatalf("token only: %d", got)
	}
	if got := call("key", body("org_1", "")); got != http.StatusUnauthorized {
		t.Fatalf("key without APIKey: %d", got)
	}
}
