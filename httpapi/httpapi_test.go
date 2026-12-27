package httpapi_test

import (
	"context"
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
	h := httpapi.Handler(svc, []billing.Provider{&payjp.Provider{WebhookToken: "whook_test"}}, httpapi.Options{})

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
	h := httpapi.Handler(svc, []billing.Provider{&portalOnly{}}, httpapi.Options{APIKey: "key"})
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
