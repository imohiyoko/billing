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

var day = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

func invoiceService(t *testing.T, issuer *billing.Issuer) *billing.Service {
	t.Helper()
	cat, err := billing.LoadCatalog(strings.NewReader(`{"prices":[{"provider":"payjp","price":"p","plan":"pro"},
		{"provider":"stripe","price":"p","plan":"pro"}],"plans":[{"plan":"pro","name":"Pro <月額>"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	svc := &billing.Service{Store: memory.New(), Catalog: cat, Sink: billing.NopSink{}, Issuer: issuer, Now: func() time.Time { return day.AddDate(0, 0, 20) }}
	for _, p := range []string{"payjp", "stripe"} {
		if err := svc.Apply(context.Background(), billing.Snapshot{Provider: p, EventID: "e", OccurredAt: day, SubscriptionID: "sub_1",
			CustomerID: "cus_1", PriceID: "p", State: billing.SubActive,
			Metadata: map[string]string{"org_id": "org_1", "payer_org_id": "org_pay"}}); err != nil {
			t.Fatal(err)
		}
	}
	return svc
}

func qualified() *billing.Issuer {
	return &billing.Issuer{Name: "売り手株式会社", RegistrationNumber: "T1234567890123", TaxRateBps: 1000, Rounding: billing.RoundFloor, Since: day}
}

func charge(refunded int64, at, refundedAt time.Time) billing.InvoiceSnapshot {
	return billing.InvoiceSnapshot{Provider: "payjp", ProviderID: "ch_1", OccurredAt: at, Kind: billing.InvoiceBill, SubscriptionID: "sub_1",
		Status: billing.InvoicePaid, Currency: "jpy", Total: 60000, IssuedAt: day, PaidAt: day, Unissued: true, Refunded: refunded, RefundedAt: refundedAt}
}

func apply(t *testing.T, svc *billing.Service, snap billing.InvoiceSnapshot, want bool) {
	t.Helper()
	if got, err := svc.ApplyInvoice(context.Background(), snap); err != nil || got != want {
		t.Fatalf("changed = %v, want %v (%v)", got, want, err)
	}
}

func mustInvoice(t *testing.T, svc *billing.Service, id string) billing.Invoice {
	t.Helper()
	inv, ok, err := svc.Store.Invoice(context.Background(), id)
	if err != nil || !ok {
		t.Fatalf("%s: %v %v", id, ok, err)
	}
	return inv
}

// 国税庁の Q&A 問 57 の例（税込み 60,000 円、10%）で税額が 5,454 円になる。
func TestIssueInvoiceAndRefunds(t *testing.T) {
	ctx := context.Background()
	svc := invoiceService(t, qualified())
	apply(t, svc, charge(0, day, time.Time{}), true)
	apply(t, svc, charge(0, day.Add(time.Minute), time.Time{}), false)
	inv := mustInvoice(t, svc, "payjp:ch_1")
	if inv.Tax != 5454 || inv.Taxes[0].Taxable != 54546 || inv.Number != "INV-000001" || inv.PayerOrgID != "org_pay" || inv.OrgID != "org_1" {
		t.Fatalf("invoice = %+v", inv)
	}

	// 発行した後で設定を変えても、書類と、その返金は元の税率のまま
	svc.Issuer = &billing.Issuer{Name: "新社名", TaxRateBps: 1200, Rounding: billing.RoundCeil}
	r1, r2 := day.AddDate(0, 0, 5), day.AddDate(0, 0, 9)
	apply(t, svc, charge(1000, r1, r1), true)
	apply(t, svc, charge(1000, r1, r1), false) // 再送
	apply(t, svc, charge(60000, r2, r2), true)
	apply(t, svc, charge(1000, r1, r1), false)           // 遅れて届いた古いイベント
	apply(t, svc, charge(60000, r2, time.Time{}), false) // 日付の分からない返金では書類を作らない
	if got := mustInvoice(t, svc, "payjp:ch_1"); got.Total != 60000 || got.IssuerName != "売り手株式会社" || got.Refunded != 60000 {
		t.Fatalf("invoice after refunds = %+v", got)
	}
	c1, c2 := mustInvoice(t, svc, "payjp:ch_1:refund:1000"), mustInvoice(t, svc, "payjp:ch_1:refund:60000")
	if c1.Total != 1000 || c1.Tax != 90 || !c1.IssuedAt.Equal(r1) || c1.Number != "CN-000001" || c1.OriginalID != inv.ID ||
		c2.Total != 59000 || c2.Tax != 5363 || !c2.IssuedAt.Equal(r2) || c2.Kind != billing.InvoiceCredit || c2.PaidAt != nil {
		t.Fatalf("credits = %+v\n%+v", c1, c2)
	}

	doc := func(id string) string {
		t.Helper()
		d, err := svc.InvoiceDocument(ctx, nil, id, "買い手 <株>", "")
		if err != nil {
			t.Fatal(err)
		}
		return d.HTML
	}
	contains := func(html string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(html, w) {
				t.Errorf("document has no %q:\n%s", w, html)
			}
		}
	}
	contains(doc(inv.ID), "適格請求書", "売り手株式会社", "T1234567890123", "買い手 &lt;株&gt;", "Pro &lt;月額&gt;", "2026年12月1日", "10%", "60,000円", "5,454円")
	contains(doc(c1.ID), "適格返還請求書", "T1234567890123", "2026年12月6日", "2026年12月1日", "INV-000001", "1,000円", "90円")
	if _, err := svc.InvoiceDocument(ctx, nil, inv.ID, " ", ""); !errors.Is(err, billing.ErrInvalid) {
		t.Fatalf("no recipient: %v", err)
	}
	if _, err := svc.InvoiceDocument(ctx, nil, "payjp:none", "x", ""); !errors.Is(err, billing.ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
}

func TestIssueWithoutTax(t *testing.T) {
	svc := invoiceService(t, &billing.Issuer{Name: "個人商店", Rounding: billing.RoundFloor, Since: day})
	apply(t, svc, charge(500, day, day), true)
	if inv := mustInvoice(t, svc, "payjp:ch_1"); inv.Tax != 0 || len(inv.Taxes) != 0 {
		t.Fatalf("invoice = %+v", inv)
	}
	for _, id := range []string{"payjp:ch_1", "payjp:ch_1:refund:500"} {
		d, err := svc.InvoiceDocument(context.Background(), nil, id, "買い手", "")
		if err != nil || strings.Contains(d.HTML, "適格") || strings.Contains(d.HTML, "税") {
			t.Fatalf("%s: %v\n%s", id, err, d.HTML)
		}
	}
	other := charge(0, day, time.Time{})
	other.ProviderID, other.Currency = "ch_2", "usd"
	if _, err := svc.ApplyInvoice(context.Background(), other); !errors.Is(err, billing.ErrUnsupported) {
		t.Fatalf("usd: %v", err)
	}
}

func TestProviderInvoices(t *testing.T) {
	ctx := context.Background()
	svc := invoiceService(t, nil)
	apply(t, svc, charge(0, day, time.Time{}), false) // 発行者が無ければ記録しない
	snap := func(status billing.InvoiceStatus, at time.Time) billing.InvoiceSnapshot {
		return billing.InvoiceSnapshot{Provider: "stripe", ProviderID: "in_1", OccurredAt: at, Kind: billing.InvoiceBill, SubscriptionID: "sub_1",
			Number: "A-1", Status: status, Currency: "jpy", Total: 1100, IssuedAt: day,
			Taxes: []billing.TaxLine{{RateID: "txr_1", Taxable: 1000, Amount: 100}}}
	}
	apply(t, svc, snap(billing.InvoicePaid, day), true)
	apply(t, svc, snap(billing.InvoiceOpen, day), false) // 同じ秒の「確定」が後から届いても戻さない
	apply(t, svc, snap(billing.InvoiceOpen, day.Add(time.Hour)), false)
	apply(t, svc, snap(billing.InvoicePaid, day.Add(time.Hour)), false)
	if inv := mustInvoice(t, svc, "stripe:in_1"); inv.Status != billing.InvoicePaid || inv.Tax != 100 || inv.Number != "A-1" || inv.SelfIssued {
		t.Fatalf("invoice = %+v", inv)
	}
	credit := billing.InvoiceSnapshot{Provider: "stripe", ProviderID: "cn_1", OccurredAt: day, Kind: billing.InvoiceCredit, OriginalID: "in_1",
		Number: "A-1-CN-01", Status: billing.InvoiceIssued, Currency: "jpy", Total: 1100, IssuedAt: day}
	apply(t, svc, credit, true)
	if c := mustInvoice(t, svc, "stripe:cn_1"); c.PayerOrgID != "org_pay" || c.OriginalID != "stripe:in_1" {
		t.Fatalf("credit = %+v", c)
	}
	credit.Status = billing.InvoiceVoid
	apply(t, svc, credit, true)

	// 契約のイベントより先に届いたら、メタデータで相手を決める。メタデータも無ければ再送させる
	early := snap(billing.InvoicePaid, day)
	early.ProviderID, early.SubscriptionID = "in_2", "sub_new"
	if _, err := svc.ApplyInvoice(ctx, early); !errors.Is(err, billing.ErrUnknownOwner) {
		t.Fatalf("unknown subscription: %v", err)
	}
	early.Metadata = map[string]string{"org_id": "org_9"}
	apply(t, svc, early, true)
	if inv := mustInvoice(t, svc, "stripe:in_2"); inv.PayerOrgID != "org_9" {
		t.Fatalf("early = %+v", inv)
	}
	// 契約と関係ない請求書は、billing の顧客のものだけを記録する
	manual := snap(billing.InvoicePaid, day)
	manual.ProviderID, manual.SubscriptionID, manual.CustomerID = "in_3", "", "cus_other"
	apply(t, svc, manual, false)
	manual.CustomerID = "cus_1"
	apply(t, svc, manual, true)
	if inv := mustInvoice(t, svc, "stripe:in_3"); inv.PayerOrgID != "org_pay" {
		t.Fatalf("manual = %+v", inv)
	}
	if _, err := svc.InvoiceDocument(ctx, nil, "stripe:in_1", "", ""); !errors.Is(err, billing.ErrUnsupported) {
		t.Fatalf("no linker: %v", err)
	}
}

type fakeInvoiceLister struct {
	snaps   []billing.InvoiceSnapshot
	history []billing.InvoiceSnapshot
	calls   int
}

func (*fakeInvoiceLister) Name() string { return "payjp" }
func (f *fakeInvoiceLister) ListInvoices(_ context.Context, _ time.Time, fn func(billing.InvoiceSnapshot, error)) error {
	for _, s := range f.snaps {
		fn(s, nil)
	}
	return nil
}
func (f *fakeInvoiceLister) RefundHistory(context.Context, string) ([]billing.InvoiceSnapshot, error) {
	f.calls++
	return f.history, nil
}

// 取りこぼした返金は、返金の日付で書類にする。日付が分からない分は作らずに知らせる。
func TestReconcileInvoices(t *testing.T) {
	svc := invoiceService(t, qualified())
	r1 := day.AddDate(0, 0, 3)
	l := &fakeInvoiceLister{snaps: []billing.InvoiceSnapshot{charge(700, time.Time{}, time.Time{})}, history: []billing.InvoiceSnapshot{charge(300, r1, r1)}}
	run := func() billing.ReconcileReport {
		t.Helper()
		rep, err := svc.ReconcileInvoices(context.Background(), l)
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	if rep := run(); len(rep.Errors) != 1 || rep.Checked != 1 {
		t.Fatalf("undated refund: %+v", rep)
	}
	r2 := day.AddDate(0, 0, 4)
	l.history = append(l.history, charge(700, r2, r2))
	if rep := run(); len(rep.Errors) != 0 || rep.Fixed != 1 {
		t.Fatalf("caught up: %+v", rep)
	}
	if c := mustInvoice(t, svc, "payjp:ch_1:refund:300"); !c.IssuedAt.Equal(r1) || c.Total != 300 {
		t.Fatalf("first = %+v", c)
	}
	if c := mustInvoice(t, svc, "payjp:ch_1:refund:700"); !c.IssuedAt.Equal(r2) || c.Total != 400 {
		t.Fatalf("second = %+v", c)
	}
	calls := l.calls
	if rep := run(); rep.Fixed != 0 || len(rep.Errors) != 0 || l.calls != calls {
		t.Fatalf("settled: %+v calls=%d", rep, l.calls-calls)
	}
}

func TestIssuerSettings(t *testing.T) {
	for s, want := range map[string]int{"10": 1000, "7.8": 780, "8.25": 825, "0": 0} {
		if got, err := billing.ParsePercent(s); err != nil || got != want || billing.FormatPercent(got) != s {
			t.Errorf("%q = %d %v", s, got, err)
		}
	}
	for _, s := range []string{"", "-1", "100", "10%", "1.234", ".5", "+5", "1.-1"} {
		if _, err := billing.ParsePercent(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
	for r, want := range map[billing.Rounding]int64{billing.RoundFloor: 90, billing.RoundCeil: 91, billing.RoundHalfUp: 91} {
		i := qualified()
		i.Rounding = r
		svc := invoiceService(t, i)
		snap := charge(0, day, time.Time{})
		snap.Total = 1000 // 税は 90.909…
		apply(t, svc, snap, true)
		if got := mustInvoice(t, svc, "payjp:ch_1").Tax; got != want {
			t.Errorf("%s = %d, want %d", r, got, want)
		}
	}
	for name, change := range map[string]func(*billing.Issuer){
		"no name":    func(i *billing.Issuer) { i.Name = " " },
		"bad number": func(i *billing.Issuer) { i.RegistrationNumber = "1234567890123" },
		"no rate":    func(i *billing.Issuer) { i.TaxRateBps = 0 },
		"no since":   func(i *billing.Issuer) { i.Since = time.Time{} },
		"rounding":   func(i *billing.Issuer) { i.Rounding = "bankers" },
	} {
		i := qualified()
		change(i)
		if i.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// 請求書には、今のプランではなく支払いのときのプランを書く。プランの変更が支払いより後に届いても合う。
func TestDescriptionIsThePlanAtPayment(t *testing.T) {
	ctx := context.Background()
	svc := invoiceService(t, qualified())
	svc.Catalog, _ = billing.LoadCatalog(strings.NewReader(`{"prices":[{"provider":"payjp","price":"p","plan":"pro"},
		{"provider":"payjp","price":"q","plan":"max"}],"plans":[{"plan":"pro","name":"Pro"},{"plan":"max","name":"Max"}]}`))
	change := day.AddDate(0, 0, 10)
	at := func(id string, paid time.Time) billing.InvoiceSnapshot {
		c := charge(0, paid, time.Time{})
		c.ProviderID, c.IssuedAt = id, paid
		return c
	}
	if err := svc.Apply(ctx, billing.Snapshot{Provider: "payjp", EventID: "e1", OccurredAt: day.AddDate(0, 0, 1), SubscriptionID: "sub_1", PriceID: "p",
		State: billing.SubActive}); err != nil {
		t.Fatal(err)
	}
	apply(t, svc, at("ch_old", day.AddDate(0, 0, 1)), true)
	apply(t, svc, at("ch_new", change.Add(-time.Second)), true)  // プランの変更のイベントより先に処理された支払い
	apply(t, svc, at("ch_before", day.Add(-time.Second)), false) // Since より前
	if err := svc.Apply(ctx, billing.Snapshot{Provider: "payjp", EventID: "e2", OccurredAt: change, SubscriptionID: "sub_1", PriceID: "q",
		State: billing.SubActive}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"payjp:ch_old": "<td>Pro</td>", "payjp:ch_new": "<td>Max</td>"} {
		if d, err := svc.InvoiceDocument(ctx, nil, id, "x", ""); err != nil || !strings.Contains(d.HTML, want) {
			t.Errorf("%s: no %s (%v)", id, want, err)
		}
	}

	// 終わった契約しか見ていないと、プランが分からない。内容を渡せば書類にでき、次からもその内容になる。訂正もできる
	if err := svc.Apply(ctx, billing.Snapshot{Provider: "payjp", EventID: "e3", OccurredAt: change, SubscriptionID: "sub_gone", PriceID: "q",
		State: billing.SubEnded, Metadata: map[string]string{"org_id": "org_1"}}); err != nil {
		t.Fatal(err)
	}
	gone := at("ch_gone", day)
	gone.SubscriptionID = "sub_gone"
	apply(t, svc, gone, true)
	if _, err := svc.InvoiceDocument(ctx, nil, "payjp:ch_gone", "x", ""); !errors.Is(err, billing.ErrNoDescription) {
		t.Fatalf("unknown plan: %v", err)
	}
	for _, c := range [][2]string{{"利用料", "利用料"}, {"", "利用料"}, {"利用料（訂正）", "利用料（訂正）"}, {"", "利用料（訂正）"}} {
		if d, err := svc.InvoiceDocument(ctx, nil, "payjp:ch_gone", "x", c[0]); err != nil || !strings.Contains(d.HTML, "<td>"+c[1]+"</td>") {
			t.Fatalf("description %q: %v", c[0], err)
		}
	}
}

// 変更のイベントを取りこぼしたかもしれない間と、変更の直前の支払いでは、プランを決めつけない。
func TestPlanAt(t *testing.T) {
	sub := func(after, since time.Duration) billing.Subscription {
		return billing.Subscription{LastEventAt: day.Add(10 * time.Hour), Plans: []billing.PlanPeriod{{PlanID: "pro", Since: day}, {PlanID: "max", Since: day.Add(since), After: day.Add(after)}}}
	}
	const h, s = time.Hour, time.Second
	for _, c := range []struct {
		after, since, at time.Duration
		want             string
	}{
		{h, 9 * h, -h, ""},         // 記録より前
		{h, 9 * h, -s, "pro"},      // 契約の始まりより少し先に記録された支払い
		{h, 9 * h, h, "pro"},       // 確かめた時刻まで
		{h, 9 * h, h + s, "pro"},   // 更新のイベントより少し後に記録された支払い
		{h, 9 * h, 5 * h, ""},      // 取りこぼしたかもしれない間
		{h, 9 * h, 9*h - s, "max"}, // 変更のための支払い
		{h, 9 * h, 9 * h, "max"},
		{h, 9 * h, 10*h + s, "max"},
		{h, 9 * h, 11 * h, ""},   // 最後に確かめた時刻より後
		{h, h + 30*s, h, "pro"},  // 支払いの直後に変更した
		{h, h + 30*s, h + s, ""}, // どちらの支払いか言い切れない
	} {
		if got, ok := sub(c.after, c.since).PlanAt(day.Add(c.at)); got != c.want || ok != (c.want != "") {
			t.Errorf("%+v = %q %v", c, got, ok)
		}
	}
}

// 発行をやめた後も、発行済みの請求書の返金には書類を出す。
func TestRefundAfterIssuingStops(t *testing.T) {
	svc := invoiceService(t, qualified())
	apply(t, svc, charge(0, day, time.Time{}), true)
	svc.Issuer = nil
	r := day.AddDate(0, 0, 1)
	other := charge(0, day, time.Time{})
	other.ProviderID = "ch_2"
	l := &fakeInvoiceLister{snaps: []billing.InvoiceSnapshot{charge(1100, time.Time{}, time.Time{}), other}, history: []billing.InvoiceSnapshot{charge(1100, r, r)}}
	if rep, err := svc.ReconcileInvoices(context.Background(), l); err != nil || rep.Fixed != 1 || len(rep.Errors) != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	if c := mustInvoice(t, svc, "payjp:ch_1:refund:1100"); c.Tax != 100 || c.RegistrationNumber != "T1234567890123" {
		t.Fatalf("credit = %+v", c)
	}
}

type ownerReader struct {
	sub  string
	meta map[string]string
	err  error
}

func (o ownerReader) InvoiceOwner(context.Context, billing.InvoiceSnapshot) (string, map[string]string, error) {
	return o.sub, o.meta, o.err
}

// billing と関係ない契約の請求書・支払い・返金は記録せず、決済サービスに再送もさせない。
func TestForeignInvoices(t *testing.T) {
	ctx := context.Background()
	svc := invoiceService(t, qualified())
	inv := billing.InvoiceSnapshot{Provider: "stripe", ProviderID: "in_x", OccurredAt: day, Kind: billing.InvoiceBill, SubscriptionID: "sub_x",
		CustomerID: "cus_1", Metadata: map[string]string{}, Status: billing.InvoicePaid, Currency: "jpy", Total: 1, IssuedAt: day}
	apply(t, svc, inv, false)
	credit := billing.InvoiceSnapshot{Provider: "stripe", ProviderID: "cn_1", OccurredAt: day, Kind: billing.InvoiceCredit, OriginalID: "in_x",
		CustomerID: "cus_1", Status: billing.InvoiceIssued, Currency: "jpy", Total: 1, IssuedAt: day}
	ch := charge(0, day, time.Time{})
	ch.SubscriptionID = "sub_x"
	none, down := map[string]string{}, errors.New("down")
	for _, c := range []struct {
		name    string
		snap    billing.InvoiceSnapshot
		reader  any
		changed bool
		err     error
	}{
		{"charge, cannot ask", ch, nil, false, billing.ErrUnknownOwner},
		{"charge, provider down", ch, ownerReader{err: down}, false, down},
		{"charge, deleted subscription", ch, ownerReader{err: billing.ErrNotFound}, false, nil},
		{"charge, foreign", ch, ownerReader{sub: "sub_x", meta: none}, false, nil},
		{"charge, ours but not seen yet", ch, ownerReader{sub: "sub_x", meta: map[string]string{"org_id": "org_7"}}, true, nil},
		{"credit, cannot ask", credit, nil, false, billing.ErrUnknownOwner},
		{"credit, foreign subscription of a known customer", credit, ownerReader{sub: "sub_x", meta: none}, false, nil},
		{"credit, original too old to be recorded", credit, ownerReader{sub: "sub_1", meta: none}, true, nil},
	} {
		if got, err := svc.ApplyInvoiceFrom(ctx, c.reader, c.snap); got != c.changed || !errors.Is(err, c.err) {
			t.Errorf("%s: %v %v", c.name, got, err)
		}
	}
	apply(t, svc, credit, false) // 再送
	if c := mustInvoice(t, svc, "stripe:cn_1"); c.PayerOrgID != "org_pay" || c.OrgID != "org_1" || c.SubscriptionID != "stripe:sub_1" {
		t.Fatalf("credit = %+v", c)
	}
	r := day.AddDate(0, 0, 1) // 発行した後で契約が読めなくなっても、返金の書類は出す
	ch.Refunded, ch.RefundedAt = 1100, r
	if ok, err := svc.ApplyInvoiceFrom(ctx, ownerReader{err: down}, ch); !ok || err != nil {
		t.Fatalf("refund: %v %v", ok, err)
	}
	if c := mustInvoice(t, svc, "payjp:ch_1:refund:1100"); c.PayerOrgID != "org_7" {
		t.Fatalf("refund = %+v", c)
	}
	credit.ProviderID, credit.OriginalID = "cn_2", "in_manual" // 契約と関係ない請求書の返金は、顧客で決める
	if ok, err := svc.ApplyInvoiceFrom(ctx, ownerReader{meta: none}, credit); !ok || err != nil {
		t.Fatalf("manual: %v %v", ok, err)
	}
}

type foreignLister struct {
	fakeInvoiceLister
	asked int
}

func (f *foreignLister) InvoiceOwner(_ context.Context, s billing.InvoiceSnapshot) (string, map[string]string, error) {
	f.asked++
	return s.SubscriptionID, map[string]string{}, nil
}

// 1 回の突き合わせでは、同じ契約を 1 度だけ聞く。
func TestReconcileAsksOncePerSubscription(t *testing.T) {
	svc := invoiceService(t, qualified())
	l := &foreignLister{}
	for _, c := range [][2]string{{"ch_1", "sub_x"}, {"ch_2", "sub_x"}, {"ch_3", "sub_y"}} {
		s := charge(0, day, time.Time{})
		s.ProviderID, s.SubscriptionID = c[0], c[1]
		l.snaps = append(l.snaps, s)
	}
	if rep, err := svc.ReconcileInvoices(context.Background(), l); err != nil || rep.Checked != 3 || rep.Fixed != 0 || len(rep.Errors) != 0 || l.asked != 2 {
		t.Fatalf("%+v asked=%d %v", rep, l.asked, err)
	}
}
