package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
	sinkwebhook "github.com/imohiyoko/billing/sink/webhook"
)

func TestNotify(t *testing.T) {
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	status := http.StatusNoContent
	var raw []byte
	var sig string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		sig = r.Header.Get("Billing-Signature")
		w.WriteHeader(status)
	}))
	defer srv.Close()
	c := &CRM{URL: srv.URL, Secret: "s", Client: srv.Client(), Now: func() time.Time { return now }}
	ev := billing.CRMEvent{ID: "k1", Type: billing.CRMStarted, OccurredAt: now, Subscription: "stripe:sub_1",
		OrgID: "org_1", PayerOrgID: "org_1", PlanID: "pro", Seats: 5,
		CustomerRefs:     []billing.ExternalRef{{System: "crm", Kind: "account", ID: "a1"}},
		SubscriptionRefs: []billing.ExternalRef{{System: "crm", Kind: "deal", ID: "d1"}}}
	ctx := context.Background()
	if err := c.Notify(ctx, ev); err != nil {
		t.Fatal(err)
	}
	var got Payload
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != "k1" || got.Type != "subscription.started" || got.Seats != 5 || len(got.CustomerRefs) != 1 ||
		got.CustomerRefs[0] != (Ref{"crm", "account", "a1"}) || got.SubscriptionRefs[0] != (Ref{"crm", "deal", "d1"}) {
		t.Fatalf("payload = %s", raw)
	}
	if sig != sinkwebhook.Sign("s", now, raw) {
		t.Fatal("bad signature")
	}
	var perm *billing.PermanentError
	status = http.StatusBadGateway
	if err := c.Notify(ctx, ev); err == nil || errors.As(err, &perm) {
		t.Fatalf("502: %v", err)
	}
	status = http.StatusUnprocessableEntity
	if err := c.Notify(ctx, ev); !errors.As(err, &perm) {
		t.Fatalf("422: %v", err)
	}
}
