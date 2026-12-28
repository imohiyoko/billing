package stripe

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

var now = time.Unix(1798329600, 0) // 2026-12-27

func sign(secret string, t time.Time, body string) string {
	ts := fmt.Sprint(t.Unix())
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "." + body))
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

func parse(t *testing.T, sig, body string) ([]billing.Snapshot, error) {
	t.Helper()
	p := &Provider{WebhookSecret: "whsec_test", Now: func() time.Time { return now }}
	h := http.Header{}
	h.Set("Stripe-Signature", sig)
	return p.ParseWebhook(h, []byte(body))
}

const subEvent = `{"id":"evt_1","type":"customer.subscription.updated","created":1798329600,
 "data":{"object":{"id":"sub_1","customer":"cus_1","status":"%s","metadata":{"org_id":"org_1"},
 "items":{"data":[{"quantity":5,"current_period_end":1800921600,"price":{"id":"price_pro"}}]}}}}`

func TestParseSubscription(t *testing.T) {
	body := fmt.Sprintf(subEvent, "active")
	snaps, err := parse(t, sign("whsec_test", now, body), body)
	if err != nil {
		t.Fatal(err)
	}
	s := snaps[0]
	if s.Provider != "stripe" || s.EventID != "evt_1" || s.SubscriptionID != "sub_1" || s.CustomerID != "cus_1" ||
		s.PriceID != "price_pro" || s.Quantity != 5 || s.State != billing.SubActive ||
		s.Metadata["org_id"] != "org_1" || s.PeriodEnd.Unix() != 1800921600 || !s.OccurredAt.Equal(now) {
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestStates(t *testing.T) {
	for status, want := range map[string]billing.SubState{
		"trialing": billing.SubActive, "past_due": billing.SubActive, "unpaid": billing.SubUnpaid,
		"paused": billing.SubUnpaid, "canceled": billing.SubEnded, "incomplete": billing.SubPending,
	} {
		body := fmt.Sprintf(subEvent, status)
		snaps, err := parse(t, sign("whsec_test", now, body), body)
		if err != nil || snaps[0].State != want {
			t.Errorf("%s: %v %v", status, snaps, err)
		}
	}
	body := fmt.Sprintf(subEvent, "nope")
	if _, err := parse(t, sign("whsec_test", now, body), body); err == nil {
		t.Error("unknown status accepted")
	}
}

func TestDeletedEnds(t *testing.T) {
	body := `{"id":"evt_2","type":"customer.subscription.deleted","created":1798329600,"data":{"object":{"id":"sub_1",
	 "status":"active","items":{"data":[{"quantity":1,"price":{"id":"p"}}]}}}}`
	snaps, err := parse(t, sign("whsec_test", now, body), body)
	if err != nil || snaps[0].State != billing.SubEnded {
		t.Fatalf("%v %v", snaps, err)
	}
}

func TestIgnoresOtherEvents(t *testing.T) {
	body := `{"id":"evt_3","type":"invoice.paid","created":1798329600,"data":{"object":{}}}`
	snaps, err := parse(t, sign("whsec_test", now, body), body)
	if err != nil || len(snaps) != 0 {
		t.Fatalf("%v %v", snaps, err)
	}
}

func TestRejectsBadSignatures(t *testing.T) {
	body := fmt.Sprintf(subEvent, "active")
	for name, sig := range map[string]string{
		"wrong secret": sign("whsec_other", now, body),
		"too old":      sign("whsec_test", now.Add(-10*time.Minute), body),
		"tampered":     sign("whsec_test", now, body+" "),
		"malformed":    "v1=abc",
		"empty":        "",
	} {
		if _, err := parse(t, sig, body); !errors.Is(err, billing.ErrUnauthenticated) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// 複数の v1 のうち 1 つが合えば通る（シークレットの入れ替え中）
	good := sign("whsec_test", now, body)
	if _, err := parse(t, good+",v1=00", body); err != nil {
		t.Error(err)
	}
	// Stripe がテスト用に付ける v0 は読み飛ばす
	if _, err := parse(t, good+",v0=6ffbb59b2300aae63f272406069a9788598b792a944a07aba816edb039989a39", body); err != nil {
		t.Error(err)
	}
}

// 品目は本体・追加のサービスアカウントの枠・従量の 3 つまで。2 つ目以降は Extra に入る。
func TestParseItems(t *testing.T) {
	two := `{"id":"evt_2","type":"customer.subscription.updated","created":1798329600,
 "data":{"object":{"id":"sub_1","customer":"cus_1","status":"active","metadata":{"org_id":"org_1"},
 "items":{"data":[{"quantity":2,"price":{"id":"price_sa"}},{"quantity":5,"price":{"id":"price_pro"}}]}}}}`
	snaps, err := parse(t, sign("whsec_test", now, two), two)
	if err != nil {
		t.Fatal(err)
	}
	s := snaps[0]
	if s.PriceID != "price_sa" || s.Quantity != 2 || len(s.Extra) != 1 || s.Extra[0] != (billing.Item{PriceID: "price_pro", Quantity: 5}) {
		t.Fatalf("snapshot = %+v", s)
	}
	items := func(prices string) string {
		return `{"id":"evt_3","type":"customer.subscription.updated","created":1798329600,
 "data":{"object":{"id":"sub_1","status":"active","items":{"data":[` + prices + `]}}}}`
	}
	// 従量の品目には数量が無い
	three := items(`{"quantity":1,"price":{"id":"a"}},{"quantity":2,"price":{"id":"b"}},{"price":{"id":"c"}}`)
	snaps, err = parse(t, sign("whsec_test", now, three), three)
	if err != nil || len(snaps[0].Extra) != 2 || snaps[0].Extra[1] != (billing.Item{PriceID: "c"}) {
		t.Fatalf("three items: %+v %v", snaps, err)
	}
	for _, bad := range []string{"", `{"price":{"id":"a"}},{"price":{"id":"b"}},{"price":{"id":"c"}},{"price":{"id":"d"}}`} {
		body := items(bad)
		if _, err := parse(t, sign("whsec_test", now, body), body); err == nil {
			t.Errorf("items [%s] accepted", bad)
		}
	}
}
