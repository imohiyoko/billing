package billing

import (
	"cmp"
	"context"
	"fmt"
	"math/bits"
	"net/http"
	"slices"
	"strconv"
	"time"
)

// 前払いのクレジット。
//
// クレジットは使用量と同じ単位（操作の重みの合計）で持ち、まとまり（CreditLot）ごとに期限がある。使用量を記録するときに
// 残高から引き、足りない分だけを後払い（従量の契約）に回す。後払いの契約が無ければ、足りない分は請求しない（Uncovered）。
//
// 前払いだけ、後払いだけ、前払いと足りない分の後払い、の違いは「残高があるか」と「従量の品目の付いた契約があるか」だけで決まる。
// 組み合わせごとの分岐は作らない。

// CreditKind はクレジットの種類。買ったものと無償のものは、帳簿でも表示でも分ける。
type CreditKind string

const (
	CreditPaid     CreditKind = "paid"     // お金を払って買った
	CreditFree     CreditKind = "free"     // 0 円の購入（全額の割引など）
	CreditIncluded CreditKind = "included" // プランに付く無料分
)

// CreditLot はクレジットのまとまり。
type CreditLot struct {
	ID         string // 購入は Provider + ":" + 支払いの ID、プランの無料分は PlanCreditID
	OrgID      string // 使う相手
	PayerOrgID string // 払った相手（プランの無料分では空）
	Kind       CreditKind
	Meter      string
	// SubscriptionID はプランの無料分の元の契約（billing の契約 ID）。この契約が使える間だけ使える
	SubscriptionID string
	Units          int64
	Used           int64
	Revoked        int64 // 返金で取り消した分。使った後の返金では、Used との合計が Units を超えることがある
	Amount         int64 // 払った額（税込み、通貨の最小単位）
	Currency       string
	StartsAt       time.Time // この時刻以後に使った分に充てる
	ExpiresAt      time.Time // この時刻より前に使った分に充てる
}

// Remaining は残りの単位数。
func (l CreditLot) Remaining() int64 { return max(0, l.Units-l.Used-l.Revoked) }

// CreditUse は使用量 1 件に充てたクレジット。
type CreditUse struct {
	LotID   string
	OrgID   string
	EventID string
	Units   int64
}

// AllocateCredits は使用量 e に充てるクレジットを lots から選び、選んだ分を lots の Used に足す。Store の実装が、lots をほかから
// 変えられないようにした中で呼ぶ。期限の近い順に使い、同じ期限なら無償のものを先に使う。
func AllocateCredits(lots []*CreditLot, e MeterEvent) []CreditUse {
	var usable []*CreditLot
	for _, l := range lots {
		if l.OrgID == e.OrgID && l.Meter == e.Meter && l.Remaining() > 0 &&
			!e.OccurredAt.Before(l.StartsAt) && e.OccurredAt.Before(l.ExpiresAt) &&
			(l.SubscriptionID == "" || slices.Contains(e.CreditSubscriptions, l.SubscriptionID)) {
			usable = append(usable, l)
		}
	}
	paid := func(l *CreditLot) int {
		if l.Kind == CreditPaid {
			return 1
		}
		return 0
	}
	slices.SortFunc(usable, func(a, b *CreditLot) int {
		return cmp.Or(a.ExpiresAt.Compare(b.ExpiresAt), cmp.Compare(paid(a), paid(b)), cmp.Compare(a.ID, b.ID))
	})
	var out []CreditUse
	need := e.Units
	for _, l := range usable {
		if need == 0 {
			break
		}
		n := min(need, l.Remaining())
		l.Used += n
		need -= n
		out = append(out, CreditUse{LotID: l.ID, OrgID: e.OrgID, EventID: e.EventID, Units: n})
	}
	return out
}

// CreditStore はクレジットの台帳。使用量に充てるのは MeterStore.AddMeterEvents が行う。
type CreditStore interface {
	// GrantCredit はクレジットを足し、変わったかを返す。同じ ID がもうあれば足さない。プランの無料分（SubscriptionID がある）は、
	// 単位数が前より多ければ増やす（減らさない）。refs は払った相手の顧客に付ける外部の ID。
	GrantCredit(ctx context.Context, lot CreditLot, refs []ExternalRef) (changed bool, err error)
	// RevokeCredit は取り消した分を revoked にし、変わったかを返す。at より新しい時刻の取り消しが記録にあれば何もしない。
	// 同じ時刻なら多い方を残す（返金の合計は増えていくので、少ない方が古い）。
	RevokeCredit(ctx context.Context, lotID string, revoked int64, at time.Time) (changed bool, err error)
	// CreditLot はクレジットを 1 件返す。
	CreditLot(ctx context.Context, id string) (CreditLot, bool, error)
	// CreditLots は Org の、期限が after より後のクレジットを、期限の近い順（同じなら ID の順）に返す。
	CreditLots(ctx context.Context, orgID string, after time.Time) ([]CreditLot, error)
}

// クレジットの設定の範囲。
const (
	// DefaultCreditDays は買ったクレジットの既定の有効日数。資金決済法の前払式支払手段の適用除外（発行の日から 6 か月以内に
	// 限って使えるもの）に、どの月に買っても収まる長さ。
	DefaultCreditDays = 180
	maxCreditDays     = 3650
	maxCreditUnits    = 1_000_000_000
	maxCreditQuantity = 1000
)

// CreditPack は買えるクレジット。
type CreditPack struct {
	ID       string // 呼ぶ側が指定する名前
	Provider string
	PriceID  string // 決済サービスの 1 回払いの価格
	Meter    string
	Units    int64
	Days     int  // 買ってから使える日数
	Untaxed  bool // 買うときに税を付けない
}

// PlanCredit はプランに毎月付く無料のクレジット。
type PlanCredit struct {
	Meter string
	Units int64
}

// CreditCatalog は、クレジットの商品と、プランに付く無料分・割引も引ける Catalog。
type CreditCatalog interface {
	CreditPack(provider, id string) (CreditPack, bool)
	// PlanCredits はプランに毎月付く無料のクレジットを返す。
	PlanCredits(planID string) []PlanCredit
	// CreditCoupon は、プランの契約がある Org がクレジットを買うときの割引（決済サービスのクーポンの ID）を返す。無ければ空。
	CreditCoupon(provider, planID string) string
}

// CreditCheckoutProvider はクレジットを売る決済画面を作れる決済サービス。
type CreditCheckoutProvider interface {
	Provider
	CreateCreditCheckout(ctx context.Context, req ProviderCreditCheckout) (string, error)
}

// ProviderCreditCheckout はクレジットを売る決済画面の中身。
type ProviderCreditCheckout struct {
	PriceID    string
	Quantity   int
	Coupon     string // 割引。無ければ空
	Untaxed    bool
	CustomerID string
	SuccessURL string
	CancelURL  string
	// Metadata は支払いに書く値。CreditSnapshot.Metadata で戻ってくる
	Metadata        map[string]string
	ClientReference string
}

// CreditProvider はクレジットの支払いと返金のイベントを読める決済サービス。
type CreditProvider interface {
	Provider
	// ParseCreditWebhook は Webhook の真正性を確かめ、クレジットのスナップショットに変える。関係しないイベントは空で返す。
	ParseCreditWebhook(h http.Header, body []byte) ([]CreditSnapshot, error)
}

// CreditLister はクレジットの支払いの一覧を読める決済サービス。突き合わせに使う。
type CreditLister interface {
	Name() string
	// ListCredits は now から見て、まだ変わりうる新しさの支払いを読み、1 件ずつ fn に渡す。OccurredAt は呼ぶ側が埋める。
	ListCredits(ctx context.Context, now time.Time, fn func(snap CreditSnapshot, err error)) error
}

// CreditSnapshot は、決済サービスから読み取った、クレジットの支払いか返金の状態。
type CreditSnapshot struct {
	Provider   string
	PaymentID  string
	OccurredAt time.Time
	Purchase   *CreditPurchase // 支払いが済んだとき
	Refund     *CreditRefund   // 返金の合計が分かるとき
}

// CreditPurchase は済んだ支払い。
type CreditPurchase struct {
	At         time.Time // 支払いの時刻（分からなければ決済画面を作った時刻）
	CustomerID string
	Amount     int64 // 割引の後の税込みの額
	Currency   string
	Metadata   map[string]string
}

// CreditRefund は支払いのうち、これまでに返金した合計。
type CreditRefund struct {
	Refunded, Total int64
}

// 決済画面に書くクレジットの中身。買う画面を開いた後で設定を変えても、見せたとおりのものを付けるために、支払いに書いておく。
const (
	MetaCreditMeter = "credit_meter"
	MetaCreditUnits = "credit_units"
	MetaCreditDays  = "credit_days"
)

// CreditCheckoutRequest はクレジットの購入の依頼。
type CreditCheckoutRequest struct {
	Provider   string
	Credit     string // CreditPack.ID
	Quantity   int    // 省くと 1
	OrgID      string
	PayerOrgID string // 省略すると OrgID
	SuccessURL string
	CancelURL  string
}

// CreditCheckout はクレジットを買う決済画面を作り、その URL を返す。
func (s *Service) CreditCheckout(ctx context.Context, providers map[string]Provider, req CreditCheckoutRequest) (string, error) {
	p, ok := providers[req.Provider].(CreditCheckoutProvider)
	if !ok {
		if _, known := providers[req.Provider]; known {
			return "", fmt.Errorf("%w: credits with %s", ErrUnsupported, req.Provider)
		}
		return "", fmt.Errorf("%w: unknown provider %q", ErrInvalid, req.Provider)
	}
	if req.Quantity == 0 {
		req.Quantity = 1
	}
	if req.OrgID == "" || req.Credit == "" || req.SuccessURL == "" || req.CancelURL == "" || req.Quantity < 0 || req.Quantity > maxCreditQuantity {
		return "", fmt.Errorf("%w: org_id, credit, success_url and cancel_url are required, and quantity must be 1 to %d", ErrInvalid, maxCreditQuantity)
	}
	cat, ok := s.Catalog.(CreditCatalog)
	if !ok {
		return "", fmt.Errorf("%w: catalog has no credits", ErrUnsupported)
	}
	pack, ok := cat.CreditPack(req.Provider, req.Credit)
	if !ok {
		return "", fmt.Errorf("%w: unknown credit %q for %s", ErrInvalid, req.Credit, req.Provider)
	}
	payer := cmp.Or(req.PayerOrgID, req.OrgID)
	customerID, err := s.providerCustomer(ctx, req.Provider, payer)
	if err != nil {
		return "", err
	}
	subs, err := s.Store.OrgSubscriptions(ctx, req.OrgID)
	if err != nil {
		return "", err
	}
	coupon := ""
	for _, sub := range subs {
		if sub.Status == StatusActive && coupon == "" {
			coupon = cat.CreditCoupon(req.Provider, sub.PlanID)
		}
	}
	return p.CreateCreditCheckout(ctx, ProviderCreditCheckout{PriceID: pack.PriceID, Quantity: req.Quantity, Coupon: coupon, Untaxed: pack.Untaxed,
		CustomerID: customerID, SuccessURL: req.SuccessURL, CancelURL: req.CancelURL, ClientReference: payer,
		Metadata: map[string]string{MetaOrgID: req.OrgID, MetaPayerOrgID: payer, MetaCreditMeter: pack.Meter,
			MetaCreditUnits: strconv.FormatInt(pack.Units*int64(req.Quantity), 10), MetaCreditDays: strconv.Itoa(pack.Days)}})
}

// ApplyCredit はクレジットの支払いと返金を台帳に反映し、変わったかを返す。クレジットの支払いでないものの返金は無視する。
func (s *Service) ApplyCredit(ctx context.Context, snap CreditSnapshot) (changed bool, err error) {
	id := snap.Provider + ":" + snap.PaymentID
	if p := snap.Purchase; p != nil {
		units, errU := strconv.ParseInt(p.Metadata[MetaCreditUnits], 10, 64)
		days, errD := strconv.Atoi(p.Metadata[MetaCreditDays])
		org, meter := p.Metadata[MetaOrgID], p.Metadata[MetaCreditMeter]
		if errU != nil || errD != nil || units < 1 || days < 1 || days > maxCreditDays || org == "" || meter == "" {
			return false, fmt.Errorf("billing: payment %s has unusable credit metadata", id)
		}
		lot := CreditLot{ID: id, OrgID: org, PayerOrgID: cmp.Or(p.Metadata[MetaPayerOrgID], org), Kind: CreditPaid, Meter: meter,
			Units: units, Amount: p.Amount, Currency: p.Currency, StartsAt: p.At.UTC(),
			// 取りこぼした支払いを後から付けるときも、付けた時から数える
			ExpiresAt: snap.OccurredAt.UTC().Add(time.Duration(days) * 24 * time.Hour)}
		if p.Amount == 0 {
			lot.Kind = CreditFree
		}
		var refs []ExternalRef
		if p.CustomerID != "" {
			refs = []ExternalRef{{System: snap.Provider, Kind: "customer", ID: p.CustomerID}}
		}
		if changed, err = s.Store.GrantCredit(ctx, lot, refs); err != nil {
			return false, err
		}
	}
	if r := snap.Refund; r != nil && r.Total > 0 {
		lot, ok, err := s.Store.CreditLot(ctx, id)
		if err != nil || !ok {
			return changed, err
		}
		revoked, err := s.Store.RevokeCredit(ctx, id, share(lot.Units, r.Refunded, r.Total), snap.OccurredAt.UTC())
		return changed || revoked, err
	}
	return changed, nil
}

// share は units のうち part/total の分（切り捨て）。
func share(units, part, total int64) int64 {
	if part >= total {
		return units
	}
	if part <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(units), uint64(part))
	q, _ := bits.Div64(hi, lo, uint64(total)) // part < total なので、商は units より小さい
	return int64(q)
}

// ReconcileCredits は決済サービス p の支払いの一覧で、取りこぼしたクレジットの支払いと返金を台帳に足す。
func (s *Service) ReconcileCredits(ctx context.Context, p CreditLister) (ReconcileReport, error) {
	var rep ReconcileReport
	start := s.listedAt()
	err := p.ListCredits(ctx, start, func(snap CreditSnapshot, err error) {
		if err != nil {
			rep.fail(p.Name(), err)
			return
		}
		snap.Provider, snap.OccurredAt = p.Name(), start
		rep.Checked++
		changed, err := s.ApplyCredit(ctx, snap)
		if err != nil {
			rep.fail(snap.Provider+":"+snap.PaymentID, err)
		} else if changed {
			rep.Fixed++
		}
	})
	return rep, err
}

// PlanCreditID はプランの無料分の ID。契約・メーター・月ごとに 1 つ。
func PlanCreditID(subscriptionID, meter string, start time.Time) string {
	return fmt.Sprintf("plan:%s:%s:%d", subscriptionID, meter, start.Unix())
}

// planCredits は、契約 sub で t に使える無料のクレジットを返す（meter が空ならすべてのメーター）。
//
// 無料分は契約が始まった時刻から 1 か月ごとに区切り、余っても次の月に持ち越さない。毎月の処理で付けるのではなく、使用量や
// 残高を見るときに、その月の分がまだ無ければ付ける。月の途中で多いプランに変えると、差の分だけ増える。
func (s *Service) planCredits(sub Subscription, meter string, t time.Time) []CreditLot {
	cat, ok := s.Catalog.(CreditCatalog)
	if !ok {
		return nil
	}
	anchor, planID := time.Unix(0, 0).UTC(), sub.PlanID // 始まりの記録が無い古い契約は、暦の月（UTC）で区切る
	if len(sub.Plans) > 0 {
		anchor = sub.Plans[0].Since.UTC()
		planID = sub.Plans[0].PlanID
		for _, p := range sub.Plans {
			if !p.Since.After(t) {
				planID = p.PlanID
			}
		}
	}
	if t.Before(anchor) {
		return nil
	}
	start, end := monthOf(anchor, t.UTC())
	var out []CreditLot
	for _, c := range cat.PlanCredits(planID) {
		if meter == "" || c.Meter == meter {
			out = append(out, CreditLot{ID: PlanCreditID(sub.ID, c.Meter, start), OrgID: sub.OrgID, Kind: CreditIncluded, Meter: c.Meter,
				SubscriptionID: sub.ID, Units: c.Units, StartsAt: start, ExpiresAt: end})
		}
	}
	return out
}

// monthOf は、anchor から 1 か月ごとに区切ったとき、t（anchor 以後）を含む月の始まりと終わりを返す。
func monthOf(anchor, t time.Time) (start, end time.Time) {
	add := func(n int) time.Time {
		y, m, d := anchor.Date()
		last := time.Date(y, m+time.Month(n)+1, 0, 0, 0, 0, 0, time.UTC).Day() // 31 日に始まった契約は、短い月では月末
		return time.Date(y, m+time.Month(n), min(d, last), anchor.Hour(), anchor.Minute(), anchor.Second(), anchor.Nanosecond(), time.UTC)
	}
	n := (t.Year()-anchor.Year())*12 + int(t.Month()-anchor.Month())
	if add(n).After(t) {
		n--
	}
	return add(n), add(n + 1)
}

// CreditBalance は Org の、メーターごとの今の残高。
type CreditBalance struct {
	Meter    string
	Lots     []CreditLot // 今使えるもの（使い切ったものも、期限までは入る）。期限の近い順
	Postpaid bool        // 足りない分を後払いにできる（従量の品目の付いた使える契約がある）
}

// Remaining は残りの単位数の合計。
func (b CreditBalance) Remaining() int64 {
	var n int64
	for _, l := range b.Lots {
		n += l.Remaining()
	}
	return n
}

// Allowed は、これから使う分を払えるか（残高があるか、後払いにできるか）。
func (b CreditBalance) Allowed() bool { return b.Postpaid || b.Remaining() > 0 }

// Credits は Org の今の残高を、メーターの名前の順に返す。
func (s *Service) Credits(ctx context.Context, orgID string) ([]CreditBalance, error) {
	now := s.now()
	subs, err := s.Store.OrgSubscriptions(ctx, orgID)
	if err != nil {
		return nil, err
	}
	byMeter := map[string]*CreditBalance{}
	balance := func(meter string) *CreditBalance {
		if byMeter[meter] == nil {
			byMeter[meter] = &CreditBalance{Meter: meter}
		}
		return byMeter[meter]
	}
	active := map[string]bool{"": true}
	for _, sub := range subs {
		if sub.Status != StatusActive {
			continue
		}
		active[sub.ID] = true
		if sub.Meter != "" {
			balance(sub.Meter).Postpaid = true
		}
		for _, lot := range s.planCredits(sub, "", now) {
			if _, err := s.Store.GrantCredit(ctx, lot, nil); err != nil {
				return nil, err
			}
		}
	}
	lots, err := s.Store.CreditLots(ctx, orgID, now)
	if err != nil {
		return nil, err
	}
	for _, l := range lots {
		if active[l.SubscriptionID] && !l.StartsAt.After(now) {
			b := balance(l.Meter)
			b.Lots = append(b.Lots, l)
		}
	}
	out := make([]CreditBalance, 0, len(byMeter))
	for _, b := range byMeter {
		out = append(out, *b)
	}
	slices.SortFunc(out, func(a, b CreditBalance) int { return cmp.Compare(a.Meter, b.Meter) })
	return out, nil
}

// UsageBilling は、契約を始めるときに選ぶ、使った分の払い方。
type UsageBilling string

const (
	// UsagePostpaid は従量の品目を付け、クレジットで足りない分を後払いにする。
	UsagePostpaid UsageBilling = "postpaid"
	// UsagePrepaid は従量の品目を付けない。クレジットの残高の分だけ使える。
	UsagePrepaid UsageBilling = "prepaid"
)
