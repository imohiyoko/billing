package payjp

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/imohiyoko/billing"
)

const subEvent = `{"id":"evnt_1","object":"event","type":"%s","created":1798329600,"livemode":false,
 "data":{"id":"sub_1","object":"subscription","customer":"cus_1","status":"%s","current_period_end":1800921600,
 "plan":{"id":"pln_pro"},"metadata":{"org_id":"org_1","seats":"4"}}}`

func parse(token, body string) ([]billing.Snapshot, error) {
	p := &Provider{WebhookToken: "whook_test"}
	h := http.Header{}
	h.Set("X-Payjp-Webhook-Token", token)
	return p.ParseWebhook(h, []byte(body))
}

func TestParse(t *testing.T) {
	snaps, err := parse("whook_test", fmt.Sprintf(subEvent, "subscription.created", "active"))
	if err != nil {
		t.Fatal(err)
	}
	s := snaps[0]
	if s.Provider != "payjp" || s.EventID != "evnt_1" || s.SubscriptionID != "sub_1" || s.PriceID != "pln_pro" ||
		s.Quantity != 4 || s.State != billing.SubActive || s.Metadata["org_id"] != "org_1" || s.PeriodEnd.Unix() != 1800921600 {
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestStates(t *testing.T) {
	for _, c := range []struct {
		typ, status string
		want        billing.SubState
	}{
		{"subscription.updated", "trial", billing.SubActive},
		{"subscription.paused", "paused", billing.SubUnpaid},
		{"subscription.resumed", "active", billing.SubActive},
		{"subscription.canceled", "canceled", billing.SubCanceling},
		{"subscription.deleted", "canceled", billing.SubEnded},
	} {
		snaps, err := parse("whook_test", fmt.Sprintf(subEvent, c.typ, c.status))
		if err != nil || snaps[0].State != c.want {
			t.Errorf("%s/%s: %v %v", c.typ, c.status, snaps, err)
		}
	}
}

func TestRejectsBadToken(t *testing.T) {
	for _, tok := range []string{"", "whook_other"} {
		if _, err := parse(tok, fmt.Sprintf(subEvent, "subscription.created", "active")); !errors.Is(err, billing.ErrUnauthenticated) {
			t.Errorf("%q: err = %v", tok, err)
		}
	}
	p := &Provider{} // トークンが未設定なら何も通さない
	if _, err := p.ParseWebhook(http.Header{}, []byte(`{}`)); !errors.Is(err, billing.ErrUnauthenticated) {
		t.Errorf("empty token: err = %v", err)
	}
}

func TestIgnoresOtherEventsAndBadSeats(t *testing.T) {
	snaps, err := parse("whook_test", `{"id":"evnt_2","type":"charge.succeeded","created":1,"data":{}}`)
	if err != nil || len(snaps) != 0 {
		t.Fatalf("%v %v", snaps, err)
	}
	body := `{"id":"evnt_3","type":"subscription.created","created":1,"data":{"id":"sub_1","status":"active",
	 "plan":{"id":"p"},"metadata":{"seats":"many"}}}`
	if _, err := parse("whook_test", body); err == nil {
		t.Fatal("bad seats accepted")
	}
}

// 追加のサービスアカウントの枠の数は、契約のメタデータ machine_seats で受ける。
func TestMachineSeatsMetadata(t *testing.T) {
	body := `{"id":"evnt_4","type":"subscription.created","created":1,"data":{"id":"sub_1","status":"active",
	 "plan":{"id":"p"},"metadata":{"seats":"4","machine_seats":"2"}}}`
	snaps, err := parse("whook_test", body)
	if err != nil || snaps[0].Quantity != 4 || snaps[0].MachineSeats != 2 {
		t.Fatalf("%+v %v", snaps, err)
	}
	bad := `{"id":"evnt_5","type":"subscription.created","created":1,"data":{"id":"sub_1","status":"active",
	 "plan":{"id":"p"},"metadata":{"machine_seats":"-1"}}}`
	if _, err := parse("whook_test", bad); err == nil {
		t.Fatal("bad machine_seats accepted")
	}
}
