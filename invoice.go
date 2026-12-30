package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// 請求書は 2 通りある。
//
//   - 決済サービスが出すもの（Stripe など）: billing は金額・税・状態の写しだけを持ち、書類は決済サービスのものを使う。
//   - 決済サービスが出さないもの（PAY.JP など）: 支払いの記録から billing が発行する（Service.Issuer）。番号・発行者・税は
//     発行したときの値で固定し、後から変えない。
//
// 返金は請求書を書き換えず、別の書類（InvoiceCredit。Stripe の credit note、日本の適格返還請求書）として持つ。

// InvoiceKind は書類の種類。
type InvoiceKind string

const (
	InvoiceBill   InvoiceKind = "invoice"
	InvoiceCredit InvoiceKind = "credit_note" // 返金や減額。金額は正の数で持つ
)

// InvoiceStatus は書類の状態。
type InvoiceStatus string

const (
	InvoiceOpen          InvoiceStatus = "open"
	InvoiceUncollectible InvoiceStatus = "uncollectible"
	InvoicePaid          InvoiceStatus = "paid"
	InvoiceIssued        InvoiceStatus = "issued" // 返金の書類
	InvoiceVoid          InvoiceStatus = "void"
)

// rank は状態の進み具合。決済サービスのイベントの時刻は秒までなので、同じ秒の「確定」と「支払い」が前後して届いても
// 戻らないように、進んだ方を残す。
func (s InvoiceStatus) rank() int {
	switch s {
	case InvoiceUncollectible:
		return 1
	case InvoicePaid:
		return 2
	case InvoiceVoid:
		return 3
	}
	return 0
}

// TaxLine は税率ごとの税額。
type TaxLine struct {
	RateID    string // 決済サービスの税率の ID（billing が発行したものには無い）
	RateBps   int    // 税率（0.01% 単位。10% は 1000）。決済サービスが税率の ID しか渡さないときは 0
	Taxable   int64  // 税抜きの対象額
	Amount    int64  // 税額
	Inclusive bool   // 価格に含まれる税（内税）
}

// InvoiceSnapshot は、決済サービスから読み取った、ある時点の請求書・返金の書類・支払いの状態。
type InvoiceSnapshot struct {
	Provider       string
	ProviderID     string // 請求書（請求書の無い決済サービスでは支払い）の ID
	OccurredAt     time.Time
	Kind           InvoiceKind
	OriginalID     string // InvoiceCredit のとき、元の請求書の決済サービスでの ID
	SubscriptionID string // 決済サービスの契約 ID。契約と関係なければ空
	CustomerID     string
	Metadata       map[string]string // 契約（契約の無い請求書では請求書そのもの）のメタデータ。org_id と payer_org_id を読む。読めない決済サービスでは nil
	Number         string
	Status         InvoiceStatus
	Currency       string // 小文字の ISO 4217
	Total          int64  // 税込みの合計（通貨の最小単位）
	Taxes          []TaxLine
	IssuedAt       time.Time
	PaidAt         time.Time

	// Unissued は決済サービスが請求書を出さない支払い。billing が請求書を発行する。
	Unissued bool
	// Refunded は Unissued の支払いの、これまでの返金の合計。RefundedAt はそうなった時刻で、返金の書類の日付になる。
	// 時刻が分からないとき（ゼロ値）は返金の書類を作らない。
	Refunded   int64
	RefundedAt time.Time
}

// Invoice は請求書・返金の書類の記録。
type Invoice struct {
	ID             string // Provider + ":" + ProviderID
	Provider       string
	ProviderID     string
	Kind           InvoiceKind
	OriginalID     string // InvoiceCredit のとき、元の Invoice.ID
	SubscriptionID string // billing の契約 ID（Subscription.ID）
	OrgID          string // 利用権を付けた相手
	PayerOrgID     string // 負担する相手（請求先）
	Number         string
	Status         InvoiceStatus
	Currency       string
	Total          int64
	Tax            int64 // 税額の合計（Total に含まれる）
	Taxes          []TaxLine
	IssuedAt       time.Time
	PaidAt         *time.Time
	OccurredAt     time.Time // 反映した最新のスナップショットの時刻

	// ここから下は billing が発行した書類だけが持つ。
	SelfIssued         bool
	IssuerName         string
	RegistrationNumber string // 適格請求書発行事業者の登録番号（T と 13 桁）。無ければ適格請求書にはならない
	Description        string // 呼ぶ側が決めた取引の内容。空ならプランの名前を書く
	TaxRounding        Rounding
	Refunded           int64 // 返金の書類を作り終えた合計
}

// InvoiceID は決済サービスの請求書の ID から billing の請求書の ID を作る。
func InvoiceID(provider, providerID string) string { return provider + ":" + providerID }

// InvoiceNumber は billing が発行する書類の番号。n は種類ごとの通し番号。
func InvoiceNumber(kind InvoiceKind, n int64) string {
	prefix := "INV"
	if kind == InvoiceCredit {
		prefix = "CN"
	}
	return fmt.Sprintf("%s-%06d", prefix, n)
}

// InvoiceFilter は請求書の一覧の条件。空の項目は絞らない。
type InvoiceFilter struct {
	PayerOrgID string
	From, To   time.Time // IssuedAt が From 以後、To より前
	After      string    // この ID の次から（前のページの最後の ID）
	Limit      int
}

// InvoiceProvider は請求書や支払いのイベントを読める決済サービス。
type InvoiceProvider interface {
	Provider
	// ParseInvoiceWebhook は Webhook の真正性を確かめ、請求書のスナップショットに変える。関係しないイベントは空で返す。
	ParseInvoiceWebhook(h http.Header, body []byte) ([]InvoiceSnapshot, error)
}

// InvoiceLister は請求書の一覧を読める決済サービス。突き合わせに使う。
type InvoiceLister interface {
	Name() string
	// ListInvoices は now から見て、まだ変わりうる新しさの請求書を読み、1 件ずつ fn に渡す。OccurredAt は呼ぶ側が埋める。
	ListInvoices(ctx context.Context, now time.Time, fn func(snap InvoiceSnapshot, err error)) error
}

// RefundHistorian は、請求書を出さない決済サービスで、支払いの返金の経過を読めるもの。
type RefundHistorian interface {
	// RefundHistory は支払い providerID の返金のたびのスナップショットを、古い順に返す。
	RefundHistory(ctx context.Context, providerID string) ([]InvoiceSnapshot, error)
}

// InvoiceLinker は請求書の書類の URL を返せる決済サービス。URL には期限があるので、記録せずに毎回読む。
type InvoiceLinker interface {
	InvoiceURL(ctx context.Context, kind InvoiceKind, providerID string) (string, error)
}

// InvoiceOwnerReader は、請求書や支払いそのものに載っていない契約を読める決済サービス。
type InvoiceOwnerReader interface {
	// InvoiceOwner は snap の契約 ID とメタデータを読む。返金の書類では、元の請求書の契約を読む。
	// 契約と関係なければ ID は空。読めたときのメタデータは、空でも nil にしない。契約が消えていれば ErrNotFound。
	InvoiceOwner(ctx context.Context, snap InvoiceSnapshot) (subscriptionID string, metadata map[string]string, err error)
}

// ErrUnknownOwner は、請求書が billing の契約のものか分からない（契約や元の請求書が記録に無く、メタデータも読めていない）。
var ErrUnknownOwner = errors.New("billing: cannot tell whose invoice this is")

// ApplyInvoiceFrom は ApplyInvoice と同じ。請求書だけで相手が分からなければ、決済サービス p に契約を聞いて決める。
func (s *Service) ApplyInvoiceFrom(ctx context.Context, p any, snap InvoiceSnapshot) (changed bool, err error) {
	changed, err = s.ApplyInvoice(ctx, snap)
	r, ok := p.(InvoiceOwnerReader)
	if !ok || !errors.Is(err, ErrUnknownOwner) {
		return changed, err
	}
	id, meta, readErr := r.InvoiceOwner(ctx, snap)
	if errors.Is(readErr, ErrNotFound) {
		// 消された契約。再送や突き合わせを続けても分かるようにはならない。取りこぼした billing の契約かもしれないので、人に知らせる
		s.log().Warn("billing: not recording an invoice whose subscription no longer exists; check whether it is yours",
			"provider", snap.Provider, "invoice", snap.ProviderID, "subscription", snap.SubscriptionID)
		return false, nil
	}
	if readErr != nil {
		return false, errors.Join(err, readErr)
	}
	snap.SubscriptionID, snap.Metadata = id, meta
	return s.ApplyInvoice(ctx, snap)
}

// ApplyInvoice はスナップショットを請求書の記録に反映し、記録が変わったかを返す。
//
// 契約にも billing の顧客にも結び付かない請求書（決済サービスで別に作ったもの）は記録しない。
// 決済サービスが請求書を出さない支払いは、Issuer が無ければ記録しない（後から設定すれば、突き合わせで発行される）。
func (s *Service) ApplyInvoice(ctx context.Context, snap InvoiceSnapshot) (changed bool, err error) {
	id := InvoiceID(snap.Provider, snap.ProviderID)
	rec, found, err := s.Store.Invoice(ctx, id)
	if err != nil {
		return false, err
	}
	if snap.Unissued && !found && (s.Issuer == nil || snap.IssuedAt.Before(s.Issuer.Since)) {
		return false, nil // 新しくは発行しない。発行済みなら、後から設定を変えても返金の書類は出す
	}
	orgID, payerID := rec.OrgID, rec.PayerOrgID
	if !found { // 記録した後で契約が読めなくなっても、相手は変わらない
		if orgID, payerID, err = s.invoiceOwner(ctx, snap); err != nil {
			return false, err
		}
	}
	if payerID == "" {
		// メタデータが読めて org_id が無ければ、billing の契約ではない。読めていないなら、まだ言い切れない
		if (snap.SubscriptionID != "" || snap.OriginalID != "") && snap.Metadata == nil {
			return false, fmt.Errorf("%w: %s", ErrUnknownOwner, InvoiceID(snap.Provider, snap.ProviderID))
		}
		s.log().Info("billing: ignoring an invoice that belongs to no billing customer", "provider", snap.Provider, "invoice", snap.ProviderID)
		return false, nil
	}
	err = s.Store.UpdateInvoice(ctx, id, func(cur Invoice, found bool) ([]Invoice, error) {
		changed = false
		if found && !cur.SelfIssued {
			if snap.Status.rank() < cur.Status.rank() ||
				snap.Status.rank() == cur.Status.rank() && snap.OccurredAt.Before(cur.OccurredAt) {
				return nil, nil // 古いスナップショット
			}
		}
		next := cur
		if !found || !cur.SelfIssued { // 発行した書類は書き換えない
			next = newInvoice(snap, id, orgID, payerID)
			if next.SubscriptionID == "" {
				next.SubscriptionID = cur.SubscriptionID // 元の請求書から読んだ契約は、書類には載っていない
			}
			if snap.Unissued {
				if err := s.Issuer.issue(&next); err != nil {
					return nil, err
				}
			}
		}
		out := []Invoice{next}
		if next.SelfIssued && snap.Refunded > next.Refunded && !snap.RefundedAt.IsZero() {
			out = append(out, creditFor(next, snap))
			out[0].Refunded = snap.Refunded
		}
		if len(out) == 1 && found && sameInvoice(cur, next) {
			return nil, nil
		}
		changed = true
		return out, nil
	})
	return changed && err == nil, err
}

// invoiceOwner は請求書の相手を、契約の記録、契約のメタデータ、元の請求書、決済サービスの顧客の順に探す。無ければ空。
func (s *Service) invoiceOwner(ctx context.Context, snap InvoiceSnapshot) (orgID, payerID string, err error) {
	if snap.SubscriptionID != "" {
		sub, ok, err := s.Store.Subscription(ctx, SubscriptionID(snap.Provider, snap.SubscriptionID))
		if err != nil {
			return "", "", err
		}
		if ok && sub.PayerOrgID != "" {
			return sub.OrgID, sub.PayerOrgID, nil
		}
		orgID, payerID = metadataOwner(snap.Metadata)
		return orgID, payerID, nil
	}
	if snap.OriginalID != "" {
		inv, ok, err := s.Store.Invoice(ctx, InvoiceID(snap.Provider, snap.OriginalID))
		if err != nil || ok {
			return inv.OrgID, inv.PayerOrgID, err
		}
		if snap.Metadata == nil {
			return "", "", nil // 顧客が同じでも、元の請求書は billing と関係ないかもしれない
		}
	}
	if orgID, payerID = metadataOwner(snap.Metadata); orgID != "" { // クレジットの購入など、契約の無い請求書
		return orgID, payerID, nil
	}
	if snap.CustomerID != "" {
		o, ok, err := s.Store.FindRef(ctx, ExternalRef{System: snap.Provider, Kind: "customer", ID: snap.CustomerID})
		if err != nil {
			return "", "", err
		}
		if ok && o.Type == OwnerCustomer {
			return "", o.ID, nil
		}
	}
	return "", "", nil
}

func metadataOwner(m map[string]string) (orgID, payerID string) {
	orgID = m[MetaOrgID]
	if payerID = m[MetaPayerOrgID]; payerID == "" {
		payerID = orgID
	}
	return orgID, payerID
}

func newInvoice(snap InvoiceSnapshot, id, orgID, payerID string) Invoice {
	inv := Invoice{ID: id, Provider: snap.Provider, ProviderID: snap.ProviderID, Kind: snap.Kind, OrgID: orgID, PayerOrgID: payerID,
		Number: snap.Number, Status: snap.Status, Currency: snap.Currency, Total: snap.Total, Taxes: snap.Taxes,
		IssuedAt: snap.IssuedAt.UTC(), OccurredAt: snap.OccurredAt.UTC()}
	if snap.OriginalID != "" {
		inv.OriginalID = InvoiceID(snap.Provider, snap.OriginalID)
	}
	if snap.SubscriptionID != "" {
		inv.SubscriptionID = SubscriptionID(snap.Provider, snap.SubscriptionID)
	}
	if !snap.PaidAt.IsZero() {
		t := snap.PaidAt.UTC()
		inv.PaidAt = &t
	}
	for _, t := range snap.Taxes {
		inv.Tax += t.Amount
	}
	return inv
}

// creditFor は billing が発行した請求書 inv の、まだ書類にしていない返金の書類を作る。発行者と税率は元の請求書に合わせる。
// 続けて 2 回返金され、1 回目のイベントを取りこぼしていると、2 回分を 1 つの書類にまとめる（合計は合う）。
func creditFor(inv Invoice, snap InvoiceSnapshot) Invoice {
	c := inv
	// 返金の合計は増えるだけなので、同じ返金を何度受けても同じ ID になる
	c.ProviderID = fmt.Sprintf("%s:refund:%d", inv.ProviderID, snap.Refunded)
	c.ID = InvoiceID(inv.Provider, c.ProviderID)
	c.Kind, c.OriginalID, c.Status = InvoiceCredit, inv.ID, InvoiceIssued
	c.Description = "" // 元の請求書のものを使う
	c.Number, c.Refunded, c.PaidAt = "", 0, nil
	c.Total = snap.Refunded - inv.Refunded
	c.IssuedAt, c.OccurredAt = snap.RefundedAt.UTC(), snap.OccurredAt.UTC()
	c.Taxes, c.Tax = nil, 0
	if len(inv.Taxes) > 0 {
		c.setTax(inv.Taxes[0].RateBps, inv.TaxRounding)
	}
	return c
}

// sameInvoice は、反映した時刻のほかが同じかを返す。
func sameInvoice(a, b Invoice) bool {
	a.OccurredAt, b.OccurredAt = time.Time{}, time.Time{}
	if len(a.Taxes) == 0 {
		a.Taxes = nil
	}
	if len(b.Taxes) == 0 {
		b.Taxes = nil
	}
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && string(x) == string(y)
}

// planName はプランの名前（設定に無ければ ID）を返す。
func (s *Service) planName(planID string) string {
	if c, ok := s.Catalog.(interface{ PlanName(string) (string, bool) }); ok {
		if n, ok := c.PlanName(planID); ok {
			return n
		}
	}
	return planID
}

// ownerCache は、1 回の突き合わせの間、同じ契約を何度も聞かないようにする。
type ownerCache struct {
	r    InvoiceOwnerReader
	seen map[string]owner
}

type owner struct {
	id   string
	meta map[string]string
	err  error
}

func (c *ownerCache) InvoiceOwner(ctx context.Context, snap InvoiceSnapshot) (string, map[string]string, error) {
	key := snap.SubscriptionID + " " + snap.OriginalID
	o, ok := c.seen[key]
	if !ok {
		o.id, o.meta, o.err = c.r.InvoiceOwner(ctx, snap)
		c.seen[key] = o
	}
	return o.id, o.meta, o.err
}

// ReconcileInvoices は決済サービス p の請求書の一覧で、取りこぼした請求書と返金を記録に足す。
// Issuer が無くても、発行済みの請求書の返金には書類が要るので読む。
func (s *Service) ReconcileInvoices(ctx context.Context, p InvoiceLister) (ReconcileReport, error) {
	var rep ReconcileReport
	var owners any
	if r, ok := p.(InvoiceOwnerReader); ok {
		owners = &ownerCache{r: r, seen: map[string]owner{}}
	}
	start := s.listedAt()
	err := p.ListInvoices(ctx, start, func(snap InvoiceSnapshot, err error) {
		if err != nil {
			rep.fail(p.Name(), err)
			return
		}
		snap.Provider, snap.OccurredAt = p.Name(), start
		id := InvoiceID(snap.Provider, snap.ProviderID)
		rep.Checked++
		changed, err := s.ApplyInvoiceFrom(ctx, owners, snap)
		if err == nil && snap.Unissued && snap.Refunded > 0 {
			var more bool
			more, err = s.catchUpRefunds(ctx, p, snap)
			changed = changed || more
		}
		if err != nil {
			rep.fail(id, err)
		} else if changed {
			rep.Fixed++
		}
	})
	return rep, err
}

// catchUpRefunds は、一覧にある返金の合計に書類が追い付いていないとき、返金の経過を読んで書類を足す。
// 返金の日付は書類に要るので、分からないときは作らずに誤りを返す（人が見る）。
func (s *Service) catchUpRefunds(ctx context.Context, p InvoiceLister, snap InvoiceSnapshot) (bool, error) {
	id := InvoiceID(snap.Provider, snap.ProviderID)
	inv, ok, err := s.Store.Invoice(ctx, id)
	if err != nil || !ok || inv.Refunded >= snap.Refunded {
		return false, err
	}
	changed := false
	if h, ok := p.(RefundHistorian); ok {
		history, err := h.RefundHistory(ctx, snap.ProviderID)
		if err != nil {
			return false, err
		}
		for _, r := range history {
			c, err := s.ApplyInvoice(ctx, r) // 請求書は記録にあるので、相手は分かっている
			if err != nil {
				return changed, err
			}
			changed = changed || c
		}
	}
	if inv, _, err = s.Store.Invoice(ctx, id); err != nil {
		return changed, err
	}
	if inv.Refunded < snap.Refunded {
		return changed, fmt.Errorf("billing: refunds add up to %d but only %d have a dated record; no credit note was issued for the rest",
			snap.Refunded, inv.Refunded)
	}
	return changed, nil
}
