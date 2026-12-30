package stripe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/httpapi"
	"github.com/imohiyoko/billing/store/memory"
	"github.com/imohiyoko/imohiyoko-go/webhook"
)

// 本物の Stripe のテスト環境で、購入から突き合わせまでを通す。BILLING_TEST_STRIPE_KEY（sk_test_...）を渡したときだけ動く。
//
//	BILLING_TEST_STRIPE_KEY=sk_test_... go test -count=1 -v -run TestLive -timeout 20m ./provider/stripe
//
// 商品・価格・メーター・顧客はテストが作り、終わったら片付ける。値段は仮のもの。
//   - 通知は、外から届く URL が要らないように、Stripe のイベントの一覧（中身は Webhook と同じ）を読み、署名を付けて受け口に送る。
//     Stripe は届く順を約束しないので、わざと新しいものから送る。
//   - 決済画面の支払いは、Stripe CLI の `stripe trigger` と同じ呼び出しで済ませる（公開の API の文書には無い）。
//   - 1 か月後の請求は、Stripe のテスト用の時計（test clock）を進めて確かめる。

const (
	liveSecret = "whsec_live_test"
	liveAPIKey = "live-test-api-key"

	// 仮の値段（円、税別）
	seatPrice, machinePrice, unitPrice, creditPrice = 1000, 300, 2, 5000
	creditUnits                                     = 1000
)

type world struct {
	t        *testing.T
	p        *Provider
	run      string // この回だけの名前
	start    time.Time
	shift    time.Duration // テスト用の時計を進めた分
	svc      *billing.Service
	store    *memory.Store
	sink     *liveSink
	reporter map[string]billing.MeterReporter
	h        http.Handler
	meter    string // メーターの ID
	meterKey string // メーターのイベント名

	customers map[string]bool
	delivered map[string]bool
}

// liveSink は送られた操作を覚える反映先。
type liveSink struct{ kinds []string }

func (s *liveSink) Apply(_ context.Context, op billing.Op) error {
	s.kinds = append(s.kinds, string(op.Kind))
	return nil
}

type object = map[string]any

func str(o object, path ...string) string {
	var v any = o
	for _, k := range path {
		m, _ := v.(object)
		v = m[k]
	}
	s, _ := v.(string)
	return s
}

func num(o object, key string) int64 {
	f, _ := o[key].(float64)
	return int64(f)
}

// try は Stripe の API を呼ぶ。kv は項目と値を交互に並べる。
func (w *world) try(method, path string, kv ...string) (object, error) {
	form := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		form.Add(kv[i], kv[i+1])
	}
	b, err := w.p.call(context.Background(), method, path, form)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	var o object
	return o, json.Unmarshal(b, &o)
}

func (w *world) post(path string, kv ...string) object {
	w.t.Helper()
	o, err := w.try(http.MethodPost, path, kv...)
	if err != nil {
		w.t.Fatal(err)
	}
	return o
}

func (w *world) get(path string, kv ...string) object {
	w.t.Helper()
	o, err := w.try(http.MethodGet, path, kv...)
	if err != nil {
		w.t.Fatal(err)
	}
	return o
}

// cleanup は片付け。失敗してもテストは落とさない。
func (w *world) cleanup(method, path string, kv ...string) {
	w.t.Cleanup(func() {
		if _, err := w.try(method, path, kv...); err != nil {
			w.t.Logf("cleanup: %v", err)
		}
	})
}

// newWorld は商品・価格・メーターを Stripe に作り、それを使う billing を組み立てる。
func newWorld(t *testing.T, key, base string) *world {
	t.Helper()
	w := &world{t: t, run: "bt" + strconv.FormatInt(time.Now().UnixNano(), 36), start: time.Now().Add(-5 * time.Second),
		p:         &Provider{WebhookSecret: liveSecret, SecretKey: key, APIBase: base, Client: &http.Client{Timeout: 30 * time.Second}},
		customers: map[string]bool{}, delivered: map[string]bool{}, store: memory.New(), sink: &liveSink{}}

	product := w.post("/v1/products", "name", "billing test "+w.run)
	if product["livemode"] == true {
		t.Fatal("this key belongs to a live account")
	}
	productID := str(product, "id")
	w.cleanup(http.MethodPost, "/v1/products/"+productID, "active", "false")
	w.meterKey = w.run + "_units"
	w.meter = str(w.post("/v1/billing/meters", "display_name", w.meterKey, "event_name", w.meterKey, "default_aggregation[formula]", "sum"), "id")
	w.cleanup(http.MethodPost, "/v1/billing/meters/"+w.meter+"/deactivate")
	price := func(yen int, kv ...string) string {
		kv = append(kv, "product", productID, "currency", "jpy", "unit_amount", strconv.Itoa(yen), "tax_behavior", "exclusive")
		return str(w.post("/v1/prices", kv...), "id")
	}
	seat := price(seatPrice, "recurring[interval]", "month")
	machine := price(machinePrice, "recurring[interval]", "month")
	usage := price(unitPrice, "recurring[interval]", "month", "recurring[usage_type]", "metered", "recurring[meter]", w.meter)
	credit := price(creditPrice)
	coupon := str(w.post("/v1/coupons", "percent_off", "10", "duration", "once"), "id")
	w.cleanup(http.MethodDelete, "/v1/coupons/"+coupon)
	tax := str(w.post("/v1/tax_rates", "display_name", "JCT", "percentage", "10", "inclusive", "false", "country", "JP"), "id")
	w.cleanup(http.MethodPost, "/v1/tax_rates/"+tax, "active", "false")
	w.p.TaxRates = []string{tax}

	entry := func(id, role string) object {
		return object{"provider": Name, "price": id, "plan": "pro", "role": role}
	}
	usageEntry := entry(usage, billing.RoleUsage)
	usageEntry["meter"] = w.meterKey
	b, _ := json.Marshal(object{
		"prices":     []object{entry(seat, billing.RoleBase), entry(machine, billing.RoleMachineSeats), usageEntry},
		"operations": []object{{"operation": "docs.agent.run", "meter": w.meterKey, "units": 50}},
		"credits":    []object{{"credit": "pack", "provider": Name, "price": credit, "meter": w.meterKey, "units": creditUnits}},
		"plans":      []object{{"plan": "pro", "name": "Pro", "credit_coupons": []object{{"provider": Name, "coupon": coupon}}}},
	})
	catalog, err := billing.LoadCatalog(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn}))
	w.store.Now = w.now
	w.svc = &billing.Service{Store: w.store, Catalog: catalog, Sink: w.sink, Logger: logger, Now: w.now}
	w.reporter = map[string]billing.MeterReporter{Name: &Meters{Provider: w.p}}
	w.h = httpapi.Handler(w.svc, []billing.Provider{w.p}, httpapi.Options{APIKey: liveAPIKey, Logger: logger})
	return w
}

func (w *world) now() time.Time { return time.Now().Add(w.shift) }

// api は billing の API を呼び、応答の状態と中身を返す。
func (w *world) api(method, path string, body any) (int, object) {
	w.t.Helper()
	var r io.Reader = http.NoBody
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Authorization", "Bearer "+liveAPIKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, req)
	var o object
	if err := json.Unmarshal(rec.Body.Bytes(), &o); err != nil {
		w.t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
	}
	return rec.Code, o
}

func (w *world) apiOK(method, path string, body any) object {
	w.t.Helper()
	code, o := w.api(method, path, body)
	if code != http.StatusOK {
		w.t.Fatalf("%s %s: %d %v", method, path, code, o)
	}
	return o
}

// deliver は、まだ送っていない Stripe のイベントを、新しいものから billing の受け口に送る。断られたものは次にまた送る。
func (w *world) deliver() error {
	var errs []error
	q := url.Values{"created[gte]": {strconv.FormatInt(w.start.Unix(), 10)}}
	err := w.p.each(context.Background(), "/v1/events", q, func(raw json.RawMessage) error {
		var ev struct {
			ID   string `json:"id"`
			Type string `json:"type"`
			Data struct {
				Object struct {
					Customer string `json:"customer"`
				} `json:"object"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &ev) != nil { // customer が文字列でない、関係のないイベント
			return nil
		}
		if w.delivered[ev.ID] || !w.customers[ev.Data.Object.Customer] {
			return nil
		}
		req := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", bytes.NewReader(raw))
		req.Header.Set("Stripe-Signature", webhook.SignV1([]byte(liveSecret), time.Now(), raw))
		rec := httptest.NewRecorder()
		w.h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			errs = append(errs, fmt.Errorf("%s (%s): %d %s", ev.Type, ev.ID, rec.Code, strings.TrimSpace(rec.Body.String())))
			return nil
		}
		w.delivered[ev.ID] = true
		return nil
	})
	if _, derr := w.svc.Dispatch(context.Background()); derr != nil {
		errs = append(errs, derr)
	}
	return errors.Join(append(errs, err)...)
}

// until は、イベントを送りながら ok が nil を返すまで待つ。
func (w *world) until(what string, ok func() error) {
	w.t.Helper()
	w.poll(what, func() error { return errors.Join(w.deliver(), ok()) })
}

func (w *world) poll(what string, ok func() error) {
	w.t.Helper()
	w.pollFor(2*time.Minute, what, ok)
}

func (w *world) pollFor(limit time.Duration, what string, ok func() error) {
	w.t.Helper()
	deadline := time.Now().Add(limit)
	for {
		err := ok()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(2 * time.Second)
	}
}

var sessionID = regexp.MustCompile(`cs_test_[A-Za-z0-9]+`)

// pay は決済画面 u の支払いを card（Stripe のテスト用のトークン）で済ませ、済んだ決済画面を返す。
func (w *world) pay(u, card string) (object, error) {
	w.t.Helper()
	id := sessionID.FindString(u)
	if id == "" {
		w.t.Fatal("the checkout URL has no session id")
	}
	s := w.get("/v1/checkout/sessions/" + id)
	pm := w.post("/v1/payment_methods", "type", "card", "card[token]", card, "billing_details[email]", w.run+"@example.com",
		"billing_details[name]", "Test", "billing_details[address][country]", "JP", "billing_details[address][postal_code]", "100-0001")
	if _, err := w.try(http.MethodPost, "/v1/payment_pages/"+id+"/confirm", "payment_method", str(pm, "id"),
		"expected_amount", strconv.FormatInt(num(s, "amount_total"), 10)); err != nil {
		return s, err
	}
	w.poll("checkout completes", func() error {
		if s = w.get("/v1/checkout/sessions/" + id); str(s, "status") != "complete" {
			return fmt.Errorf("session is %s", str(s, "status"))
		}
		return nil
	})
	c := str(s, "customer")
	if c == "" {
		w.t.Fatal("the paid session has no customer")
	}
	if !w.customers[c] {
		w.customers[c] = true
		w.cleanup(http.MethodDelete, "/v1/customers/"+c) // 契約も終わる
	}
	return s, nil
}

func (w *world) mustPay(u string) object {
	w.t.Helper()
	s, err := w.pay(u, "tok_visa")
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *world) checkout(body object) string {
	w.t.Helper()
	maps.Copy(body, object{"provider": Name, "success_url": "https://example.com/ok", "cancel_url": "https://example.com/ng"})
	path := "/v1/checkout"
	if body["credit"] != nil {
		path = "/v1/credits/checkout"
	}
	return str(w.apiOK(http.MethodPost, path, body), "url")
}

// sub は記録の契約が want を満たすかを確かめる。
func (w *world) sub(id string, want func(billing.Subscription) bool) error {
	s, ok, err := w.store.Subscription(context.Background(), subscriptionRef(id))
	if err != nil || !ok || !want(s) {
		return fmt.Errorf("subscription = %+v (found %v) %v", s, ok, err)
	}
	return nil
}

// subscriptionRef は Stripe の契約の、billing での ID。
func subscriptionRef(id string) string { return billing.SubscriptionID(Name, id) }

// invoice は Org の請求書のうち want を満たすものを探す。
func (w *world) invoice(org string, want func(billing.Invoice) bool) (billing.Invoice, error) {
	list, err := w.store.Invoices(context.Background(), billing.InvoiceFilter{PayerOrgID: org, Limit: 50})
	if err != nil {
		return billing.Invoice{}, err
	}
	if i := slices.IndexFunc(list, want); i >= 0 {
		return list[i], nil
	}
	return billing.Invoice{}, fmt.Errorf("no matching invoice in %+v", list)
}

func (w *world) ops() string {
	s := strings.Join(w.sink.kinds, " ")
	w.sink.kinds = nil
	return s
}

func (w *world) wantOps(want string) {
	w.t.Helper()
	if got := w.ops(); got != want {
		w.t.Errorf("ops = %q, want %q", got, want)
	}
}

func (w *world) use(org, id string, quantity int) object {
	w.t.Helper()
	o := w.apiOK(http.MethodPost, "/v1/usage", object{"events": []object{{"event_id": id, "org_id": org, "operation": "docs.agent.run", "quantity": quantity}}})
	return o["results"].([]any)[0].(object)
}

// advance はテスト用の時計を to まで進める。
func (w *world) advance(clock string, to time.Time) {
	w.t.Helper()
	ready := func() error {
		if s := str(w.get("/v1/test_helpers/test_clocks/"+clock), "status"); s != "ready" {
			return fmt.Errorf("clock is %s", s)
		}
		return nil
	}
	w.poll("test clock is ready", ready) // 作った直後も、しばらくは進めている途中になる
	w.post("/v1/test_helpers/test_clocks/"+clock+"/advance", "frozen_time", strconv.FormatInt(to.Unix(), 10))
	w.poll("test clock advances", ready)
	w.shift = time.Until(to)
}

func liveKey(t *testing.T) string {
	key := os.Getenv("BILLING_TEST_STRIPE_KEY")
	if key == "" {
		t.Skip("BILLING_TEST_STRIPE_KEY is not set")
	}
	if !strings.HasPrefix(key, "sk_test_") && !strings.HasPrefix(key, "rk_test_") {
		t.Fatal("BILLING_TEST_STRIPE_KEY must be a test key (sk_test_... or rk_test_...)")
	}
	return key
}

// TestLiveSubscription は、購入、利用権、請求書と税、使用量の請求、席の変更、返金、支払いの失敗、解約を通す。
func TestLiveSubscription(t *testing.T) {
	key := liveKey(t)
	t.Parallel()
	w := newWorld(t, key, "")
	ctx := context.Background()
	org := "org_" + w.run
	order := object{"plan_id": "pro", "quantity": 3, "machine_seats": 2, "org_id": org,
		"customer_refs": []object{{"system": "crm", "kind": "account", "id": "acc_" + w.run}}}

	u := w.checkout(maps.Clone(order))
	if _, err := w.pay(u, "tok_chargeDeclined"); err == nil {
		t.Fatal("a declined card was accepted")
	}
	s := w.mustPay(u) // 断られた後、同じ画面で払い直す
	first := int64((3*seatPrice + 2*machinePrice) * 11 / 10)
	if got := num(s, "amount_total"); got != first {
		t.Errorf("checkout total = %d, want %d", got, first)
	}
	customer, id := str(s, "customer"), str(s, "subscription")

	t.Log("購入の通知で利用権が付き、請求書が載る")
	w.until("purchase", func() error {
		_, err := w.invoice(org, func(i billing.Invoice) bool {
			return i.Status == billing.InvoicePaid && i.Total == first && i.Tax == first/11 && i.Number != "" && i.SubscriptionID == subscriptionRef(id)
		})
		return errors.Join(err, w.sub(id, func(s billing.Subscription) bool {
			return s.Status == billing.StatusActive && s.OrgID == org && s.PlanID == "pro" && s.Seats == 3 && s.MachineSeats == 2 && s.Meter == w.meterKey
		}))
	})
	w.wantOps("grant")
	if o, ok, err := w.store.FindRef(ctx, billing.ExternalRef{System: "crm", Kind: "account", ID: "acc_" + w.run}); err != nil || !ok || o.ID != org {
		t.Errorf("customer ref = %+v %v %v", o, ok, err)
	}
	firstInvoice, err := w.invoice(org, func(i billing.Invoice) bool { return i.Total == first })
	if err != nil {
		t.Fatal(err)
	}
	if u := str(w.apiOK(http.MethodPost, "/v1/invoices/"+firstInvoice.ID+"/document", object{}), "url"); !strings.HasPrefix(u, "https://") {
		t.Errorf("invoice document = %q", u)
	}
	if code, o := w.api(http.MethodPost, "/v1/checkout", object{"provider": Name, "plan_id": "pro", "org_id": org,
		"success_url": "https://example.com/ok", "cancel_url": "https://example.com/ng"}); code != http.StatusBadRequest {
		t.Errorf("a second subscription on the same meter: %d %v", code, o)
	}
	// 顧客ポータルは、Stripe の画面で一度設定を保存しないと使えない
	if code, o := w.api(http.MethodPost, "/v1/portal", object{"provider": Name, "org_id": org, "return_url": "https://example.com/"}); code != http.StatusOK {
		t.Logf("portal is not available (save its settings in the Stripe dashboard to test it): %d %v", code, o)
	}

	t.Log("使用量を記録して送る")
	if r := w.use(org, "use_1", 10); r["status"] != "recorded" || num(r, "units") != 500 {
		t.Fatalf("usage = %v", r)
	}
	if r := w.use(org, "use_1", 10); r["status"] != "duplicate" {
		t.Fatalf("usage sent twice = %v", r)
	}
	w.shift = 2 * time.Minute // 報告は 1 分ごとにまとめるので、その分が終わったことにする
	if n, err := w.svc.ReportMeters(ctx, w.reporter); err != nil || n != 1 {
		t.Fatalf("reported %d %v", n, err)
	}
	w.shift = 0
	reported := time.Now() // Stripe は後から足し上げる。1 か月後に進める前に確かめる
	t.Log("席の変更が届く")
	stripeSub := w.get("/v1/subscriptions/" + id)
	seatItem := ""
	for _, it := range stripeSub["items"].(object)["data"].([]any) {
		if num(it.(object), "quantity") == 3 {
			seatItem = str(it.(object), "id")
		}
	}
	w.post("/v1/subscription_items/"+seatItem, "quantity", "5", "proration_behavior", "none")
	w.until("seats", func() error { return w.sub(id, func(s billing.Subscription) bool { return s.Seats == 5 }) })
	w.wantOps("set_seats")

	t.Log("返金の書類（クレジットノート）が載る")
	// 明細を選んで発行する。金額だけ（amount）で発行すると、Stripe は税額を載せない
	line := ""
	for _, l := range w.get("/v1/invoices/" + firstInvoice.ProviderID)["lines"].(object)["data"].([]any) {
		if num(l.(object), "amount") == 3*seatPrice {
			line = str(l.(object), "id")
		}
	}
	w.post("/v1/credit_notes", "invoice", firstInvoice.ProviderID, "lines[0][type]", "invoice_line_item", "lines[0][invoice_line_item]", line,
		"lines[0][quantity]", "1", "refund_amount", strconv.Itoa(seatPrice*11/10))
	w.until("credit note", func() error {
		_, err := w.invoice(org, func(i billing.Invoice) bool {
			return i.Kind == billing.InvoiceCredit && i.OriginalID == firstInvoice.ID && i.Total == 1100 && i.Tax == 100 && i.Status == billing.InvoiceIssued
		})
		return err
	})

	w.pollFor(4*time.Minute, "meter adds up", func() error {
		from := time.Now().Truncate(time.Hour).Add(-time.Hour)
		sum := w.get("/v1/billing/meters/"+w.meter+"/event_summaries", "customer", customer,
			"start_time", strconv.FormatInt(from.Unix(), 10), "end_time", strconv.FormatInt(from.Add(3*time.Hour).Unix(), 10))
		data, _ := sum["data"].([]any)
		if len(data) != 1 || num(data[0].(object), "aggregated_value") != 500 {
			return fmt.Errorf("summaries = %v", data)
		}
		return nil
	})
	t.Logf("メーターの合計に出るまで %s", time.Since(reported).Round(time.Second))

	t.Log("1 か月後の請求書に、席と使った分と税が載る")
	clock := str(w.post("/v1/test_helpers/test_clocks", "name", w.run, "customer", customer,
		"frozen_time", strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)), "id")
	w.cleanup(http.MethodDelete, "/v1/test_helpers/test_clocks/"+clock)
	periodEnd := func() time.Time {
		w.t.Helper()
		data := w.get("/v1/subscriptions/" + id)["items"].(object)["data"].([]any)
		return time.Unix(num(data[0].(object), "current_period_end"), 0)
	}
	w.advance(clock, periodEnd().Add(2*time.Hour)) // 請求書は 1 時間後に確定する
	second := int64((5*seatPrice + 2*machinePrice + 500*unitPrice) * 11 / 10)
	w.until("renewal", func() error {
		_, err := w.invoice(org, func(i billing.Invoice) bool {
			return i.Status == billing.InvoicePaid && i.Total == second && i.Tax == second/11
		})
		return err
	})
	w.wantOps("") // 更新だけでは利用権は変わらない

	t.Log("支払いに失敗しても、再試行の間は使える")
	bad := str(w.post("/v1/payment_methods/pm_card_chargeCustomerFail/attach", "customer", customer), "id")
	w.post("/v1/subscriptions/"+id, "default_payment_method", bad)
	w.advance(clock, periodEnd().Add(2*time.Hour))
	third := int64((5*seatPrice + 2*machinePrice) * 11 / 10)
	w.until("failed renewal", func() error {
		_, err := w.invoice(org, func(i billing.Invoice) bool { return i.Status == billing.InvoiceOpen && i.Total == third })
		if st := str(w.get("/v1/subscriptions/"+id), "status"); st != "past_due" {
			err = errors.Join(err, fmt.Errorf("subscription is %s", st))
		}
		return errors.Join(err, w.sub(id, func(s billing.Subscription) bool { return s.Status == billing.StatusActive }))
	})
	w.wantOps("")

	t.Log("再試行が尽きる")
	w.advance(clock, periodEnd().Add(-24*time.Hour))
	status := str(w.get("/v1/subscriptions/"+id), "status")
	t.Logf("Stripe の設定により、契約は %s になった", status)
	want := map[string]billing.Status{"unpaid": billing.StatusSuspended, "canceled": billing.StatusEnded, "past_due": billing.StatusActive}[status]
	w.until("retries exhausted", func() error { return w.sub(id, func(s billing.Subscription) bool { return s.Status == want }) })
	switch status {
	case "unpaid":
		w.wantOps("suspend")
		good := str(w.post("/v1/payment_methods/pm_card_visa/attach", "customer", customer), "id")
		w.post("/v1/subscriptions/"+id, "default_payment_method", good)
		open := w.get("/v1/invoices", "subscription", id, "status", "open")["data"].([]any)
		for _, in := range open {
			w.post("/v1/invoices/"+str(in.(object), "id")+"/pay", "payment_method", good)
		}
		w.until("paid again", func() error {
			return w.sub(id, func(s billing.Subscription) bool { return s.Status == billing.StatusActive })
		})
		w.wantOps("resume")
	case "canceled":
		w.wantOps("end")
		return
	default:
		w.wantOps("")
	}

	t.Log("解約で利用権を終える")
	if _, err := w.try(http.MethodDelete, "/v1/subscriptions/"+id); err != nil {
		t.Fatal(err)
	}
	w.until("cancel", func() error {
		return w.sub(id, func(s billing.Subscription) bool { return s.Status == billing.StatusEnded })
	})
	w.wantOps("end")
}

// TestLiveReconcile は、通知を 1 つも受け取らなくても、突き合わせで契約・請求書・クレジット・返金が揃うことと、後から届いた
// 通知で二重にならないことを確かめる。
func TestLiveReconcile(t *testing.T) {
	key := liveKey(t)
	t.Parallel()
	w := newWorld(t, key, "")
	ctx := context.Background()
	org := "org_" + w.run
	// 同じアカウントのほかの契約は読めないので、誤りはログに出すだけにする
	reconcile := func(f func() (billing.ReconcileReport, error)) {
		t.Helper()
		rep, err := f()
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("checked %d, fixed %d, errors %d", rep.Checked, rep.Fixed, len(rep.Errors))
		if _, err := w.svc.Dispatch(ctx); err != nil {
			t.Fatal(err)
		}
	}
	subs := func() (billing.ReconcileReport, error) { return w.svc.ReconcileProvider(ctx, w.p) }
	invoices := func() (billing.ReconcileReport, error) { return w.svc.ReconcileInvoices(ctx, w.p) }
	credits := func() (billing.ReconcileReport, error) { return w.svc.ReconcileCredits(ctx, w.p) }

	t.Log("契約と請求書")
	s := w.mustPay(w.checkout(object{"plan_id": "pro", "quantity": 2, "org_id": org, "usage": "prepaid"}))
	customer, id := str(s, "customer"), str(s, "subscription")
	total := int64(2 * seatPrice * 11 / 10)
	w.poll("subscription and invoice", func() error {
		reconcile(subs)
		reconcile(invoices)
		_, err := w.invoice(org, func(i billing.Invoice) bool { return i.Status == billing.InvoicePaid && i.Total == total })
		return errors.Join(err, w.sub(id, func(s billing.Subscription) bool {
			return s.Status == billing.StatusActive && s.Seats == 2 && s.Meter == "" && s.CustomerID == customer
		}))
	})
	w.wantOps("grant")

	t.Log("クレジットの購入（プランの割引）")
	s = w.mustPay(w.checkout(object{"credit": "pack", "quantity": 2, "org_id": org}))
	paid := int64(2 * creditPrice * 9 / 10 * 11 / 10)
	if got := num(s, "amount_total"); got != paid || str(s, "customer") != customer {
		t.Errorf("credit checkout: total %d (want %d), customer %q (want %q)", got, paid, str(s, "customer"), customer)
	}
	balance := func(want int64) error {
		o := w.apiOK(http.MethodGet, "/v1/credits?org_id="+org, nil)
		meters, _ := o["meters"].([]any)
		if len(meters) != 1 || num(meters[0].(object), "remaining_units") != want {
			return fmt.Errorf("credits = %v, want %d", meters, want)
		}
		return nil
	}
	w.poll("credits", func() error { // 済んだ決済画面が一覧に出るまで、少しかかることがある
		reconcile(credits)
		return balance(2 * creditUnits)
	})
	if r := w.use(org, "use_1", 10); num(r, "credit_units") != 500 || num(r, "uncovered_units") != 0 {
		t.Fatalf("usage = %v", r)
	}

	t.Log("後から通知が届いても、二重に付かない")
	w.until("late events", func() error {
		_, err := w.invoice(org, func(i billing.Invoice) bool { return i.Status == billing.InvoicePaid && i.Total == paid })
		return errors.Join(err, balance(2*creditUnits-500))
	})
	w.wantOps("")

	t.Log("半分の返金で、クレジットも半分取り消す")
	w.post("/v1/refunds", "payment_intent", str(s, "payment_intent"), "amount", strconv.FormatInt(paid/2, 10))
	w.poll("refund", func() error {
		reconcile(credits)
		return balance(creditUnits - 500)
	})
	if err := errors.Join(w.deliver(), balance(creditUnits-500)); err != nil {
		t.Error(err)
	}

	t.Log("席の変更と解約")
	item := str(w.get("/v1/subscriptions/" + id)["items"].(object)["data"].([]any)[0].(object), "id")
	w.post("/v1/subscription_items/"+item, "quantity", "4", "proration_behavior", "none")
	reconcile(subs)
	if err := w.sub(id, func(s billing.Subscription) bool { return s.Seats == 4 }); err != nil {
		t.Error(err)
	}
	w.wantOps("set_seats")
	if _, err := w.try(http.MethodDelete, "/v1/subscriptions/"+id); err != nil {
		t.Fatal(err)
	}
	reconcile(subs)
	ended := func() error {
		return w.sub(id, func(s billing.Subscription) bool { return s.Status == billing.StatusEnded })
	}
	if err := ended(); err != nil {
		t.Error(err)
	}
	w.wantOps("end")
	if err := errors.Join(w.deliver(), ended()); err != nil { // 遅れて届いた通知では、何も変わらない
		t.Error(err)
	}
	w.wantOps("")
}
