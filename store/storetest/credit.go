package storetest

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

func testCredits(t *testing.T, newStore func(*testing.T, *Clock) billing.Store) {
	ctx := context.Background()
	s := newStore(t, &Clock{T: t0})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	day := 24 * time.Hour
	grant := func(l billing.CreditLot, want bool, refs ...billing.ExternalRef) {
		t.Helper()
		l.OrgID, l.Meter = "org_1", "units"
		got, err := s.GrantCredit(ctx, l, refs)
		must(err)
		if got != want {
			t.Errorf("GrantCredit(%s, %d) = %v", l.ID, l.Units, got)
		}
	}
	paid := billing.CreditLot{ID: "stripe:pi_1", PayerOrgID: "org_p", Kind: billing.CreditPaid, Units: 100, Amount: 1100, Currency: "jpy",
		StartsAt: t0, ExpiresAt: t0.Add(10 * day)}
	ref := billing.ExternalRef{System: "stripe", Kind: "customer", ID: "cus_1"}
	grant(paid, true, ref)
	paid.Units = 999
	grant(paid, false, ref) // 買ったものは、同じ支払いが何度届いても変わらない
	plan := billing.CreditLot{ID: "plan:a", Kind: billing.CreditIncluded, SubscriptionID: "stripe:a", Units: 10, StartsAt: t0, ExpiresAt: t0.Add(5 * day)}
	grant(plan, true)
	plan.Units = 5
	grant(plan, false)
	plan.Units = 30
	grant(plan, true) // 無料分は多い方に合わせる
	if c, ok, err := s.Customer(ctx, "org_p"); err != nil || !ok || len(c.Refs) != 1 || c.Refs[0] != ref {
		t.Fatalf("customer = %+v %v %v", c, ok, err)
	}

	ev := func(id string, units int64, at time.Duration, sub string, plans ...string) billing.MeterEvent {
		return billing.MeterEvent{OrgID: "org_1", EventID: id, SubscriptionID: sub, Meter: "units", Operation: "op", Quantity: 1, Units: units,
			OccurredAt: t0.Add(at), CreditSubscriptions: plans}
	}
	other := ev("6", 7, day, "")
	other.Meter = "other"
	res, err := s.AddMeterEvents(ctx, []billing.MeterEvent{
		ev("1", 20, time.Hour, "stripe:a", "stripe:a"), // 期限の近い無料分から
		ev("1", 20, time.Hour, "stripe:a", "stripe:a"), // 重複では引かない
		ev("2", 25, time.Hour, "stripe:a", "stripe:a"), // 無料分の残り 10 と、買った 15
		ev("3", 5, time.Hour, "stripe:a"),              // 使えない契約の無料分は使わない
		ev("4", 9, -time.Hour, "stripe:a"),             // 買う前に使った分には充てない
		ev("5", 200, 9*day, "stripe:a"),                // 残り 80 と、後払い 120
		other,
	})
	must(err)
	if want := "[{true 20} {false 0} {true 25} {true 5} {true 0} {true 80} {true 0}]"; fmt.Sprint(res) != want {
		t.Fatalf("results = %v, want %s", res, want)
	}
	lots, err := s.CreditLots(ctx, "org_1", t0)
	must(err)
	paid.Units, plan.Units = 100, 30
	paid.Used, plan.Used = 100, 30
	for _, l := range []*billing.CreditLot{&paid, &plan} {
		l.OrgID, l.Meter = "org_1", "units"
	}
	if want := []billing.CreditLot{plan, paid}; !reflect.DeepEqual(lots, want) {
		t.Fatalf("lots = %+v, want %+v", lots, want)
	}
	if lots, _ = s.CreditLots(ctx, "org_1", t0.Add(5*day)); len(lots) != 1 || lots[0].ID != paid.ID {
		t.Fatalf("unexpired lots = %+v", lots)
	}

	// 後払いにするのは、クレジットで足りない分だけ。契約の無い使用量は送らない
	must(s.BuildMeterReports(ctx, t0.Add(30*day)))
	reports, err := s.ClaimMeterReports(ctx, time.Minute, 10)
	must(err)
	var sum int64
	for _, r := range reports {
		sum += r.Units
		must(s.SettleMeterReport(ctx, r.ID, billing.ReportSent, nil, ""))
	}
	if len(reports) != 2 || sum != 129 {
		t.Fatalf("reports = %+v", reports)
	}
	totals, err := s.MeterTotals(ctx, billing.MeterTotalFilter{OrgID: "org_1", From: t0.Add(-day), To: t0.Add(30 * day)})
	must(err)
	want := []billing.MeterTotal{{Meter: "other", Operation: "op", Quantity: 1, Units: 7, UncoveredUnits: 7},
		{Meter: "units", Operation: "op", Quantity: 5, Units: 259, CreditUnits: 130, SentUnits: 129}}
	if !reflect.DeepEqual(totals, want) {
		t.Fatalf("totals = %+v", totals)
	}

	revoke := func(units int64, at time.Duration, want bool) {
		t.Helper()
		got, err := s.RevokeCredit(ctx, paid.ID, units, t0.Add(at))
		must(err)
		if got != want {
			t.Errorf("RevokeCredit(%d) = %v", units, got)
		}
	}
	revoke(50, time.Hour, true)
	revoke(50, 2*time.Hour, false)
	revoke(10, time.Minute, false) // 古い返金の知らせ
	revoke(100, 3*time.Hour, true)
	revoke(60, 3*time.Hour, false) // 同じ時刻なら、少ない方が古い
	l, ok, err := s.CreditLot(ctx, paid.ID)
	must(err)
	if !ok || l.Revoked != 100 || l.Remaining() != 0 {
		t.Fatalf("lot = %+v", l)
	}
	if _, ok, err := s.CreditLot(ctx, "none"); ok || err != nil {
		t.Fatal(ok, err)
	}
}

// 同時に記録しても、残高より多くは充てない。
func testCreditsConcurrent(t *testing.T, newStore func(*testing.T, *Clock) billing.Store) {
	ctx := context.Background()
	s := newStore(t, &Clock{T: t0})
	for i, units := range []int64{100, 57} {
		if _, err := s.GrantCredit(ctx, billing.CreditLot{ID: fmt.Sprint("lot", i), OrgID: "org_1", PayerOrgID: "org_1", Kind: billing.CreditPaid, Meter: "units",
			Units: units, StartsAt: t0, ExpiresAt: t0.Add(time.Duration(2-i) * time.Hour)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var credit int64
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := range 40 { // 同じ event_id を 4 本で取り合う
				res, err := s.AddMeterEvents(ctx, []billing.MeterEvent{{OrgID: "org_1", EventID: fmt.Sprint(i), SubscriptionID: "stripe:a",
					Meter: "units", Operation: "op", Quantity: 1, Units: 5, OccurredAt: t0.Add(time.Minute)}})
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				credit += res[0].CreditUnits
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	var used int64
	lots, err := s.CreditLots(ctx, "org_1", t0)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lots {
		used += l.Used
	}
	if credit != 157 || used != 157 {
		t.Fatalf("credit = %d, used = %d, want 157", credit, used)
	}
}
