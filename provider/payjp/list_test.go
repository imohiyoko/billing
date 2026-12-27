package payjp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/imohiyoko/billing"
)

func TestListSubscriptions(t *testing.T) {
	var offsets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, _, _ := r.BasicAuth(); u != "sk_test" || r.URL.Path != "/v1/subscriptions" {
			t.Errorf("unexpected request %s", r.URL)
		}
		offsets = append(offsets, r.URL.Query().Get("offset"))
		if r.URL.Query().Get("offset") == "0" {
			w.Write([]byte(`{"data":[{"id":"sub_1","customer":"cus_1","status":"active","plan":{"id":"pln_basic"},"metadata":{"seats":"4"}}],"has_more":true}`))
			return
		}
		w.Write([]byte(`{"data":[{"id":"sub_2","status":"canceled","plan":{"id":"pln_basic"},"current_period_end":1800000000}],"has_more":false}`))
	}))
	defer srv.Close()
	p := &Provider{SecretKey: "sk_test", APIBase: srv.URL, Client: srv.Client()}
	var snaps []billing.Snapshot
	err := p.ListSubscriptions(context.Background(), func(s billing.Snapshot, err error) {
		if err != nil {
			t.Fatal(err)
		}
		snaps = append(snaps, s)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(offsets) != 2 || offsets[1] != "1" || len(snaps) != 2 {
		t.Fatalf("offsets = %v snaps = %+v", offsets, snaps)
	}
	if snaps[0].Quantity != 4 || snaps[0].PriceID != "pln_basic" || snaps[0].State != billing.SubActive {
		t.Fatalf("snap = %+v", snaps[0])
	}
	if snaps[1].State != billing.SubCanceling || snaps[1].PeriodEnd.Unix() != 1800000000 {
		t.Fatalf("snap = %+v", snaps[1])
	}
	if err := (&Provider{}).ListSubscriptions(context.Background(), nil); err == nil {
		t.Fatal("listing without a secret key should fail")
	}
}
