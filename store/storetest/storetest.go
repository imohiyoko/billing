// Package storetest は billing.Store の実装が満たすべき振る舞いのテスト（契約テスト）。
package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

// Clock はテストから時刻を進めるための時計。Store の Now に渡す。
type Clock struct{ T time.Time }

func (c *Clock) Now() time.Time { return c.T }

// Run は newStore が返す空の Store に対して契約テストを走らせる。
func Run(t *testing.T, newStore func(t *testing.T, clock *Clock) billing.Store) {
	t.Run("UpdateAndRead", func(t *testing.T) { testUpdate(t, newStore) })
	t.Run("Refs", func(t *testing.T) { testRefs(t, newStore) })
	t.Run("Outbox", func(t *testing.T) { testOutbox(t, newStore) })
	t.Run("EndingBy", func(t *testing.T) { testEndingBy(t, newStore) })
	t.Run("ListAndPending", func(t *testing.T) { testList(t, newStore) })
	t.Run("Invoices", func(t *testing.T) { testInvoices(t, newStore) })
	t.Run("Meters", func(t *testing.T) { testMeters(t, newStore) })
	t.Run("MetersConcurrent", func(t *testing.T) { testMetersConcurrent(t, newStore) })
	t.Run("Credits", func(t *testing.T) { testCredits(t, newStore) })
	t.Run("CreditsConcurrent", func(t *testing.T) { testCreditsConcurrent(t, newStore) })
}

func testList(t *testing.T, newStore func(*testing.T, *Clock) billing.Store) {
	ctx := context.Background()
	s := newStore(t, &Clock{T: t0})
	for i, id := range []string{"stripe:c", "stripe:a", "payjp:b"} {
		sub := billing.Subscription{ID: id, Provider: "p", ProviderID: id, Status: billing.StatusActive, LastEventAt: t0}
		var ops []billing.Op
		if id == "stripe:a" {
			ops = []billing.Op{
				{Key: "k1", SourceRef: id, Kind: billing.OpGrant, CreatedAt: t0},
				{Key: "k2", Dest: billing.DestCRM, SourceRef: id, Kind: "started", CreatedAt: t0},
			}
		}
		if _, err := s.Update(ctx, "e"+string(rune('0'+i)), id, put(sub, ops...)); err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	after := ""
	for {
		page, err := s.Subscriptions(ctx, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, sub := range page {
			ids = append(ids, sub.ID)
		}
		after = page[len(page)-1].ID
	}
	if want := []string{"payjp:b", "stripe:a", "stripe:c"}; !slicesEqual(ids, want) {
		t.Fatalf("Subscriptions = %v, want %v", ids, want)
	}

	has := func(sub, dest string) bool {
		t.Helper()
		ok, err := s.HasPending(ctx, sub, dest)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !has("stripe:a", "") || !has("stripe:a", billing.DestCRM) || has("stripe:c", "") {
		t.Fatal("HasPending before sending")
	}
	ops, err := s.Pending(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range ops {
		if op.Dest == "" {
			if err := s.Done(ctx, op.Seq); err != nil {
				t.Fatal(err)
			}
		} else if err := s.Dead(ctx, op.Seq, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if has("stripe:a", "") || has("stripe:a", billing.DestCRM) {
		t.Fatal("HasPending after done/dead")
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

var t0 = time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)

func put(sub billing.Subscription, ops ...billing.Op) func(billing.Subscription, bool) (billing.Subscription, []billing.Op, error) {
	return func(billing.Subscription, bool) (billing.Subscription, []billing.Op, error) { return sub, ops, nil }
}

func testUpdate(t *testing.T, newStore func(*testing.T, *Clock) billing.Store) {
	ctx := context.Background()
	s := newStore(t, &Clock{T: t0})
	end := t0.Add(time.Hour)
	sub := billing.Subscription{ID: "stripe:sub_1", Provider: "stripe", ProviderID: "sub_1", CustomerID: "cus_1",
		OrgID: "org_1", PayerOrgID: "org_pay", PlanID: "pro", Seats: 3, MachineSeats: 2, Status: billing.StatusActive,
		EndsAt: &end, LastEventAt: t0, Plans: []billing.PlanPeriod{{PlanID: "basic", Since: t0.Add(-time.Hour)}, {PlanID: "pro", Since: t0}}}

	var sawFound bool
	dup, err := s.Update(ctx, "e1", sub.ID, func(cur billing.Subscription, found bool) (billing.Subscription, []billing.Op, error) {
		sawFound = found
		return sub, nil, nil
	})
	if err != nil || dup || sawFound {
		t.Fatalf("first update: dup=%v found=%v err=%v", dup, sawFound, err)
	}
	got, ok, err := s.Subscription(ctx, sub.ID)
	if err != nil || !ok {
		t.Fatalf("read: %v %v", ok, err)
	}
	if got.ID != sub.ID || got.Provider != "stripe" || got.ProviderID != "sub_1" || got.CustomerID != "cus_1" ||
		got.OrgID != "org_1" || got.PayerOrgID != "org_pay" || got.PlanID != "pro" || got.Seats != 3 || got.MachineSeats != 2 ||
		got.Status != billing.StatusActive || got.EndsAt == nil || !got.EndsAt.Equal(end) || !got.LastEventAt.Equal(t0) ||
		len(got.Plans) != 2 || got.Plans[0] != sub.Plans[0] || got.Plans[1] != sub.Plans[1] {
		t.Fatalf("read = %+v", got)
	}

	// 同じイベントは 2 回目を処理しない
	dup, err = s.Update(ctx, "e1", sub.ID, func(billing.Subscription, bool) (billing.Subscription, []billing.Op, error) {
		t.Fatal("fn called for a duplicate event")
		return sub, nil, nil
	})
	if err != nil || !dup {
		t.Fatalf("duplicate: dup=%v err=%v", dup, err)
	}

	// fn が失敗したら何も残さない（同じイベントを後で処理できる）
	boom := errors.New("boom")
	_, err = s.Update(ctx, "e2", sub.ID, func(cur billing.Subscription, found bool) (billing.Subscription, []billing.Op, error) {
		if !found || cur.PlanID != "pro" {
			t.Errorf("fn got found=%v cur=%+v", found, cur)
		}
		cur.PlanID = "changed"
		return cur, []billing.Op{{Key: "k", SourceRef: sub.ID, Kind: billing.OpEnd}}, boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if got, _, _ := s.Subscription(ctx, sub.ID); got.PlanID != "pro" {
		t.Fatalf("failed update was saved: %+v", got)
	}
	if ops, _ := s.Pending(ctx, 10); len(ops) != 0 {
		t.Fatalf("failed update queued ops: %+v", ops)
	}
	if dup, err := s.Update(ctx, "e2", sub.ID, put(sub)); err != nil || dup {
		t.Fatalf("retry after failure: dup=%v err=%v", dup, err)
	}
	if _, ok, _ := s.Subscription(ctx, "stripe:nope"); ok {
		t.Fatal("unknown subscription found")
	}
}

func testRefs(t *testing.T, newStore func(*testing.T, *Clock) billing.Store) {
	ctx := context.Background()
	s := newStore(t, &Clock{T: t0})
	acct := billing.ExternalRef{System: "salesforce", Kind: "account", ID: "001"}
	cus := billing.ExternalRef{System: "stripe", Kind: "customer", ID: "cus_1"}
	opp := billing.ExternalRef{System: "salesforce", Kind: "opportunity", ID: "006"}
	sub := billing.Subscription{ID: "stripe:sub_1", Provider: "stripe", ProviderID: "sub_1", OrgID: "org_1",
		PayerOrgID: "org_pay", LastEventAt: t0, Refs: []billing.ExternalRef{opp}, CustomerRefs: []billing.ExternalRef{cus, acct}}
	if _, err := s.Update(ctx, "e1", sub.ID, put(sub)); err != nil {
		t.Fatal(err)
	}
	// 2 回目は足すだけ（重複しない）
	sub.LastEventAt = t0.Add(time.Minute)
	if _, err := s.Update(ctx, "e2", sub.ID, put(sub)); err != nil {
		t.Fatal(err)
	}

	c, ok, err := s.Customer(ctx, "org_pay")
	if err != nil || !ok || c.OrgID != "org_pay" || len(c.Refs) != 2 || c.Refs[0] != acct || c.Refs[1] != cus {
		t.Fatalf("customer = %+v %v %v", c, ok, err)
	}
	got, _, _ := s.Subscription(ctx, sub.ID)
	if len(got.Refs) != 1 || got.Refs[0] != opp || len(got.CustomerRefs) != 0 {
		t.Fatalf("subscription refs = %+v / %+v", got.Refs, got.CustomerRefs)
	}
	if o, ok, _ := s.FindRef(ctx, acct); !ok || o != (billing.Owner{Type: billing.OwnerCustomer, ID: "org_pay"}) {
		t.Fatalf("find account = %+v %v", o, ok)
	}
	if o, ok, _ := s.FindRef(ctx, opp); !ok || o != (billing.Owner{Type: billing.OwnerSubscription, ID: sub.ID}) {
		t.Fatalf("find opportunity = %+v %v", o, ok)
	}

	// 別の顧客に同じ ID を付けようとしても付け替えない
	other := billing.Subscription{ID: "stripe:sub_2", Provider: "stripe", ProviderID: "sub_2", OrgID: "org_2",
		PayerOrgID: "org_2", LastEventAt: t0, CustomerRefs: []billing.ExternalRef{acct}}
	if _, err := s.Update(ctx, "e3", other.ID, put(other)); err != nil {
		t.Fatal(err)
	}
	if o, _, _ := s.FindRef(ctx, acct); o.ID != "org_pay" {
		t.Fatalf("ref moved to %+v", o)
	}
	if c, ok, _ := s.Customer(ctx, "org_2"); !ok || len(c.Refs) != 0 {
		t.Fatalf("org_2 = %+v %v", c, ok)
	}
	if _, ok, _ := s.Customer(ctx, "org_none"); ok {
		t.Fatal("unknown customer found")
	}
	if _, ok, _ := s.FindRef(ctx, billing.ExternalRef{System: "x", Kind: "y", ID: "z"}); ok {
		t.Fatal("unknown ref found")
	}
}

func testOutbox(t *testing.T, newStore func(*testing.T, *Clock) billing.Store) {
	ctx := context.Background()
	clock := &Clock{T: t0}
	s := newStore(t, clock)
	op := func(key, ref string, kind billing.OpKind) billing.Op {
		return billing.Op{Key: key, SourceRef: ref, Kind: kind, OrgID: "org_1", PayerOrgID: "org_p", PlanID: "pro",
			Seats: 2, MachineSeats: 1, Reason: "r", CreatedAt: t0}
	}
	a := billing.Subscription{ID: "a", LastEventAt: t0}
	b := billing.Subscription{ID: "b", LastEventAt: t0}
	if _, err := s.Update(ctx, "e1", "a", put(a, op("a1", "a", billing.OpGrant), op("a2", "a", billing.OpSuspend))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(ctx, "e2", "b", put(b, op("b1", "b", billing.OpGrant))); err != nil {
		t.Fatal(err)
	}
	crm := op("a-crm", "a", billing.OpKind(billing.CRMStarted))
	crm.Dest = billing.DestCRM
	if _, err := s.Update(ctx, "e3", "a", put(a, crm)); err != nil {
		t.Fatal(err)
	}
	all, err := s.Pending(ctx, 10)
	if err != nil || len(all) != 4 || all[3].Dest != billing.DestCRM {
		t.Fatalf("pending with crm = %+v %v", all, err)
	}
	crmSeq := all[3].Seq
	ops := all[:3]
	if err != nil || len(ops) != 3 {
		t.Fatalf("pending = %+v %v", ops, err)
	}
	if ops[0].Key != "a1" || ops[1].Key != "a2" || ops[2].Key != "b1" || !(ops[0].Seq < ops[1].Seq && ops[1].Seq < ops[2].Seq) {
		t.Fatalf("order = %+v", ops)
	}
	want := op("a1", "a", billing.OpGrant)
	want.Seq = ops[0].Seq
	if got := ops[0]; got.Key != want.Key || got.Kind != want.Kind || got.OrgID != want.OrgID || got.PayerOrgID != want.PayerOrgID ||
		got.PlanID != want.PlanID || got.Seats != want.Seats || got.MachineSeats != want.MachineSeats || got.Reason != want.Reason || !got.CreatedAt.Equal(t0) {
		t.Fatalf("op = %+v", got)
	}
	if ops, _ := s.Pending(ctx, 1); len(ops) != 1 {
		t.Fatalf("limit: %d", len(ops))
	}

	// a1 を失敗させると、待ちの間は a2 も出てこない
	if err := s.Retry(ctx, ops[0].Seq, "down"); err != nil {
		t.Fatal(err)
	}
	if err := s.Done(ctx, ops[2].Seq); err != nil {
		t.Fatal(err)
	}
	// 送り先が違えば待たせない
	if got, _ := s.Pending(ctx, 10); len(got) != 1 || got[0].Seq != crmSeq {
		t.Fatalf("pending while waiting = %+v", got)
	}
	if err := s.Done(ctx, crmSeq); err != nil {
		t.Fatal(err)
	}
	clock.T = t0.Add(time.Hour)
	got, _ := s.Pending(ctx, 10)
	if len(got) != 2 || got[0].Key != "a1" {
		t.Fatalf("pending after wait = %+v", got)
	}
	if err := s.Dead(ctx, got[0].Seq, "gave up"); err != nil {
		t.Fatal(err)
	}
	if err := s.Done(ctx, got[1].Seq); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Pending(ctx, 10); len(got) != 0 {
		t.Fatalf("pending at end = %+v", got)
	}
}

func testEndingBy(t *testing.T, newStore func(*testing.T, *Clock) billing.Store) {
	ctx := context.Background()
	s := newStore(t, &Clock{T: t0})
	at := func(d time.Duration) *time.Time { x := t0.Add(d); return &x }
	for i, sub := range []billing.Subscription{
		{ID: "s1", Status: billing.StatusActive, EndsAt: at(time.Hour)},
		{ID: "s2", Status: billing.StatusActive, EndsAt: at(3 * time.Hour)},
		{ID: "s3", Status: billing.StatusEnded, EndsAt: at(time.Hour)},
		{ID: "s4", Status: billing.StatusActive},
	} {
		sub.LastEventAt = t0
		if _, err := s.Update(ctx, "e"+sub.ID, sub.ID, put(sub)); err != nil {
			t.Fatal(i, err)
		}
	}
	got, err := s.EndingBy(ctx, t0.Add(2*time.Hour))
	if err != nil || len(got) != 1 || got[0].ID != "s1" {
		t.Fatalf("ending = %+v %v", got, err)
	}
}
