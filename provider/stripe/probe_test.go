package stripe

import (
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"
)

// 一時的な調査。
func TestLiveProbe(t *testing.T) {
	w := newWorld(t, liveKey(t), "")
	made := time.Now()
	cus := str(w.post("/v1/customers", "email", "probe@example.com"), "id")
	w.cleanup(http.MethodDelete, "/v1/customers/"+cus)
	v := 1
	for _, at := range []int{0, 5, 15, 30, 60, 90} {
		time.Sleep(time.Until(made.Add(time.Duration(at) * time.Second)))
		o, err := w.try(http.MethodPost, "/v1/billing/meter_events", "event_name", w.meterKey, "identifier", w.run+strconv.Itoa(at),
			"timestamp", strconv.FormatInt(time.Now().Unix(), 10), "payload[stripe_customer_id]", cus, "payload[value]", strconv.Itoa(v))
		t.Logf("%s sent at +%ds value %d: %v %v", time.Now().UTC().Format("15:04:05"), at, v, o, err)
		v *= 10
	}
	for range 12 {
		from := time.Now().Truncate(time.Hour).Add(-time.Hour)
		sum := w.get("/v1/billing/meters/"+w.meter+"/event_summaries", "customer", cus,
			"start_time", strconv.FormatInt(from.Unix(), 10), "end_time", strconv.FormatInt(from.Add(3*time.Hour).Unix(), 10))
		t.Logf("%s sum %v", time.Now().UTC().Format("15:04:05"), sum["data"])
		time.Sleep(10 * time.Second)
	}
	req, _ := http.NewRequest(http.MethodGet, DefaultAPIBase+"/v2/core/events?limit=20", nil)
	req.Header.Set("Authorization", "Bearer "+w.p.SecretKey)
	req.Header.Set("Stripe-Version", "2026-09-30.endive")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	t.Logf("v2 events %d %s", resp.StatusCode, b)
}
