package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/httpapi"
	"github.com/imohiyoko/billing/store/memory"
	"github.com/imohiyoko/imohiyoko-go/usage"
)

type rollups struct {
	mu sync.Mutex
	rs []usage.Rollup
}

func (s *rollups) WriteRollups(_ context.Context, rs []usage.Rollup) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rs = append(s.rs, rs...)
	return nil
}

// 確かめた呼び出し元ごとに、操作（ServeMux のパターン）・連携先を数える。認証の失敗は数えず、スコープ不足は失敗として数える。
func TestUsageCountsCallers(t *testing.T) {
	cat, _ := billing.LoadCatalog(strings.NewReader(`{"prices":[{"provider":"payjp","price":"pln_pro","plan":"pro"}]}`))
	svc := &billing.Service{Store: memory.New(), Catalog: cat, Sink: &rec{}}
	sink := &rollups{}
	now := time.Date(2026, 12, 27, 10, 30, 0, 0, time.UTC) // 呼び出しが時間の枠をまたがないように
	c, err := usage.New(httpapi.UsageService, sink, usage.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	auth := fakeAuth{
		"crm":    {ID: "sa_crm", Scopes: []string{httpapi.ScopeCheckout}, ClientID: "cl_crm"},
		"person": {ID: "u_1", OrgID: "org_1", Type: "user", Scopes: []string{httpapi.ScopeCheckout}},
	}
	h := httpapi.Handler(svc, []billing.Provider{&portalOnly{}}, httpapi.Options{APIKey: "key", Authenticators: []httpapi.Authenticator{auth}, Usage: c})
	call := func(path, token string) {
		body := `{"provider":"payjp","plan_id":"pro","org_id":"org_1","success_url":"https://ok","cancel_url":"https://ng"}`
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	call("/v1/checkout", "crm")
	call("/v1/checkout", "crm")
	call("/v1/portal", "crm") // スコープが足りない
	call("/v1/checkout", "person")
	call("/v1/checkout", "key")
	call("/v1/checkout", "nope") // 認証できない呼び出しは数えない
	if err := c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	type got struct {
		actor, typ, org, client, op string
		ok, fail                    uint64
	}
	m := map[got]bool{}
	for _, r := range sink.rs {
		if r.Service != httpapi.UsageService {
			t.Errorf("service %q", r.Service)
		}
		if _, ok := httpapi.Sensitivity[r.Operation]; !ok {
			t.Errorf("%s has no sensitivity", r.Operation)
		}
		m[got{r.Actor.ID, r.Actor.Type, r.OrgID, r.ClientID, r.Operation, r.Success, r.Failure}] = true
	}
	for _, w := range []got{
		{"sa_crm", "service_account", "", "cl_crm", "POST /v1/checkout", 2, 0},
		{"sa_crm", "service_account", "", "cl_crm", "POST /v1/portal", 0, 1},
		{"u_1", "user", "org_1", "", "POST /v1/checkout", 1, 0},
		{"api-key", "service_account", "", "", "POST /v1/checkout", 1, 0},
	} {
		if !m[w] {
			t.Errorf("missing %+v in %+v", w, m)
		}
	}
	if len(m) != 4 {
		t.Errorf("rollups = %+v", m)
	}
}

// 重要度の表に、すべての API の操作がある。
func TestSensitivityCoversRoutes(t *testing.T) {
	for _, op := range []string{"POST /v1/checkout", "POST /v1/portal", "GET /v1/invoices", "GET /v1/invoices/{id}",
		"POST /v1/invoices/{id}/document", "POST /v1/usage", "GET /v1/usage"} {
		if _, ok := httpapi.Sensitivity[op]; !ok {
			t.Errorf("%s has no sensitivity", op)
		}
	}
	if _, ok := httpapi.SensitivityCatalog().Lookup(httpapi.UsageService, "POST /v1/portal"); !ok {
		t.Error("catalog lookup failed")
	}
}
