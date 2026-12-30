package stripe

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/imohiyoko/billing"
)

func TestListSubscriptions(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/subscriptions" || r.Header.Get("Authorization") != "Bearer rk_test" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		queries = append(queries, r.URL.RawQuery)
		item := `"items":{"data":[{"quantity":2,"current_period_end":1800000000,"price":{"id":"price_basic"}}]}`
		if r.URL.Query().Get("starting_after") == "" {
			w.Write([]byte(`{"data":[{"id":"sub_1","customer":"cus_1","status":"active","metadata":{"org_id":"org_1"},` + item + `}],"has_more":true}`))
			return
		}
		w.Write([]byte(`{"data":[{"id":"sub_2","status":"canceled",` + item + `},{"id":"sub_3","status":"active","items":{"data":[]}}],"has_more":false}`))
	}))
	defer srv.Close()
	p := &Provider{SecretKey: "rk_test", APIBase: srv.URL, Client: srv.Client()}
	var snaps []billing.Snapshot
	var errs int
	err := p.ListSubscriptions(context.Background(), func(s billing.Snapshot, err error) {
		if err != nil {
			errs++
			return
		}
		snaps = append(snaps, s)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 2 || queries[0] != "limit=100&status=all" || queries[1] != "limit=100&starting_after=sub_1&status=all" {
		t.Fatalf("queries = %v", queries)
	}
	if len(snaps) != 2 || errs != 1 {
		t.Fatalf("snaps = %+v errs = %d", snaps, errs)
	}
	if s := snaps[0]; s.SubscriptionID != "sub_1" || s.CustomerID != "cus_1" || s.PriceID != "price_basic" || s.Quantity != 2 ||
		s.State != billing.SubActive || s.Metadata["org_id"] != "org_1" || s.PeriodEnd.Unix() != 1800000000 {
		t.Fatalf("snap = %+v", s)
	}
	if snaps[1].State != billing.SubEnded {
		t.Fatalf("canceled = %+v", snaps[1])
	}
}

func TestReadSubscription(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/subscriptions/sub_1" {
			t.Errorf("unexpected request %s", r.URL)
		}
		w.WriteHeader(status)
		w.Write([]byte(`{"id":"sub_1","status":"active","items":{"data":[{"quantity":2,"price":{"id":"price_basic"}}]}}`))
	}))
	defer srv.Close()
	p := &Provider{SecretKey: "rk_test", APIBase: srv.URL, Client: srv.Client()}
	if s, err := p.ReadSubscription(context.Background(), "sub_1"); err != nil || s.Quantity != 2 || s.State != billing.SubActive {
		t.Fatalf("%+v %v", s, err)
	}
	for code, want := range map[int]error{http.StatusNotFound: billing.ErrNotFound, http.StatusForbidden: billing.ErrUnsupported} {
		status = code
		if _, err := p.ReadSubscription(context.Background(), "sub_1"); !errors.Is(err, want) {
			t.Errorf("%d: %v", code, err)
		}
	}
	status = http.StatusInternalServerError
	if _, err := p.ReadSubscription(context.Background(), "sub_1"); err == nil || errors.Is(err, billing.ErrUnsupported) || errors.Is(err, billing.ErrNotFound) {
		t.Errorf("500: %v", err)
	}
	if _, err := (&Provider{}).ReadSubscription(context.Background(), "sub_1"); !errors.Is(err, billing.ErrUnsupported) {
		t.Errorf("no key: %v", err)
	}
}
