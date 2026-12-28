package payjp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

const refundEvent = `{"id":"evnt_9","type":"charge.refunded","created":1798416000,"data":{"id":"ch_1","object":"charge","amount":3300,
 "amount_refunded":1100,"refunded":true,"currency":"jpy","customer":"cus_1","subscription":"sub_1","paid":true,"captured":true,
 "captured_at":1798329600,"created":1798329599}}`

func TestParseInvoiceWebhook(t *testing.T) {
	p := &Provider{WebhookToken: "whook_test"}
	h := http.Header{"X-Payjp-Webhook-Token": {"whook_test"}}
	snaps, err := p.ParseInvoiceWebhook(h, []byte(refundEvent))
	if err != nil || len(snaps) != 1 {
		t.Fatalf("%v %v", snaps, err)
	}
	if s := snaps[0]; s.ProviderID != "ch_1" || s.SubscriptionID != "sub_1" || s.Total != 3300 || s.Refunded != 1100 || !s.Unissued ||
		s.Status != billing.InvoicePaid || s.IssuedAt.Unix() != 1798329600 || s.RefundedAt.Unix() != 1798416000 || s.OccurredAt.Unix() != 1798416000 {
		t.Fatalf("snapshot = %+v", s)
	}
	for name, body := range map[string]string{
		"failed":           `{"type":"charge.failed","data":{"id":"ch_1","subscription":"sub_1","paid":false,"captured":true}}`,
		"not captured":     `{"type":"charge.succeeded","data":{"id":"ch_1","subscription":"sub_1","paid":true,"captured":false}}`,
		"one-time payment": `{"type":"charge.succeeded","data":{"id":"ch_1","subscription":null,"paid":true,"captured":true}}`,
		"other event":      `{"type":"subscription.created","data":{"id":"sub_1"}}`,
	} {
		if snaps, err := p.ParseInvoiceWebhook(h, []byte(body)); err != nil || len(snaps) != 0 {
			t.Errorf("%s: %v %v", name, snaps, err)
		}
	}
	if _, err := p.ParseInvoiceWebhook(http.Header{}, []byte(refundEvent)); !errors.Is(err, billing.ErrUnauthenticated) {
		t.Fatalf("no token: %v", err)
	}
}

func TestListInvoicesAndRefundHistory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/v1/charges":
			if q.Get("since") != "1782691200" { // 181 日前
				t.Errorf("since = %s", q.Get("since"))
			}
			if q.Get("offset") == "0" {
				w.Write([]byte(`{"has_more":true,"data":[{"id":"ch_2","subscription":"sub_1","paid":true,"captured":true,"created":200}]}`))
				return
			}
			w.Write([]byte(`{"has_more":false,"data":[{"id":"ch_1","subscription":"sub_1","paid":true,"captured":true,"created":100,"amount_refunded":5}]}`))
		case "/v1/subscriptions/sub_1":
			w.Write([]byte(`{"id":"sub_1","metadata":{"org_id":"org_1"}}`))
		case "/v1/subscriptions/sub_2":
			w.Write([]byte(`{"id":"sub_2","metadata":null}`))
		case "/v1/subscriptions/sub_gone":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/events":
			if q.Get("resource_id") != "ch_1" || q.Get("type") != "charge.refunded" {
				t.Errorf("query = %v", q)
			}
			older := `{"type":"charge.refunded","created":1798400000,"data":{"id":"ch_1","subscription":"sub_1","paid":true,"captured":true,"amount_refunded":500}}`
			other := `{"type":"charge.succeeded","created":1,"data":{"id":"ch_1","subscription":"sub_1","paid":true,"captured":true}}`
			w.Write([]byte(`{"has_more":false,"data":[` + refundEvent + `,` + older + `,` + other + `]}`))
		}
	}))
	defer srv.Close()
	p := &Provider{SecretKey: "sk", APIBase: srv.URL, Client: srv.Client()}
	var ids []string
	err := p.ListInvoices(context.Background(), time.Unix(1798329600, 0), func(s billing.InvoiceSnapshot, err error) {
		if err != nil || !s.RefundedAt.IsZero() {
			t.Errorf("%+v %v", s, err)
		}
		ids = append(ids, s.ProviderID)
	})
	if err != nil || len(ids) != 2 || ids[0] != "ch_1" || ids[1] != "ch_2" {
		t.Fatalf("ids = %v %v", ids, err)
	}
	for sub, org := range map[string]string{"sub_1": "org_1", "sub_2": ""} {
		id, meta, err := p.InvoiceOwner(context.Background(), billing.InvoiceSnapshot{SubscriptionID: sub})
		if err != nil || id != sub || meta == nil || meta["org_id"] != org {
			t.Errorf("owner of %s = %q %v %v", sub, id, meta, err)
		}
	}
	if _, _, err := p.InvoiceOwner(context.Background(), billing.InvoiceSnapshot{SubscriptionID: "sub_gone"}); !errors.Is(err, billing.ErrNotFound) {
		t.Errorf("deleted subscription: %v", err)
	}
	h, err := p.RefundHistory(context.Background(), "ch_1")
	if err != nil || len(h) != 2 || h[0].Refunded != 500 || h[1].Refunded != 1100 || h[0].RefundedAt.Unix() != 1798400000 {
		t.Fatalf("history = %+v %v", h, err)
	}
}
