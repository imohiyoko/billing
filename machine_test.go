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

// 追加のサービスアカウントの枠（iam の ADR 0148）。

const machineCatalog = `{"prices":[
	{"provider":"stripe","price":"price_pro","plan":"pro"},
	{"provider":"stripe","price":"price_pro_sa","plan":"pro","role":"machine_seats"},
	{"provider":"stripe","price":"price_basic","plan":"basic"},
	{"provider":"stripe","price":"price_basic_sa","plan":"basic","role":"machine_seats"},
	{"provider":"payjp","price":"pln_pro","plan":"pro"}]}`

func machineEnv(t *testing.T) *env {
	t.Helper()
	cat, err := billing.LoadCatalog(strings.NewReader(machineCatalog))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, store: memory.New(), sink: &recSink{}, now: time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)}
	e.store.Now = func() time.Time { return e.now }
	e.svc = &billing.Service{Store: e.store, Catalog: cat, Sink: e.sink, Now: func() time.Time { return e.now }}
	return e
}

// snap は品目の並びを items のとおりにしたスナップショットを作る。
func (e *env) snap(items ...billing.Item) billing.Snapshot {
	e.n++
	e.now = e.now.Add(time.Minute)
	s := billing.Snapshot{Provider: "stripe", EventID: "evt_m" + string(rune('a'+e.n)), OccurredAt: e.now, SubscriptionID: "sub_1",
		State: billing.SubActive, Metadata: map[string]string{"org_id": "org_1"}}
	if len(items) > 0 {
		s.PriceID, s.Quantity, s.Extra = items[0].PriceID, items[0].Quantity, items[1:]
	}
	return s
}

func (e *env) apply(s billing.Snapshot) error {
	e.t.Helper()
	err := e.svc.Apply(context.Background(), s)
	if err == nil {
		e.dispatch()
	}
	return err
}

func (e *env) wantSeats(seats, machine int) {
	e.t.Helper()
	if len(e.sink.ops) == 0 {
		e.t.Fatal("no ops")
	}
	op := e.sink.ops[len(e.sink.ops)-1]
	if op.Seats != seats || op.MachineSeats != machine {
		e.t.Fatalf("op %s seats = %d / %d, want %d / %d", op.Kind, op.Seats, op.MachineSeats, seats, machine)
	}
}

func TestMachineSeatsLifecycle(t *testing.T) {
	e := machineEnv(t)
	// 品目の並びは決まっていない。枠の品目が先でも本体を見つける。
	if err := e.apply(e.snap(billing.Item{PriceID: "price_pro_sa", Quantity: 2}, billing.Item{PriceID: "price_pro", Quantity: 5})); err != nil {
		t.Fatal(err)
	}
	e.wantSeats(5, 2)
	e.want("grant:pro")
	sub, _, _ := e.store.Subscription(context.Background(), "stripe:sub_1")
	if sub.Seats != 5 || sub.MachineSeats != 2 {
		t.Fatalf("subscription = %+v", sub)
	}

	// 枠だけを変えても set_seats を送り、両方の数を載せる。
	if err := e.apply(e.snap(billing.Item{PriceID: "price_pro", Quantity: 5}, billing.Item{PriceID: "price_pro_sa", Quantity: 4})); err != nil {
		t.Fatal(err)
	}
	e.wantSeats(5, 4)
	e.want("set_seats:pro")
	// 同じなら何も送らない。
	if err := e.apply(e.snap(billing.Item{PriceID: "price_pro", Quantity: 5}, billing.Item{PriceID: "price_pro_sa", Quantity: 4})); err != nil {
		t.Fatal(err)
	}
	e.want("")
	// 枠の品目を外せば 0 に戻す（人のシート数と違い 0 にできる）。
	if err := e.apply(e.snap(billing.Item{PriceID: "price_pro", Quantity: 5})); err != nil {
		t.Fatal(err)
	}
	e.wantSeats(5, 0)
	e.want("set_seats:pro")
	// プランを替えると、新しい利用権に枠の数も載せる。
	if err := e.apply(e.snap(billing.Item{PriceID: "price_basic", Quantity: 3}, billing.Item{PriceID: "price_basic_sa", Quantity: 1})); err != nil {
		t.Fatal(err)
	}
	if op := e.sink.ops[0]; op.Kind != billing.OpGrant || op.Seats != 3 || op.MachineSeats != 1 {
		t.Fatalf("grant = %+v", op)
	}
	e.want("grant:basic end:pro")
}

func TestMachineSeatsBadItems(t *testing.T) {
	e := machineEnv(t)
	cases := []struct {
		name  string
		items []billing.Item
		err   error
	}{
		{"unknown", []billing.Item{{PriceID: "price_pro", Quantity: 1}, {PriceID: "price_x", Quantity: 1}}, billing.ErrUnknownPrice},
		{"two plans", []billing.Item{{PriceID: "price_pro", Quantity: 1}, {PriceID: "price_basic", Quantity: 1}}, billing.ErrItems},
		{"no plan", []billing.Item{{PriceID: "price_pro_sa", Quantity: 1}}, billing.ErrItems},
		{"other plan's seats", []billing.Item{{PriceID: "price_pro", Quantity: 1}, {PriceID: "price_basic_sa", Quantity: 1}}, billing.ErrItems},
		{"two seat items", []billing.Item{{PriceID: "price_pro", Quantity: 1}, {PriceID: "price_pro_sa", Quantity: 1},
			{PriceID: "price_pro_sa", Quantity: 2}}, billing.ErrItems},
	}
	for _, c := range cases {
		if err := e.apply(e.snap(c.items...)); !errors.Is(err, c.err) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.err)
		}
	}
	// 終わった契約は、品目が合わなくても終えられる。
	if err := e.apply(e.snap(billing.Item{PriceID: "price_pro", Quantity: 1})); err != nil {
		t.Fatal(err)
	}
	s := e.snap(billing.Item{PriceID: "price_pro", Quantity: 1}, billing.Item{PriceID: "price_x", Quantity: 1})
	s.State = billing.SubEnded
	if err := e.apply(s); err != nil {
		t.Fatal(err)
	}
	e.want("grant:pro end:pro")
}

// 品目を 1 つしか持てない決済サービスは、契約のメタデータの数（Snapshot.MachineSeats）を使う。
func TestMachineSeatsFromMetadata(t *testing.T) {
	e := machineEnv(t)
	s := e.snap(billing.Item{PriceID: "pln_pro", Quantity: 5})
	s.Provider, s.MachineSeats = "payjp", 3
	if err := e.apply(s); err != nil {
		t.Fatal(err)
	}
	e.wantSeats(5, 3)
	e.want("grant:pro")
}

func TestCatalogRoles(t *testing.T) {
	cat, err := billing.LoadCatalog(strings.NewReader(machineCatalog))
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := cat.Plan("stripe", "price_pro_sa"); ok {
		t.Fatalf("Plan(machine price) = %q", p)
	}
	if p, ok := cat.MachinePlan("stripe", "price_pro_sa"); !ok || p != "pro" {
		t.Fatalf("MachinePlan = %q %v", p, ok)
	}
	if p, ok := cat.MachinePlan("stripe", "price_pro"); ok {
		t.Fatalf("MachinePlan(base price) = %q", p)
	}
	if p, ok := cat.Price("stripe", "pro"); !ok || p != "price_pro" {
		t.Fatalf("Price = %q %v", p, ok)
	}
	if p, ok := cat.MachinePrice("stripe", "pro"); !ok || p != "price_pro_sa" {
		t.Fatalf("MachinePrice = %q %v", p, ok)
	}
	if _, ok := cat.MachinePrice("payjp", "pro"); ok {
		t.Fatal("MachinePrice for payjp")
	}
	if _, err := billing.LoadCatalog(strings.NewReader(`{"prices":[{"provider":"stripe","price":"p","plan":"x","role":"other"}]}`)); err == nil {
		t.Fatal("unknown role accepted")
	}
}

// 突き合わせ：反映先の枠の数が記録と違えば set_seats を積む。
func TestRepairMachineSeats(t *testing.T) {
	e := machineEnv(t)
	if err := e.apply(e.snap(billing.Item{PriceID: "price_pro", Quantity: 5}, billing.Item{PriceID: "price_pro_sa", Quantity: 2})); err != nil {
		t.Fatal(err)
	}
	e.sink.ops = nil
	r := sinkReaderFunc(func(context.Context, string) ([]billing.SinkEntitlement, error) {
		return []billing.SinkEntitlement{{SourceRef: "stripe:sub_1", PlanID: "pro", Seats: 5, MachineSeats: 0, Status: billing.StatusActive}}, nil
	})
	rep, err := e.svc.ReconcileSink(context.Background(), r)
	if err != nil || rep.Fixed != 1 {
		t.Fatalf("ReconcileSink = %+v, %v", rep, err)
	}
	e.dispatch()
	e.wantSeats(5, 2)
	e.want("set_seats:pro")
}

type sinkReaderFunc func(context.Context, string) ([]billing.SinkEntitlement, error)

func (f sinkReaderFunc) Entitlements(ctx context.Context, orgID string) ([]billing.SinkEntitlement, error) {
	return f(ctx, orgID)
}

// 購入の入り口：枠を買うときは 2 つ目の品目にサービスアカウントの枠の価格を載せる。
func TestCheckoutMachineSeats(t *testing.T) {
	e := machineEnv(t)
	ctx := context.Background()
	fc := &checkoutProvider{}
	providers := map[string]billing.Provider{"stripe": fc}
	req := billing.CheckoutRequest{Provider: "stripe", PlanID: "pro", Quantity: 5, MachineSeats: 2, OrgID: "org_1",
		SuccessURL: "https://ok", CancelURL: "https://ng"}
	if _, err := e.svc.Checkout(ctx, providers, req); err != nil {
		t.Fatal(err)
	}
	if g := fc.got; g.PriceID != "price_pro" || g.MachinePriceID != "price_pro_sa" || g.MachineQuantity != 2 {
		t.Fatalf("checkout = %+v", g)
	}
	req.MachineSeats = 0
	if _, err := e.svc.Checkout(ctx, providers, req); err != nil || fc.got.MachineQuantity != 0 || fc.got.MachinePriceID != "" {
		t.Fatalf("no machine seats: %+v %v", fc.got, err)
	}
	// 枠の価格の無いプランでは買えない。
	plain := newEnv(t)
	req.MachineSeats = 1
	if _, err := plain.svc.Checkout(ctx, providers, req); !errors.Is(err, billing.ErrInvalid) {
		t.Fatalf("plan without machine price: err = %v", err)
	}
	req.MachineSeats = -1
	if _, err := e.svc.Checkout(ctx, providers, req); !errors.Is(err, billing.ErrInvalid) {
		t.Fatalf("negative: err = %v", err)
	}
}

// 一時停止と期限での終了の操作にも、そのときの数を載せる（Webhook と営業側に伝わる）。
func TestSuspendCarriesMachineSeats(t *testing.T) {
	e := machineEnv(t)
	if err := e.apply(e.snap(billing.Item{PriceID: "price_pro", Quantity: 5}, billing.Item{PriceID: "price_pro_sa", Quantity: 2})); err != nil {
		t.Fatal(err)
	}
	e.sink.ops = nil
	s := e.snap(billing.Item{PriceID: "price_pro", Quantity: 5}, billing.Item{PriceID: "price_pro_sa", Quantity: 2})
	s.State = billing.SubUnpaid
	if err := e.apply(s); err != nil {
		t.Fatal(err)
	}
	e.wantSeats(5, 2)
	e.want("suspend:pro")
	c := e.snap(billing.Item{PriceID: "price_pro", Quantity: 5}, billing.Item{PriceID: "price_pro_sa", Quantity: 2})
	c.State, c.PeriodEnd = billing.SubCanceling, e.now.Add(time.Hour)
	if err := e.apply(c); err != nil {
		t.Fatal(err)
	}
	e.sink.ops = nil
	e.now = e.now.Add(2 * time.Hour)
	if err := e.svc.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.dispatch()
	e.wantSeats(5, 2)
	e.want("end:pro")
}
