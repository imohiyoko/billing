package billing

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Rounding は税額の 1 円未満の端数の扱い。
type Rounding string

const (
	RoundFloor  Rounding = "floor" // 切り捨て
	RoundCeil   Rounding = "ceil"  // 切り上げ
	RoundHalfUp Rounding = "round" // 四捨五入
)

// Issuer は billing が発行する請求書の発行者と税の設定。日本円の支払いだけを扱う。
//
// 請求書は適格請求書（インボイス）の記載事項に合わせる。税額は、受け取った税込みの額から割り戻し、端数処理は
// 1 つの書類につき税率ごとに 1 回だけ行う（1 つの支払いの税率は 1 つ）。
type Issuer struct {
	Name string
	// RegistrationNumber は適格請求書発行事業者の登録番号（T と 13 桁）。空なら適格請求書とは書かない。
	RegistrationNumber string
	TaxRateBps         int // 消費税率（0.01% 単位。10% は 1000）。0 なら税を書かない（免税事業者）
	Rounding           Rounding
	// Since より前の支払いには発行しない。登録番号や税率が有効になった日にする（それより前の支払いに書くと誤りになる）。
	Since time.Time
}

var registrationNumber = regexp.MustCompile(`^T[0-9]{13}$`)

// Validate は設定の誤りを返す。
func (i *Issuer) Validate() error {
	switch {
	case strings.TrimSpace(i.Name) == "":
		return fmt.Errorf("billing: issuer name is required")
	case i.Since.IsZero():
		return fmt.Errorf("billing: issuer start date is required")
	case i.RegistrationNumber != "" && !registrationNumber.MatchString(i.RegistrationNumber):
		return fmt.Errorf("billing: issuer registration number must be T followed by 13 digits")
	case i.TaxRateBps < 0 || i.TaxRateBps >= 10000:
		return fmt.Errorf("billing: issuer tax rate is out of range")
	case i.RegistrationNumber != "" && i.TaxRateBps == 0:
		return fmt.Errorf("billing: an issuer with a registration number needs a tax rate")
	}
	switch i.Rounding {
	case RoundFloor, RoundCeil, RoundHalfUp:
		return nil
	}
	return fmt.Errorf("billing: unknown tax rounding %q", i.Rounding)
}

// ParsePercent は "10" や "7.8" を 0.01% 単位の税率に変える。
func ParsePercent(s string) (int, error) {
	whole, frac, _ := strings.Cut(s, ".")
	if len(frac) > 2 {
		return 0, fmt.Errorf("billing: tax rate %q has more than two decimals", s)
	}
	n, err := strconv.ParseUint(whole+(frac + "00")[:2], 10, 16)
	if err != nil || whole == "" || n >= 10000 {
		return 0, fmt.Errorf("billing: tax rate %q is not a percentage", s)
	}
	return int(n), nil
}

// FormatPercent は 0.01% 単位の税率を "10" や "7.8" にする。
func FormatPercent(bps int) string {
	return strconv.FormatFloat(float64(bps)/100, 'f', -1, 64)
}

// includedTax は税込みの額 total に含まれる税額。
func includedTax(total int64, bps int, r Rounding) int64 {
	num, den := total*int64(bps), int64(10000+bps)
	switch r {
	case RoundCeil:
		return (num + den - 1) / den
	case RoundHalfUp:
		return (num*2 + den) / (den * 2)
	}
	return num / den
}

func (inv *Invoice) setTax(bps int, r Rounding) {
	inv.TaxRounding = r
	inv.Tax = includedTax(inv.Total, bps, r)
	inv.Taxes = []TaxLine{{RateBps: bps, Taxable: inv.Total - inv.Tax, Amount: inv.Tax, Inclusive: true}}
}

func (i *Issuer) issue(inv *Invoice) error {
	if inv.Currency != "jpy" {
		return fmt.Errorf("%w: issuing an invoice in %q", ErrUnsupported, inv.Currency)
	}
	inv.SelfIssued = true
	inv.IssuerName, inv.RegistrationNumber = i.Name, i.RegistrationNumber
	if i.TaxRateBps > 0 {
		inv.setTax(i.TaxRateBps, i.Rounding)
	}
	return nil
}

// InvoiceDocument は請求書の書類。決済サービスが出したものは URL、billing が発行したものは HTML。
type InvoiceDocument struct {
	URL  string
	HTML string
}

// jst は書類の日付に使う時刻帯。
var jst = time.FixedZone("JST", 9*60*60)

//go:embed invoice.html
var invoiceHTML string

var invoiceTemplate = template.Must(template.New("invoice").Funcs(template.FuncMap{
	"date":    func(t time.Time) string { return t.In(jst).Format("2006年1月2日") },
	"yen":     formatYen,
	"percent": FormatPercent,
	"add":     func(a, b int64) int64 { return a + b },
}).Parse(invoiceHTML))

func formatYen(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s + "円"
}

// ErrNoDescription は、支払いのときのプランが分からず、取引の内容を書けない。呼ぶ側が内容を渡せば書類にできる。
var ErrNoDescription = errors.New("billing: the plan at the time of the payment is unknown; pass a description")

// describe は billing が発行した請求書の取引の内容を決める。呼ぶ側が渡した内容があれば、それを記録して以後も使う。
// 無ければ、支払いのときのプランの名前にする。プランの変更のイベントは支払いより後に届くことがあるので、こちらは記録しない。
func (s *Service) describe(ctx context.Context, inv Invoice, given string) (Invoice, error) {
	if given = strings.TrimSpace(given); given != "" && given != inv.Description {
		err := s.Store.UpdateInvoice(ctx, inv.ID, func(cur Invoice, found bool) ([]Invoice, error) {
			if !found {
				return nil, fmt.Errorf("%w: invoice %s", ErrNotFound, inv.ID)
			}
			cur.Description = given
			inv = cur
			return []Invoice{cur}, nil
		})
		return inv, err
	}
	if inv.Description != "" {
		return inv, nil
	}
	sub, _, err := s.Store.Subscription(ctx, inv.SubscriptionID)
	if err != nil {
		return inv, err
	}
	planID, ok := sub.PlanAt(inv.IssuedAt)
	if !ok {
		return inv, fmt.Errorf("%w (invoice %s)", ErrNoDescription, inv.ID)
	}
	inv.Description = s.planName(planID)
	return inv, nil
}

// InvoiceDocument は請求書 id の書類を返す。billing が発行した書類には宛名 recipient が要る
// （billing は名前を持たないので、呼ぶ側が渡す。記録もしない）。description は取引の内容で、空なら支払いのときのプランの名前にする。
func (s *Service) InvoiceDocument(ctx context.Context, providers map[string]Provider, id, recipient, description string) (InvoiceDocument, error) {
	inv, ok, err := s.Store.Invoice(ctx, id)
	if err != nil {
		return InvoiceDocument{}, err
	}
	if !ok {
		return InvoiceDocument{}, fmt.Errorf("%w: invoice %s", ErrNotFound, id)
	}
	if !inv.SelfIssued {
		p, ok := providers[inv.Provider].(InvoiceLinker)
		if !ok {
			return InvoiceDocument{}, fmt.Errorf("%w: invoice documents from %s", ErrUnsupported, inv.Provider)
		}
		u, err := p.InvoiceURL(ctx, inv.Kind, inv.ProviderID)
		return InvoiceDocument{URL: u}, err
	}
	recipient = strings.TrimSpace(recipient)
	if recipient == "" {
		return InvoiceDocument{}, fmt.Errorf("%w: recipient is required for an invoice issued by billing", ErrInvalid)
	}
	bill := inv // 取引の内容は元の請求書が持つ
	if inv.Kind == InvoiceCredit {
		if bill, ok, err = s.Store.Invoice(ctx, inv.OriginalID); err != nil {
			return InvoiceDocument{}, err
		} else if !ok {
			return InvoiceDocument{}, fmt.Errorf("billing: original invoice %s of %s is missing", inv.OriginalID, id)
		}
	}
	if bill, err = s.describe(ctx, bill, description); err != nil {
		return InvoiceDocument{}, err
	}
	inv.Description = bill.Description
	data := struct {
		Invoice
		Recipient string
		Credit    bool
		Original  Invoice
	}{Invoice: inv, Recipient: recipient, Credit: inv.Kind == InvoiceCredit, Original: bill}
	var b strings.Builder
	if err := invoiceTemplate.Execute(&b, data); err != nil {
		return InvoiceDocument{}, err
	}
	return InvoiceDocument{HTML: b.String()}, nil
}
