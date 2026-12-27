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
	h := httpapi.Handler(svc, []billing.Provider{&payjp.Provider{WebhookToken: "whook_test"}}, nil)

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
