package billing_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/store/memory"
)

type recSink struct {
	ops  []billing.Op
	fail func(billing.Op) error
}

func (r *recSink) Apply(_ context.Context, op billing.Op) error {
	if r.fail != nil {
		if err := r.fail(op); err != nil {
			return err
		}
	}
	r.ops = append(r.ops, op)
	return nil
}

func (r *recSink) kinds() string {
	var s []string
	for _, op := range r.ops {
		k := string(op.Kind) + ":" + op.PlanID
		s = append(s, k)
	}
	return strings.Join(s, " ")
}

type env struct {
	t     *testing.T
	svc   *billing.Service
	store *memory.Store
	sink  *recSink
	now   time.Time
	n     int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	cat, err := billing.LoadCatalog(strings.NewReader(`{"prices":[
		{"provider":"stripe","price":"price_basic","plan":"basic"},
		{"provider":"stripe","price":"price_pro","plan":"pro"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, store: memory.New(), sink: &recSink{}, now: time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)}
	e.store.Now = func() time.Time { return e.now }
	e.svc = &billing.Service{Store: e.store, Catalog: cat, Sink: e.sink, Now: func() time.Time { return e.now }}
	return e
}

// send はスナップショットを 1 件適用して送る。
func (e *env) send(state billing.SubState, price string, qty int) {
	e.t.Helper()
	e.n++
	e.now = e.now.Add(time.Minute)
	snap := billing.Snapshot{
		Provider: "stripe", EventID: "evt_" + string(rune('a'+e.n)), OccurredAt: e.now,
		SubscriptionID: "sub_1", PriceID: price, Quantity: qty, State: state,
		PeriodEnd: e.now.Add(30 * 24 * time.Hour), Metadata: map[string]string{"org_id": "org_1"},
	}
	if err := e.svc.Apply(context.Background(), snap); err != nil {
		e.t.Fatal(err)
	}
	e.dispatch()
}

func (e *env) dispatch() {
	e.t.Helper()
	if _, err := e.svc.Dispatch(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) want(kinds string) {
	e.t.Helper()
	if got := e.sink.kinds(); got != kinds {
		e.t.Fatalf("ops = %q, want %q", got, kinds)
	}
	e.sink.ops = nil
}

func TestLifecycle(t *testing.T) {
	e := newEnv(t)
	e.send(billing.SubPending, "price_basic", 3)
	e.want("")
	e.send(billing.SubActive, "price_basic", 3)
	e.want("grant:basic")
	e.send(billing.SubActive, "price_basic", 3) // 変化なし
	e.want("")
	e.send(billing.SubActive, "price_basic", 5)
	e.want("set_seats:basic")
	e.send(billing.SubUnpaid, "price_basic", 5)
	e.want("suspend:basic")
	e.send(billing.SubActive, "price_basic", 5)
	e.want("resume:basic")
	e.send(billing.SubActive, "price_pro", 5)
	e.want("grant:pro end:basic")
	e.send(billing.SubEnded, "price_pro", 5)
	e.want("end:pro")
	e.send(billing.SubActive, "price_pro", 5) // 終えた契約は戻さない
	e.want("")
}

func TestGrantCarriesOrgAndSeats(t *testing.T) {
	e := newEnv(t)
	e.send(billing.SubActive, "price_basic", 3)
	op := e.sink.ops[0]
	if op.OrgID != "org_1" || op.PayerOrgID != "org_1" || op.Seats != 3 || op.SourceRef != "stripe:sub_1" {
		t.Fatalf("grant = %+v", op)
	}
}

func TestStartsUnpaid(t *testing.T) {
	e := newEnv(t)
	e.send(billing.SubUnpaid, "price_basic", 1)
	e.want("grant:basic suspend:basic")
}

func TestDuplicateAndStaleEvents(t *testing.T) {
	e := newEnv(t)
	snap := billing.Snapshot{Provider: "stripe", EventID: "evt_1", OccurredAt: e.now, SubscriptionID: "sub_1",
		PriceID: "price_basic", Quantity: 1, State: billing.SubActive, Metadata: map[string]string{"org_id": "org_1"}}
	ctx := context.Background()
	for range 2 {
		if err := e.svc.Apply(ctx, snap); err != nil {
			t.Fatal(err)
		}
	}
	e.dispatch()
	e.want("grant:basic")

	// 後から届いた古いスナップショットは捨てる
	stale := snap
	stale.EventID, stale.OccurredAt, stale.State = "evt_0", e.now.Add(-time.Hour), billing.SubEnded
	if err := e.svc.Apply(ctx, stale); err != nil {
		t.Fatal(err)
	}
	e.dispatch()
	e.want("")
}

func TestCancelingEndsAtPeriodEnd(t *testing.T) {
	e := newEnv(t)
	e.send(billing.SubActive, "price_basic", 1)
	e.want("grant:basic")
	e.send(billing.SubCanceling, "price_basic", 1)
	e.want("")
	ctx := context.Background()
	if err := e.svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	e.dispatch()
	e.want("")
	e.now = e.now.Add(31 * 24 * time.Hour)
	for range 2 {
		if err := e.svc.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	e.dispatch()
	e.want("end:basic")
}

func TestUnknownPriceAndMissingOrg(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	err := e.svc.Apply(ctx, billing.Snapshot{Provider: "stripe", EventID: "x", SubscriptionID: "s",
		PriceID: "price_nope", State: billing.SubActive})
	if !errors.Is(err, billing.ErrUnknownPrice) {
		t.Fatalf("err = %v", err)
	}
	err = e.svc.Apply(ctx, billing.Snapshot{Provider: "stripe", EventID: "y", SubscriptionID: "s",
		PriceID: "price_basic", State: billing.SubActive})
	if !errors.Is(err, billing.ErrNoOrg) {
		t.Fatalf("err = %v", err)
	}
	// 失敗したイベントは処理済みにしない（設定を直した後の再送で通る）
	err = e.svc.Apply(ctx, billing.Snapshot{Provider: "stripe", EventID: "y", SubscriptionID: "s",
		PriceID: "price_basic", State: billing.SubActive, Metadata: map[string]string{"org_id": "o"}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDispatchKeepsOrderAndRetries(t *testing.T) {
	e := newEnv(t)
	down := true
	e.sink.fail = func(billing.Op) error {
		if down {
			return errors.New("unavailable")
		}
		return nil
	}
	e.send(billing.SubActive, "price_basic", 1)
	e.send(billing.SubUnpaid, "price_basic", 1)
	e.want("")
	down = false
	e.dispatch()
	e.want("") // まだ待ち時間の中
	e.now = e.now.Add(time.Hour)
	e.dispatch()
	e.want("grant:basic suspend:basic")
}

func TestPermanentFailureIsDropped(t *testing.T) {
	e := newEnv(t)
	e.sink.fail = func(op billing.Op) error {
		if op.Kind == billing.OpSetSeats {
			return billing.Permanent(errors.New("seats_exhausted"))
		}
		return nil
	}
	e.send(billing.SubActive, "price_basic", 5)
	e.send(billing.SubActive, "price_basic", 2)
	e.send(billing.SubUnpaid, "price_basic", 2)
	e.want("grant:basic suspend:basic")
	if dead := e.store.DeadOps(); len(dead) != 1 || dead[0].Kind != billing.OpSetSeats {
		t.Fatalf("dead = %+v", dead)
	}
}

func TestEndWithRemovedPrice(t *testing.T) {
	e := newEnv(t)
	e.send(billing.SubActive, "price_basic", 1)
	e.want("grant:basic")
	e.send(billing.SubEnded, "price_gone", 1)
	e.want("end:basic")
}

func TestRefsFromMetadata(t *testing.T) {
	e := newEnv(t)
	snap := billing.Snapshot{Provider: "stripe", EventID: "evt_r", OccurredAt: e.now, SubscriptionID: "sub_1",
		CustomerID: "cus_9", PriceID: "price_basic", Quantity: 1, State: billing.SubActive,
		Metadata: map[string]string{
			"org_id": "org_1", "payer_org_id": "org_pay",
			"customer_ref.salesforce.account":         "001",
			"subscription_ref.salesforce.opportunity": "006",
			"customer_ref.broken":                     "x", // 種類が無いものは無視する
		}}
	ctx := context.Background()
	if err := e.svc.Apply(ctx, snap); err != nil {
		t.Fatal(err)
	}
	c, ok, _ := e.store.Customer(ctx, "org_pay")
	want := []billing.ExternalRef{{System: "salesforce", Kind: "account", ID: "001"}, {System: "stripe", Kind: "customer", ID: "cus_9"}}
	if !ok || len(c.Refs) != 2 || c.Refs[0] != want[0] || c.Refs[1] != want[1] {
		t.Fatalf("customer = %+v", c)
	}
	sub, _, _ := e.store.Subscription(ctx, "stripe:sub_1")
	if len(sub.Refs) != 1 || sub.Refs[0] != (billing.ExternalRef{System: "salesforce", Kind: "opportunity", ID: "006"}) {
		t.Fatalf("subscription refs = %+v", sub.Refs)
	}
}

type recCRM struct {
	events []billing.CRMEvent
	down   bool
}

func (r *recCRM) Notify(_ context.Context, ev billing.CRMEvent) error {
	if r.down {
		return errors.New("crm down")
	}
	r.events = append(r.events, ev)
	return nil
}

func (r *recCRM) types() string {
	var s []string
	for _, ev := range r.events {
		s = append(s, string(ev.Type))
	}
	r.events = nil
	return strings.Join(s, " ")
}

func TestCRMEvents(t *testing.T) {
	e := newEnv(t)
	crm := &recCRM{}
	e.svc.CRM = crm
	ctx := context.Background()
	snap := billing.Snapshot{Provider: "stripe", EventID: "evt_s", OccurredAt: e.now, SubscriptionID: "sub_1",
		CustomerID: "cus_1", PriceID: "price_basic", Quantity: 1, State: billing.SubActive,
		Metadata: map[string]string{"org_id": "org_1", "customer_ref.crm.account": "a1", "subscription_ref.crm.deal": "d1"}}
	if err := e.svc.Apply(ctx, snap); err != nil {
		t.Fatal(err)
	}
	e.dispatch()
	e.want("grant:basic")
	if len(crm.events) != 1 {
		t.Fatalf("events = %+v", crm.events)
	}
	ev := crm.events[0]
	if ev.Type != billing.CRMStarted || ev.Seats != 1 || len(ev.CustomerRefs) != 2 || len(ev.SubscriptionRefs) != 1 ||
		ev.SubscriptionRefs[0].ID != "d1" {
		t.Fatalf("event = %+v", ev)
	}
	crm.events = nil

	e.send(billing.SubActive, "price_pro", 1) // プランの付け替えは 1 つの変更
	e.want("grant:pro end:basic")
	if got := crm.types(); got != "subscription.changed" {
		t.Fatalf("plan change = %q", got)
	}

	// 営業側が落ちていても利用権は止めない
	crm.down = true
	e.send(billing.SubUnpaid, "price_pro", 1)
	e.want("suspend:pro")
	crm.down = false
	e.now = e.now.Add(time.Hour)
	e.dispatch()
	if got := crm.types(); got != "subscription.suspended" {
		t.Fatalf("after recovery = %q", got)
	}

	e.send(billing.SubEnded, "price_pro", 1)
	e.want("end:pro")
	if got := crm.types(); got != "subscription.ended" {
		t.Fatalf("end = %q", got)
	}
}
