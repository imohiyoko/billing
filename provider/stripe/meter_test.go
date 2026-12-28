package stripe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

func meterJSON(name, formula, window, key string) string {
	return fmt.Sprintf(`{"id":"mtr_%s","event_name":%q,"event_time_window":%s,"default_aggregation":{"formula":%q},
		"customer_mapping":{"event_payload_key":%q},"value_settings":{"event_payload_key":"value"}}`, name, name, window, formula, key)
}

func TestReportMeter(t *testing.T) {
	status, body, reads := 200, `{}`, 0
	var form url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/billing/meters" {
			reads++
			fmt.Fprintf(w, `{"data":[%s,%s,%s,%s]}`, meterJSON("units", "sum", "null", "stripe_customer_id"),
				meterJSON("counted", "count", "null", "stripe_customer_id"), meterJSON("windowed", "sum", `"hour"`, "stripe_customer_id"),
				meterJSON("keyed", "sum", "null", "customer"))
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/billing/meter_events" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		_ = r.ParseForm()
		form = r.PostForm
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	now := time.Unix(1_800_000_000, 0)
	m := &Meters{Provider: &Provider{SecretKey: "rk", APIBase: srv.URL, Client: srv.Client(), Now: func() time.Time { return now }}}
	r := billing.MeterReport{ID: "id-1", Meter: "units", Units: 150, OccurredAt: time.Unix(1_799_999_990, 5)}
	send := func(meter string) error {
		r.Meter = meter
		return m.ReportMeter(context.Background(), "cus_1", r)
	}
	if err := send("units"); err != nil {
		t.Fatal(err)
	}
	want := url.Values{"event_name": {"units"}, "identifier": {"id-1"}, "timestamp": {"1799999990"},
		"payload[stripe_customer_id]": {"cus_1"}, "payload[value]": {"150"}}
	if form.Encode() != want.Encode() {
		t.Fatalf("form = %v", form)
	}

	// 設定の合わないメーターには送らない
	form = nil
	for _, name := range []string{"counted", "windowed", "keyed", "missing"} {
		if err := send(name); !errors.Is(err, billing.ErrNotDelivered) || form != nil {
			t.Errorf("%s: %v %v", name, err, form)
		}
	}
	if reads != 1 {
		t.Errorf("meters were read %d times", reads)
	}
	now = now.Add(2 * time.Minute)
	if _ = send("missing"); reads != 2 {
		t.Errorf("missing meter was not read again: %d", reads)
	}

	var perm *billing.PermanentError
	for _, c := range []struct {
		status int
		body   string
		kind   string
	}{
		{400, `{"error":{"message":"An event already exists with identifier id-1."}}`, "ok"},
		{400, `{"error":{"message":"timestamp too far in the past"}}`, "permanent"},
		{429, `{}`, "not delivered"}, {403, `{}`, "not delivered"}, {500, `{}`, "unknown"},
	} {
		status, body = c.status, c.body
		err := send("units")
		got := "unknown"
		switch {
		case err == nil:
			got = "ok"
		case errors.As(err, &perm):
			got = "permanent"
		case errors.Is(err, billing.ErrNotDelivered):
			got = "not delivered"
		}
		if got != c.kind {
			t.Errorf("%d %s: %s (%v)", c.status, c.body, got, err)
		}
	}
	srv.Close()
	if err := send("units"); err == nil || errors.Is(err, billing.ErrNotDelivered) {
		t.Errorf("connection failure: %v", err)
	}
}

func TestCheckoutUsageItem(t *testing.T) {
	var form url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		fmt.Fprint(w, `{"url":"https://x"}`)
	}))
	defer srv.Close()
	p := &Provider{SecretKey: "rk", APIBase: srv.URL, Client: srv.Client()}
	for machine, idx := range map[int]string{0: "1", 2: "2"} {
		if _, err := p.CreateCheckout(context.Background(), billing.ProviderCheckout{PriceID: "p", Quantity: 1, MachinePriceID: "sa",
			MachineQuantity: machine, UsagePriceID: "use"}); err != nil {
			t.Fatal(err)
		}
		if form.Get("line_items["+idx+"][price]") != "use" || form.Has("line_items["+idx+"][quantity]") {
			t.Errorf("machine=%d: %v", machine, form)
		}
	}
}
