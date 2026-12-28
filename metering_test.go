package billing_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/store/memory"
)

const meterCatalog = `{"prices":[
	{"provider":"stripe","price":"price_pro","plan":"pro"},
	{"provider":"stripe","price":"price_pro_sa","plan":"pro","role":"machine_seats"},
	{"provider":"stripe","price":"price_pro_use","plan":"pro","role":"usage","meter":"units"},
	{"provider":"stripe","price":"price_basic","plan":"basic"}],
	"operations":[{"operation":"search","meter":"units","units":1},{"operation":"agent","meter":"units","units":50}]}`

// recMeter は決済サービスのメーターの代わり。同じ ID は 1 回だけ数える。
type recMeter struct {
	units map[string]int64 // customer -> 合計
	seen  map[string]bool
	calls int
	err   error // 返す失敗
	lost  bool  // 届いているのに失敗を返す
}

func (m *recMeter) Name() string { return "stripe" }
func (m *recMeter) ReportMeter(_ context.Context, customer string, r billing.MeterReport) error {
	m.calls++
	if m.err != nil && !m.lost {
		return m.err
	}
	if !m.seen[r.ID] {
		m.seen[r.ID] = true
		m.units[customer] += r.Units
	}
	return m.err
}

type meterEnv struct {
	*env
	m *recMeter
}

func newMeterEnv(t *testing.T) *meterEnv {
	t.Helper()
	cat, err := billing.LoadCatalog(strings.NewReader(meterCatalog))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, store: memory.New(), sink: &recSink{}, now: time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)}
	e.store.Now = func() time.Time { return e.now }
	e.svc = &billing.Service{Store: e.store, Catalog: cat, Sink: e.sink, Now: func() time.Time { return e.now }}
	return &meterEnv{env: e, m: &recMeter{units: map[string]int64{}, seen: map[string]bool{}}}
}

func (e *meterEnv) subscribe(id, org, customer string, state billing.SubState) {
	e.t.Helper()
	s := e.snap(billing.Item{PriceID: "price_pro_use"}, billing.Item{PriceID: "price_pro", Quantity: 1})
	s.SubscriptionID, s.CustomerID, s.State, s.Metadata = id, customer, state, map[string]string{"org_id": org, "payer_org_id": "org_pay"}
	if err := e.apply(s); err != nil {
		e.t.Fatal(err)
	}
}

func (e *meterEnv) use(id, org, op string, qty int64, at time.Time) string {
	e.t.Helper()
	res, err := e.svc.RecordUsage(context.Background(), []billing.UsageInput{{EventID: id, OrgID: org, Operation: op, Quantity: qty, OccurredAt: at}})
	if err != nil {
		e.t.Fatal(err)
	}
	return strings.TrimSpace(fmt.Sprintf("%s %s", res[0].Status, res[0].Reason))
}

func (e *meterEnv) report(wantUnits int64) {
	e.t.Helper()
	if _, err := e.svc.ReportMeters(context.Background(), map[string]billing.MeterReporter{"stripe": e.m}); err != nil {
		e.t.Fatal(err)
	}
	if got := e.m.units["cus_1"]; got != wantUnits {
		e.t.Fatalf("units = %d, want %d", got, wantUnits)
	}
}

func TestMetering(t *testing.T) {
	e := newMeterEnv(t)
	if got := e.use("1", "org_1", "agent", 1, e.now); got != "rejected no_subscription" {
		t.Fatal(got)
	}
	e.subscribe("sub_1", "org_1", "cus_1", billing.SubActive)
	at := e.now
	for _, c := range []struct {
		id, op string
		qty    int64
		at     time.Time
		want   string
	}{
		{"1", "agent", 2, at, "recorded"}, // 断られた ID は後で送り直せる
		{"1", "agent", 2, at, "duplicate"},
		{"2", "search", 0, time.Time{}, "recorded"},
		{"3", "nope", 1, at, "rejected unknown_operation"},
		{"4", "agent", 1, at.Add(-35 * 24 * time.Hour), "rejected too_old"},
		{"5", "agent", 1, at.Add(time.Hour), "rejected in_future"},
	} {
		if got := e.use(c.id, "org_1", c.op, c.qty, c.at); got != c.want {
			t.Errorf("%+v: %s", c, got)
		}
	}
	e.report(0) // 今の分はまだまとめない
	e.now = e.now.Add(time.Minute)
	e.report(101)
	e.report(101)
	if e.m.calls != 1 {
		t.Fatalf("calls = %d", e.m.calls)
	}

	// 終わる前に使った分は、終わった後に届いても数える。終わった後に使った分は数えない
	before := e.now
	e.subscribe("sub_1", "org_1", "cus_1", billing.SubEnded)
	if got := e.use("6", "org_1", "search", 1, before); got != "recorded" {
		t.Fatal(got)
	}
	e.now = e.now.Add(time.Hour)
	if got := e.use("7", "org_1", "search", 1, e.now); got != "rejected no_subscription" {
		t.Fatal(got)
	}
	e.report(102)
}

func TestRecordUsageInvalid(t *testing.T) {
	e := newMeterEnv(t)
	ok := billing.UsageInput{EventID: "1", OrgID: "org_1", Operation: "search"}
	for name, in := range map[string][]billing.UsageInput{
		"empty":        {},
		"too many":     make([]billing.UsageInput, billing.MaxUsageBatch+1),
		"no id":        {ok, {OrgID: "org_1", Operation: "search"}},
		"long id":      {{EventID: strings.Repeat("x", 201), OrgID: "org_1", Operation: "search"}},
		"nul":          {{EventID: "a\x00", OrgID: "org_1", Operation: "search"}},
		"negative":     {{EventID: "1", OrgID: "org_1", Operation: "search", Quantity: -1}},
		"big quantity": {{EventID: "1", OrgID: "org_1", Operation: "search", Quantity: billing.MaxUsageQuantity + 1}},
	} {
		if _, err := e.svc.RecordUsage(context.Background(), in); !errors.Is(err, billing.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestMeteringRetries(t *testing.T) {
	setup := func(t *testing.T) *meterEnv {
		e := newMeterEnv(t)
		e.subscribe("sub_1", "org_1", "cus_1", billing.SubActive)
		e.use("1", "org_1", "agent", 1, e.now)
		e.now = e.now.Add(time.Minute)
		return e
	}
	dead := func(e *meterEnv) int64 {
		tot, err := e.store.MeterTotals(context.Background(), billing.MeterTotalFilter{OrgID: "org_1", To: e.now})
		if err != nil || len(tot) != 1 {
			e.t.Fatal(tot, err)
		}
		return tot[0].DeadUnits
	}
	t.Run("届いたのに失敗に見えた報告は二重に数えない", func(t *testing.T) {
		e := setup(t)
		e.m.err, e.m.lost = errors.New("timeout"), true
		e.report(50)
		e.m.err = nil
		e.now = e.now.Add(time.Hour)
		e.report(50)
		if e.m.calls != 2 || dead(e) != 0 {
			t.Fatal(e.m.calls, dead(e))
		}
	})
	t.Run("届いたかもしれないまま長く経ったら送らない", func(t *testing.T) {
		e := setup(t)
		e.m.err, e.m.lost = errors.New("timeout"), true
		e.report(50)
		// 間にはっきり断られても、最初の送信が届いたかもしれないことは変わらない
		e.m.err, e.m.lost = billing.ErrNotDelivered, false
		e.now = e.now.Add(time.Hour)
		e.report(50)
		e.m.err, e.m.seen = nil, map[string]bool{} // 決済サービスが識別子を忘れた
		e.now = e.now.Add(billing.MeterResendWindow)
		e.report(50)
		if dead(e) != 50 {
			t.Fatal("report is not dead")
		}
	})
	t.Run("届いていないと分かっていれば長く経っても送る", func(t *testing.T) {
		e := setup(t)
		e.m.err = billing.ErrNotDelivered
		e.report(0)
		e.m.err = nil
		e.now = e.now.Add(3 * 24 * time.Hour)
		e.report(50)
	})
	t.Run("直らない失敗は送り直さない", func(t *testing.T) {
		e := setup(t)
		e.m.err = billing.Permanent(errors.New("bad"))
		e.report(0)
		e.m.err = nil
		e.now = e.now.Add(time.Hour)
		e.report(0)
		if dead(e) != 50 {
			t.Fatal("report is not dead")
		}
	})
}

// 1 人の顧客に同じメーターの契約が 2 つあると、使った分が両方に請求されるので、1 つになるまで送らない。
func TestMeteringSharedCustomer(t *testing.T) {
	e := newMeterEnv(t)
	e.subscribe("sub_1", "org_1", "cus_1", billing.SubActive)
	e.subscribe("sub_2", "org_2", "cus_1", billing.SubActive)
	e.use("1", "org_1", "agent", 1, e.now)
	e.now = e.now.Add(time.Minute)
	e.report(0)
	e.subscribe("sub_2", "org_2", "cus_1", billing.SubEnded)
	e.now = e.now.Add(time.Hour)
	e.report(50)
}

func TestMeteringItems(t *testing.T) {
	e := newMeterEnv(t)
	all := e.snap(billing.Item{PriceID: "price_pro_use"}, billing.Item{PriceID: "price_pro", Quantity: 3}, billing.Item{PriceID: "price_pro_sa", Quantity: 2})
	if err := e.apply(all); err != nil {
		t.Fatal(err)
	}
	e.wantSeats(3, 2)
	if sub, _, _ := e.store.Subscription(context.Background(), "stripe:sub_1"); sub.Meter != "units" {
		t.Fatalf("%+v", sub)
	}
	for _, items := range [][]billing.Item{
		{{PriceID: "price_pro_use"}},
		{{PriceID: "price_basic", Quantity: 1}, {PriceID: "price_pro_use"}},
		{{PriceID: "price_pro", Quantity: 1}, {PriceID: "price_pro_use"}, {PriceID: "price_pro_use"}},
	} {
		if err := e.apply(e.snap(items...)); !errors.Is(err, billing.ErrItems) {
			t.Errorf("%v: %v", items, err)
		}
	}
	// 従量の品目だけが変わったのを Webhook で取りこぼしても、突き合わせで直る
	s := e.snap(billing.Item{PriceID: "price_pro", Quantity: 3}, billing.Item{PriceID: "price_pro_sa", Quantity: 2})
	if rep, err := e.svc.ReconcileProvider(context.Background(), lister{s}); err != nil || rep.Fixed != 1 {
		t.Fatal(rep, err)
	}
	if sub, _, _ := e.store.Subscription(context.Background(), "stripe:sub_1"); sub.Meter != "" {
		t.Fatalf("%+v", sub)
	}
}

type lister []billing.Snapshot

func (l lister) Name() string { return "stripe" }
func (l lister) ListSubscriptions(_ context.Context, fn func(billing.Snapshot, error)) error {
	for _, s := range l {
		fn(s, nil)
	}
	return nil
}

type payProvider struct {
	billing.Provider
	got billing.ProviderCheckout
}

func (p *payProvider) CreateCheckout(_ context.Context, r billing.ProviderCheckout) (string, error) {
	p.got = r
	return "https://pay", nil
}
func (p *payProvider) CreatePortal(context.Context, string, string) (string, error) { return "", nil }

func TestMeteringCheckout(t *testing.T) {
	e := newMeterEnv(t)
	p := &payProvider{}
	buy := func(plan string) error {
		_, err := e.svc.Checkout(context.Background(), map[string]billing.Provider{"stripe": p}, billing.CheckoutRequest{Provider: "stripe",
			PlanID: plan, OrgID: "org_9", PayerOrgID: "org_pay", SuccessURL: "https://ok", CancelURL: "https://ng"})
		return err
	}
	if err := buy("pro"); err != nil || p.got.UsagePriceID != "price_pro_use" {
		t.Fatalf("%+v %v", p.got, err)
	}
	if err := buy("basic"); err != nil || p.got.UsagePriceID != "" {
		t.Fatalf("%+v %v", p.got, err)
	}
	e.subscribe("sub_1", "org_1", "cus_1", billing.SubActive)
	if err := buy("pro"); !errors.Is(err, billing.ErrInvalid) {
		t.Fatalf("second metered subscription for the same customer: %v", err)
	}
	if err := buy("basic"); err != nil {
		t.Fatal(err)
	}
}

func TestMeterCatalogErrors(t *testing.T) {
	const use = `{"provider":"stripe","price":"u","plan":"pro","role":"usage","meter":"units"}`
	for name, c := range map[string]string{
		"usage without meter": `{"prices":[{"provider":"stripe","price":"u","plan":"pro","role":"usage"}]}`,
		"meter on base":       `{"prices":[{"provider":"stripe","price":"p","plan":"pro","meter":"units"}]}`,
		"unknown meter":       `{"prices":[` + use + `],"operations":[{"operation":"a","meter":"x","units":1}]}`,
		"zero units":          `{"prices":[` + use + `],"operations":[{"operation":"a","meter":"units"}]}`,
		"duplicate":           `{"prices":[` + use + `],"operations":[{"operation":"a","meter":"units","units":1},{"operation":"a","meter":"units","units":2}]}`,
	} {
		if _, err := billing.LoadCatalog(strings.NewReader(c)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
