package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/httpapi"
	"github.com/imohiyoko/billing/store/memory"
)

func TestUsageAPI(t *testing.T) {
	cat, err := billing.LoadCatalog(strings.NewReader(`{"prices":[{"provider":"stripe","price":"p","plan":"pro"},
		{"provider":"stripe","price":"u","plan":"pro","role":"usage","meter":"units"}],
		"operations":[{"operation":"agent","meter":"units","units":50}]}`))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	svc := &billing.Service{Store: memory.New(), Catalog: cat, Sink: &rec{}, Now: func() time.Time { return now }}
	if err := svc.Apply(context.Background(), billing.Snapshot{Provider: "stripe", EventID: "e", OccurredAt: now, SubscriptionID: "s", CustomerID: "c",
		PriceID: "p", Quantity: 1, Extra: []billing.Item{{PriceID: "u"}}, State: billing.SubActive, Metadata: map[string]string{"org_id": "org_1"}}); err != nil {
		t.Fatal(err)
	}
	auth := fakeAuth{
		"svc":  {ID: "sa", Scopes: []string{httpapi.ScopeUsage}},
		"user": {ID: "usr_1", Type: "user", Scopes: []string{httpapi.ScopeUsageRead}},
		"org1": {ID: "u1", OrgID: "org_1", Scopes: []string{httpapi.ScopeUsageRead}},
		"org2": {ID: "u2", OrgID: "org_2", Scopes: []string{httpapi.ScopeUsageRead, httpapi.ScopeUsage}},
	}
	h := httpapi.Handler(svc, nil, httpapi.Options{Authenticators: []httpapi.Authenticator{auth}})
	call := func(method, path, token, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("%s %s (%s) = %d %s, want %d", method, path, token, w.Code, w.Body, want)
		}
		return strings.TrimSpace(w.Body.String())
	}
	body := `{"events":[{"event_id":"1","org_id":"org_1","operation":"agent","quantity":2,"occurred_at":"2026-12-27T09:59:00Z"},
		{"event_id":"2","org_id":"org_1","operation":"x"},{"event_id":"3","org_id":"org_2","operation":"agent"}]}`
	if got := call("POST", "/v1/usage", "svc", body, 200); got != `{"results":[{"event_id":"1","status":"recorded","units":100},`+
		`{"event_id":"2","status":"rejected","reason":"unknown_operation"},{"event_id":"3","status":"rejected","reason":"no_subscription"}]}` {
		t.Fatal(got)
	}
	call("POST", "/v1/usage", "org1", body, http.StatusForbidden) // 読むだけのスコープでは報告できない
	call("POST", "/v1/usage", "org2", body, http.StatusForbidden) // ほかの Org の使用量は報告できない
	call("POST", "/v1/usage", "svc", `{"events":[]}`, http.StatusBadRequest)
	call("POST", "/v1/usage", "svc", `{"events":[{"event_id":"1","org_id":"org_1","operation":"agent","quantity":0}]}`, http.StatusBadRequest)

	q := "from=2026-12-01T00:00:00Z&to=2027-01-01T00:00:00Z"
	if got := call("GET", "/v1/usage?"+q, "org1", "", 200); got != `{"from":"2026-12-01T00:00:00Z","meters":[{"meter":"units","units":100,`+
		`"credit_units":0,"uncovered_units":0,"sent_units":0,"failed_units":0,"operations":[{"operation":"agent","quantity":2,"units":100}]}],"org_id":"org_1","to":"2027-01-01T00:00:00Z"}` {
		t.Fatal(got)
	}
	call("GET", "/v1/usage?org_id=org_1&"+q, "org2", "", http.StatusForbidden)
	// org_id の無い人のトークンは、相手の指定に関わらず断る。
	for _, path := range []string{"/v1/usage?" + q, "/v1/usage?org_id=org_1&" + q, "/v1/credits"} {
		if got := call("GET", path, "user", "", http.StatusForbidden); !strings.Contains(got, "org_required") {
			t.Errorf("%s: %s", path, got)
		}
	}
	call("GET", "/v1/usage?"+q, "svc", "", http.StatusForbidden)
	call("GET", "/v1/usage?org_id=org_1", "org1", "", http.StatusBadRequest)
}
