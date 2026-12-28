package billing_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/store/memory"
)

const creditCatalog = `{"prices":[
	{"provider":"fake","price":"p","plan":"pro"},{"provider":"fake","price":"u","plan":"pro","role":"usage","meter":"units"},
	{"provider":"fake","price":"p2","plan":"big"},{"provider":"fake","price":"p3","plan":"bare"}],
	"operations":[{"operation":"op","meter":"units","units":1}],
	"credits":[{"credit":"100","provider":"fake","price":"c","meter":"units","units":100}],
	"plans":[{"plan":"pro","name":"Pro","monthly_credits":[{"meter":"units","units":10}],"credit_coupons":[{"provider":"fake","coupon":"PRO"}]},
		{"plan":"big","name":"Big","monthly_credits":[{"meter":"units","units":50}]}]}`

type creditShop struct {
	billing.Provider
	credit billing.ProviderCreditCheckout
	sub    billing.ProviderCheckout
}

func (f *creditShop) CreateCheckout(_ context.Context, r billing.ProviderCheckout) (string, error) {
	f.sub = r
	return "https://pay", nil
}
func (f *creditShop) CreatePortal(context.Context, string, string) (string, error) { return "", nil }
func (f *creditShop) CreateCreditCheckout(_ context.Context, r billing.ProviderCreditCheckout) (string, error) {
	f.credit = r
	return "https://pay", nil
}

type creditEnv struct {
	t   *testing.T
	now time.Time
	svc *billing.Service
	n   int
}

func newCreditEnv(t *testing.T) *creditEnv {
	cat, err := billing.LoadCatalog(strings.NewReader(creditCatalog))
	if err != nil {
		t.Fatal(err)
	}
	e := &creditEnv{t: t, now: time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC)}
	e.svc = &billing.Service{Store: memory.New(), Catalog: cat, Sink: billing.NopSink{}, Now: func() time.Time { return e.now }}
	return e
}

func (e *creditEnv) subscribe(org string, state billing.SubState, prices ...string) {
	e.t.Helper()
	e.n++
	snap := billing.Snapshot{Provider: "fake", EventID: fmt.Sprint("e", e.n), OccurredAt: e.now, SubscriptionID: "s_" + org, CustomerID: "cus_" + org,
		PriceID: prices[0], Quantity: 1, State: state, Metadata: map[string]string{"org_id": org}}
	for _, p := range prices[1:] {
		snap.Extra = append(snap.Extra, billing.Item{PriceID: p})
	}
	if err := e.svc.Apply(context.Background(), snap); err != nil {
		e.t.Fatal(err)
	}
}

func (e *creditEnv) buy(org, payment string, units int) {
	e.t.Helper()
	changed, err := e.svc.ApplyCredit(context.Background(), billing.CreditSnapshot{Provider: "fake", PaymentID: payment, OccurredAt: e.now,
		Purchase: &billing.CreditPurchase{At: e.now, CustomerID: "cus_" + org, Amount: 1000, Currency: "jpy", Metadata: map[string]string{
			"org_id": org, "payer_org_id": org, "credit_meter": "units", "credit_units": fmt.Sprint(units), "credit_days": "180"}}})
	if err != nil || !changed {
		e.t.Fatal(changed, err)
	}
}

// use は units だけ使い、結果を「クレジット/足りない分/状態」で返す。
func (e *creditEnv) use(org string, units int64) string {
	e.t.Helper()
	e.n++
	r, err := e.svc.RecordUsage(context.Background(), []billing.UsageInput{{EventID: fmt.Sprint("u", e.n), OrgID: org, Operation: "op", Quantity: units}})
	if err != nil {
		e.t.Fatal(err)
	}
	return fmt.Sprintf("%d/%d/%s%s", r[0].CreditUnits, r[0].UncoveredUnits, r[0].Status, r[0].Reason)
}

func (e *creditEnv) balance(org string) string {
	e.t.Helper()
	bs, err := e.svc.Credits(context.Background(), org)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, b := range bs {
		out = append(out, fmt.Sprintf("%s:%d postpaid=%v allowed=%v", b.Meter, b.Remaining(), b.Postpaid, b.Allowed()))
	}
	return strings.Join(out, ",")
}

func (e *creditEnv) want(got, want string) {
	e.t.Helper()
	if got != want {
		e.t.Errorf("got %q, want %q", got, want)
	}
}

func TestCreditCombinations(t *testing.T) {
	t.Run("prepaid only", func(t *testing.T) {
		e := newCreditEnv(t)
		e.want(e.use("o", 1), "0/0/rejectedno_subscription")
		e.buy("o", "pi", 100)
		e.want(e.use("o", 70), "70/0/recorded")
		e.want(e.balance("o"), "units:30 postpaid=false allowed=true")
		e.want(e.use("o", 70), "30/40/recorded")
		e.want(e.balance("o"), "units:0 postpaid=false allowed=false")
	})
	t.Run("prepaid then postpaid", func(t *testing.T) {
		e := newCreditEnv(t)
		e.subscribe("o", billing.SubActive, "p", "u")
		e.buy("o", "pi", 100)
		e.want(e.use("o", 5), "5/0/recorded") // 無料分（10）から
		e.want(e.use("o", 200), "105/0/recorded")
		e.want(e.balance("o"), "units:0 postpaid=true allowed=true")
	})
	t.Run("plan with free units and no usage price", func(t *testing.T) {
		e := newCreditEnv(t)
		e.subscribe("o", billing.SubActive, "p2")
		e.want(e.balance("o"), "units:50 postpaid=false allowed=true")
		e.want(e.use("o", 60), "50/10/recorded")
		// 毎月、始まった日に戻る（1/31 の次は 2/28）。余りは持ち越さない
		e.now = time.Date(2026, 2, 28, 11, 59, 59, 0, time.UTC)
		e.want(e.balance("o"), "units:0 postpaid=false allowed=false")
		e.now = e.now.Add(time.Second)
		e.want(e.balance("o"), "units:50 postpaid=false allowed=true")
		e.now = time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC)
		e.want(e.balance("o"), "units:50 postpaid=false allowed=true")
		// 契約が終われば無料分は使えない
		e.now = e.now.Add(time.Hour)
		e.subscribe("o", billing.SubEnded, "p2")
		e.want(e.balance("o"), "")
	})
	t.Run("plan change tops up the month", func(t *testing.T) {
		e := newCreditEnv(t)
		e.subscribe("o", billing.SubActive, "p")
		e.want(e.use("o", 10), "10/0/recorded")
		e.now = e.now.Add(time.Hour)
		e.subscribe("o", billing.SubActive, "p2")
		e.want(e.balance("o"), "units:40 postpaid=false allowed=true")
		e.now = e.now.Add(time.Hour)
		e.subscribe("o", billing.SubActive, "p") // 戻しても、その月は増えも減りもしない
		e.want(e.balance("o"), "units:40 postpaid=false allowed=true")
	})
	t.Run("expiry", func(t *testing.T) {
		e := newCreditEnv(t)
		e.buy("o", "pi", 100)
		e.now = e.now.Add(180 * 24 * time.Hour)
		e.want(e.balance("o"), "")
		e.want(e.use("o", 1), "0/1/recorded")
	})
	t.Run("suspended plan", func(t *testing.T) {
		e := newCreditEnv(t)
		e.subscribe("o", billing.SubActive, "p", "u")
		e.now = e.now.Add(time.Hour)
		e.subscribe("o", billing.SubUnpaid, "p", "u")
		e.want(e.balance("o"), "")
	})
}

func TestCreditRefunds(t *testing.T) {
	e := newCreditEnv(t)
	ctx := context.Background()
	e.buy("o", "pi", 100)
	refund := func(payment string, refunded, total int64, want bool) {
		t.Helper()
		e.now = e.now.Add(time.Second)
		got, err := e.svc.ApplyCredit(ctx, billing.CreditSnapshot{Provider: "fake", PaymentID: payment, OccurredAt: e.now,
			Refund: &billing.CreditRefund{Refunded: refunded, Total: total}})
		if err != nil || got != want {
			t.Errorf("refund = %v %v", got, err)
		}
	}
	refund("pi_other", 1, 1, false) // クレジットでない支払いの返金
	refund("pi", 333, 1000, true)
	e.want(e.balance("o"), "units:67 postpaid=false allowed=true")
	refund("pi", 1000, 1000, true)
	e.want(e.balance("o"), "units:0 postpaid=false allowed=false")
}

type creditList []billing.CreditSnapshot

func (creditList) Name() string { return "fake" }
func (l creditList) ListCredits(_ context.Context, _ time.Time, fn func(billing.CreditSnapshot, error)) error {
	for _, s := range l {
		fn(s, nil)
	}
	fn(billing.CreditSnapshot{}, errors.New("unreadable"))
	return nil
}

func TestReconcileCredits(t *testing.T) {
	e := newCreditEnv(t)
	meta := map[string]string{"org_id": "o", "credit_meter": "units", "credit_units": "100", "credit_days": "10"}
	paidAt := e.now
	e.now = e.now.Add(48 * time.Hour)
	l := creditList{{PaymentID: "pi", Purchase: &billing.CreditPurchase{At: paidAt, Amount: 10, Metadata: meta}, Refund: &billing.CreditRefund{Refunded: 5, Total: 10}}}
	for _, fixed := range []int{1, 0} {
		rep, err := e.svc.ReconcileCredits(context.Background(), l)
		if err != nil || rep.Checked != 1 || rep.Fixed != fixed || len(rep.Errors) != 1 {
			t.Fatalf("%+v %v", rep, err)
		}
	}
	lot, _, _ := e.svc.Store.CreditLot(context.Background(), "fake:pi")
	if lot.PayerOrgID != "o" || lot.Remaining() != 50 || !lot.StartsAt.Equal(paidAt) || !lot.ExpiresAt.Equal(e.now.Add(240*time.Hour)) {
		t.Fatalf("%+v", lot)
	}
	for k, v := range map[string]string{"org_id": "", "credit_meter": "", "credit_units": "x", "credit_days": "0"} {
		bad := map[string]string{"org_id": "o", "credit_meter": "units", "credit_units": "100", "credit_days": "10"}
		bad[k] = v
		if _, err := e.svc.ApplyCredit(context.Background(), billing.CreditSnapshot{Provider: "fake", PaymentID: "x",
			Purchase: &billing.CreditPurchase{Metadata: bad}}); err == nil {
			t.Errorf("%s=%q: no error", k, v)
		}
	}
}

// 大きな数の返金でも桁あふれしない。
func TestCreditRefundLarge(t *testing.T) {
	e := newCreditEnv(t)
	e.buy("o", "pi", 1_000_000_000_000)
	_, err := e.svc.ApplyCredit(context.Background(), billing.CreditSnapshot{Provider: "fake", PaymentID: "pi", OccurredAt: e.now,
		Refund: &billing.CreditRefund{Refunded: math.MaxInt64 / 4, Total: math.MaxInt64 / 2}})
	lot, _, _ := e.svc.Store.CreditLot(context.Background(), "fake:pi")
	if err != nil || lot.Revoked < 499_999_999_999 || lot.Revoked > 500_000_000_000 {
		t.Fatal(lot, err)
	}
}

func TestCreditCheckout(t *testing.T) {
	e := newCreditEnv(t)
	ctx := context.Background()
	f := &creditShop{}
	ps := map[string]billing.Provider{"fake": f, "plain": struct{ billing.Provider }{}}
	req := billing.CreditCheckoutRequest{Provider: "fake", Credit: "100", Quantity: 3, OrgID: "o", PayerOrgID: "payer", SuccessURL: "s", CancelURL: "c"}
	if _, err := e.svc.CreditCheckout(ctx, ps, req); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(f.credit); got != "{c 3  false  s c map[credit_days:180 credit_meter:units credit_units:300 org_id:o payer_org_id:payer] payer}" {
		t.Fatal(got)
	}
	e.subscribe("o", billing.SubActive, "p") // 割引のあるプラン
	req.PayerOrgID, req.Quantity = "", 0
	if _, err := e.svc.CreditCheckout(ctx, ps, req); err != nil {
		t.Fatal(err)
	}
	if f.credit.Coupon != "PRO" || f.credit.CustomerID != "cus_o" || f.credit.Quantity != 1 || f.credit.ClientReference != "o" {
		t.Fatalf("%+v", f.credit)
	}
	for name, c := range map[string]struct {
		edit func(*billing.CreditCheckoutRequest)
		want error
	}{
		"credit":   {func(r *billing.CreditCheckoutRequest) { r.Credit = "x" }, billing.ErrInvalid},
		"quantity": {func(r *billing.CreditCheckoutRequest) { r.Quantity = 1001 }, billing.ErrInvalid},
		"org":      {func(r *billing.CreditCheckoutRequest) { r.OrgID = "" }, billing.ErrInvalid},
		"provider": {func(r *billing.CreditCheckoutRequest) { r.Provider = "x" }, billing.ErrInvalid},
		"cannot":   {func(r *billing.CreditCheckoutRequest) { r.Provider = "plain" }, billing.ErrUnsupported},
	} {
		r := req
		c.edit(&r)
		if _, err := e.svc.CreditCheckout(ctx, ps, r); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// 契約を始めるときに、前払いだけか、足りない分を後払いにするかを選べる。
func TestCheckoutUsageBilling(t *testing.T) {
	e := newCreditEnv(t)
	f := &creditShop{}
	ps := map[string]billing.Provider{"fake": f}
	for _, c := range []struct {
		plan  string
		usage billing.UsageBilling
		price string
		ok    bool
	}{
		{"pro", "", "u", true}, {"pro", "postpaid", "u", true}, {"pro", "prepaid", "", true}, {"pro", "x", "", false},
		{"bare", "", "", true}, {"bare", "prepaid", "", true}, {"bare", "postpaid", "", false},
	} {
		f.sub = billing.ProviderCheckout{}
		_, err := e.svc.Checkout(context.Background(), ps, billing.CheckoutRequest{Provider: "fake", PlanID: c.plan, OrgID: "o", SuccessURL: "s", CancelURL: "c", Usage: c.usage})
		if (err == nil) != c.ok || err != nil && !errors.Is(err, billing.ErrInvalid) || f.sub.UsagePriceID != c.price {
			t.Errorf("%+v: %v %q", c, err, f.sub.UsagePriceID)
		}
	}
}

func TestCreditCatalogErrors(t *testing.T) {
	for _, bad := range []string{
		`{"credits":[{"credit":"a","provider":"fake","price":"c","meter":"m"}]}`,
		`{"credits":[{"credit":"a","provider":"fake","price":"c","meter":"m","units":1,"valid_days":-1}]}`,
		`{"credits":[{"credit":"a","provider":"fake","price":"c","meter":"m","units":1},{"credit":"a","provider":"fake","price":"d","meter":"m","units":1}]}`,
		`{"plans":[{"plan":"p","name":"P","monthly_credits":[{"meter":"m","units":0}]}]}`,
		`{"plans":[{"plan":"p","name":"P","monthly_credits":[{"meter":"m","units":1},{"meter":"m","units":2}]}]}`,
		`{"plans":[{"plan":"p","name":"P","credit_coupons":[{"provider":"fake"}]}]}`,
	} {
		if _, err := billing.LoadCatalog(strings.NewReader(bad)); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
}
