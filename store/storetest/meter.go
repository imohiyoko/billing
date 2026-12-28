package storetest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

func testMeters(t *testing.T, newStore func(*testing.T, *Clock) billing.Store) {
	ctx := context.Background()
	clock := &Clock{T: t0}
	s := newStore(t, clock)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, sub := range []billing.Subscription{
		{ID: "stripe:b", Provider: "stripe", CustomerID: "cus_1", OrgID: "org_1", Meter: "units", Status: billing.StatusActive},
		{ID: "stripe:a", Provider: "stripe", CustomerID: "cus_1", OrgID: "org_2", Meter: "units", Status: billing.StatusEnded},
		{ID: "stripe:c", Provider: "stripe", CustomerID: "cus_1", OrgID: "org_1", Meter: "other", Status: billing.StatusActive},
		{ID: "stripe:d", Provider: "stripe", CustomerID: "cus_1", OrgID: "org_1", Status: billing.StatusActive},
	} {
		sub.LastEventAt = t0
		_, err := s.Update(ctx, "e"+sub.ID, sub.ID, put(sub))
		must(err)
	}
	for want, f := range map[string]billing.MeterSubscriptionFilter{
		"[stripe:b]":          {Meter: "units", OrgID: "org_1"},
		"[stripe:a stripe:b]": {Meter: "units", Provider: "stripe", CustomerID: "cus_1"},
		"[]":                  {OrgID: "org_1"}, // メーターの無い契約は出さない
	} {
		subs, err := s.MeterSubscriptions(ctx, f)
		must(err)
		ids := []string{}
		for _, sub := range subs {
			ids = append(ids, sub.ID)
		}
		if fmt.Sprint(ids) != want {
			t.Errorf("MeterSubscriptions(%+v) = %v, want %s", f, ids, want)
		}
	}

	ev := func(org, id, op string, units int64, at time.Duration) billing.MeterEvent {
		return billing.MeterEvent{OrgID: org, EventID: id, SubscriptionID: "stripe:b", Meter: "units", Operation: op,
			Quantity: 2, Units: units, OccurredAt: t0.Add(at)}
	}
	added, err := s.AddMeterEvents(ctx, []billing.MeterEvent{
		ev("org_1", "1", "search", 2, 10*time.Second),
		ev("org_1", "2", "agent", 100, 20*time.Second),
		ev("org_1", "1", "search", 9, 30*time.Second), // 同じ呼び出しの中の重複
		ev("org_2", "1", "search", 4, 70*time.Second), // 別の Org の同じ ID は別のもの
		ev("org_1", "3", "search", 8, 130*time.Second),
	})
	must(err)
	if fmt.Sprint(added) != "[{true 0} {true 0} {false 0} {true 0} {true 0}]" {
		t.Fatalf("added = %v", added)
	}
	added, err = s.AddMeterEvents(ctx, []billing.MeterEvent{ev("org_1", "2", "agent", 7, 0)})
	must(err)
	if added[0].Added {
		t.Fatal("duplicate was added")
	}

	must(s.BuildMeterReports(ctx, t0.Add(2*time.Minute)))
	must(s.BuildMeterReports(ctx, t0.Add(2*time.Minute))) // 2 回まとめても増えない
	got, err := s.ClaimMeterReports(ctx, time.Minute, 10)
	must(err)
	if len(got) != 2 {
		t.Fatalf("reports = %+v", got)
	}
	if got[0].Units != 102 {
		got[0], got[1] = got[1], got[0]
	}
	a, b := got[0], got[1]
	if a.Units != 102 || !a.OccurredAt.Equal(t0.Add(20*time.Second)) || a.SubscriptionID != "stripe:b" || a.Meter != "units" ||
		a.MaybeSentAt != nil || b.Units != 4 || a.ID == b.ID || a.ID == "" {
		t.Fatalf("reports = %+v", got)
	}
	// 取り出した報告は lease の間は出てこない。過ぎたら、届いたかもしれない時刻が付いて出てくる
	if again, _ := s.ClaimMeterReports(ctx, time.Minute, 10); len(again) != 0 {
		t.Fatalf("claimed twice: %+v", again)
	}
	must(s.SettleMeterReport(ctx, b.ID, billing.ReportDead, nil, "bad"))
	clock.T = t0.Add(time.Minute)
	again, err := s.ClaimMeterReports(ctx, time.Minute, 10)
	must(err)
	if len(again) != 1 || again[0].ID != a.ID || again[0].MaybeSentAt == nil || !again[0].MaybeSentAt.Equal(t0) {
		t.Fatalf("after lease = %+v", again)
	}
	// 届いていないと分かれば消せる。待ちの間は出てこない
	must(s.SettleMeterReport(ctx, a.ID, billing.ReportPending, nil, "down"))
	if x, _ := s.ClaimMeterReports(ctx, time.Minute, 10); len(x) != 0 {
		t.Fatalf("no backoff: %+v", x)
	}
	clock.T = clock.T.Add(time.Hour)
	again, err = s.ClaimMeterReports(ctx, time.Minute, 10)
	must(err)
	if len(again) != 1 || again[0].MaybeSentAt != nil {
		t.Fatalf("after backoff = %+v", again)
	}
	must(s.SettleMeterReport(ctx, a.ID, billing.ReportSent, nil, ""))
	clock.T = clock.T.Add(time.Hour)
	if x, _ := s.ClaimMeterReports(ctx, time.Minute, 10); len(x) != 0 {
		t.Fatalf("sent report came back: %+v", x)
	}

	totals, err := s.MeterTotals(ctx, billing.MeterTotalFilter{OrgID: "org_1", From: t0, To: t0.Add(time.Hour)})
	must(err)
	want := []billing.MeterTotal{{Meter: "units", Operation: "agent", Quantity: 2, Units: 100, SentUnits: 100},
		{Meter: "units", Operation: "search", Quantity: 4, Units: 10, SentUnits: 2}}
	if fmt.Sprint(totals) != fmt.Sprint(want) {
		t.Fatalf("totals = %+v", totals)
	}
	totals, err = s.MeterTotals(ctx, billing.MeterTotalFilter{OrgID: "org_2", From: t0, To: t0.Add(70 * time.Second)})
	must(err)
	if len(totals) != 0 { // To は含まない
		t.Fatalf("totals before = %+v", totals)
	}
	totals, _ = s.MeterTotals(ctx, billing.MeterTotalFilter{OrgID: "org_2", From: t0.Add(70 * time.Second), To: t0.Add(time.Hour)})
	if len(totals) != 1 || totals[0].DeadUnits != 4 || totals[0].SentUnits != 0 {
		t.Fatalf("dead totals = %+v", totals)
	}
}

// 同時に記録・まとめ・取り出しをしても、使用量は 1 回だけ報告に入り、報告は 1 回だけ取り出される。
func testMetersConcurrent(t *testing.T, newStore func(*testing.T, *Clock) billing.Store) {
	ctx := context.Background()
	s := newStore(t, &Clock{T: t0})
	var mu sync.Mutex
	var units int64
	seen := map[string]bool{}
	claim := func() {
		if err := s.BuildMeterReports(ctx, t0.Add(time.Hour)); err != nil {
			t.Error(err)
		}
		rs, err := s.ClaimMeterReports(ctx, time.Hour, 1000)
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, r := range rs {
			if seen[r.ID] {
				t.Errorf("%s claimed twice", r.ID)
			}
			seen[r.ID] = true
			units += r.Units
		}
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := range 25 {
				_, err := s.AddMeterEvents(ctx, []billing.MeterEvent{{OrgID: "org_1", EventID: fmt.Sprint(i), SubscriptionID: "stripe:a",
					Meter: "units", Operation: "op", Quantity: 1, Units: 3, OccurredAt: t0.Add(time.Duration(i) * 7 * time.Second)}})
				if err != nil {
					t.Error(err)
				}
				claim()
			}
		})
	}
	wg.Wait()
	claim()
	if units != 75 {
		t.Fatalf("units = %d, want 75", units)
	}
}
