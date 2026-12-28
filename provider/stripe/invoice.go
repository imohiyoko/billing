package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/imohiyoko/billing"
)

// invoiceWindow は突き合わせで読む請求書の新しさ。支払いの再試行と Webhook の再送が終わるまでを十分に覆う。
const invoiceWindow = 60 * 24 * time.Hour

type tax struct {
	Amount        int64  `json:"amount"`
	TaxableAmount int64  `json:"taxable_amount"`
	TaxBehavior   string `json:"tax_behavior"`
	Details       struct {
		TaxRate string `json:"tax_rate"`
	} `json:"tax_rate_details"`

	// 2025-03-31 より前の API バージョンの形
	Inclusive bool   `json:"inclusive"`
	TaxRate   string `json:"tax_rate"`
}

func taxLines(lists ...[]tax) []billing.TaxLine {
	var out []billing.TaxLine
	for _, l := range lists {
		for _, t := range l {
			out = append(out, billing.TaxLine{RateID: t.Details.TaxRate + t.TaxRate, Taxable: t.TaxableAmount, Amount: t.Amount,
				Inclusive: t.Inclusive || t.TaxBehavior == "inclusive"})
		}
	}
	return out
}

type subscriptionDetails struct {
	Subscription string            `json:"subscription"`
	Metadata     map[string]string `json:"metadata"`
}

type invoice struct {
	ID          string            `json:"id"`
	Number      string            `json:"number"`
	Status      string            `json:"status"`
	Currency    string            `json:"currency"`
	Customer    string            `json:"customer"`
	Metadata    map[string]string `json:"metadata"`
	Total       int64             `json:"total"`
	TotalTaxes  []tax             `json:"total_taxes"`
	Created     int64             `json:"created"`
	EffectiveAt int64             `json:"effective_at"`
	Transitions struct {
		FinalizedAt int64 `json:"finalized_at"`
		PaidAt      int64 `json:"paid_at"`
	} `json:"status_transitions"`
	Parent struct {
		Subscription subscriptionDetails `json:"subscription_details"`
	} `json:"parent"`
	// 2025-03-31 より前の API バージョンの形
	TotalTaxAmounts     []tax               `json:"total_tax_amounts"`
	Subscription        string              `json:"subscription"`
	SubscriptionDetails subscriptionDetails `json:"subscription_details"`
}

type creditNote struct {
	ID          string `json:"id"`
	Number      string `json:"number"`
	Status      string `json:"status"`
	Currency    string `json:"currency"`
	Customer    string `json:"customer"`
	Invoice     string `json:"invoice"`
	Total       int64  `json:"total"`
	TotalTaxes  []tax  `json:"total_taxes"`
	Created     int64  `json:"created"`
	EffectiveAt int64  `json:"effective_at"`

	TaxAmounts []tax `json:"tax_amounts"` // 2025-03-31 より前の API バージョンの形
}

func firstNonZero(ts ...int64) time.Time {
	for _, t := range ts {
		if t > 0 {
			return time.Unix(t, 0).UTC()
		}
	}
	return time.Time{}
}

// subscription は請求書の契約を返す。契約の無い請求書（クレジットの購入など）では、請求書そのもののメタデータを使う。
// メタデータは請求書にいつも載るので、無いのは「読めない」ではなく「空」。
func (in invoice) subscription() subscriptionDetails {
	sub := in.Parent.Subscription
	if sub.Subscription == "" {
		sub = in.SubscriptionDetails
		sub.Subscription = in.Subscription
	}
	if sub.Subscription == "" {
		sub.Metadata = in.Metadata
	}
	if sub.Metadata == nil {
		sub.Metadata = map[string]string{}
	}
	return sub
}

// snapshot は請求書をスナップショットに変える。確定していない下書きは ok = false。
func (in invoice) snapshot() (snap billing.InvoiceSnapshot, ok bool, err error) {
	if in.ID == "" || in.Status == "" || in.Status == "draft" {
		return snap, false, nil
	}
	status := billing.InvoiceStatus(in.Status)
	switch status {
	case billing.InvoiceOpen, billing.InvoicePaid, billing.InvoiceVoid, billing.InvoiceUncollectible:
	default:
		return snap, false, fmt.Errorf("stripe: invoice %s has unknown status %q", in.ID, in.Status)
	}
	sub := in.subscription()
	return billing.InvoiceSnapshot{Provider: Name, ProviderID: in.ID, Kind: billing.InvoiceBill, SubscriptionID: sub.Subscription,
		CustomerID: in.Customer, Metadata: sub.Metadata, Number: in.Number, Status: status, Currency: in.Currency, Total: in.Total,
		Taxes:    taxLines(in.TotalTaxes, in.TotalTaxAmounts),
		IssuedAt: firstNonZero(in.EffectiveAt, in.Transitions.FinalizedAt, in.Created), PaidAt: firstNonZero(in.Transitions.PaidAt)}, true, nil
}

func (cn creditNote) snapshot() (billing.InvoiceSnapshot, error) {
	status := billing.InvoiceStatus(cn.Status)
	if status != billing.InvoiceIssued && status != billing.InvoiceVoid {
		return billing.InvoiceSnapshot{}, fmt.Errorf("stripe: credit note %s has unknown status %q", cn.ID, cn.Status)
	}
	return billing.InvoiceSnapshot{Provider: Name, ProviderID: cn.ID, Kind: billing.InvoiceCredit, OriginalID: cn.Invoice,
		CustomerID: cn.Customer, Number: cn.Number, Status: status, Currency: cn.Currency, Total: cn.Total,
		Taxes: taxLines(cn.TotalTaxes, cn.TaxAmounts), IssuedAt: firstNonZero(cn.EffectiveAt, cn.Created)}, nil
}

// ParseInvoiceWebhook は billing.InvoiceProvider を満たす。invoice.* と credit_note.* を読む。
func (p *Provider) ParseInvoiceWebhook(h http.Header, body []byte) ([]billing.InvoiceSnapshot, error) {
	if err := p.Verify(h.Get("Stripe-Signature"), body); err != nil {
		return nil, err
	}
	var ev event
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, fmt.Errorf("stripe: event: %w", err)
	}
	var snap billing.InvoiceSnapshot
	switch {
	case strings.HasPrefix(ev.Type, "invoice."):
		var in invoice
		if err := json.Unmarshal(ev.Data.Object, &in); err != nil {
			return nil, fmt.Errorf("stripe: invoice: %w", err)
		}
		var ok bool
		var err error
		if snap, ok, err = in.snapshot(); err != nil || !ok {
			return nil, err
		}
	case strings.HasPrefix(ev.Type, "credit_note."):
		var cn creditNote
		err := json.Unmarshal(ev.Data.Object, &cn)
		if err == nil {
			snap, err = cn.snapshot()
		}
		if err != nil {
			return nil, fmt.Errorf("stripe: credit note: %w", err)
		}
	default:
		return nil, nil
	}
	snap.OccurredAt = time.Unix(ev.Created, 0).UTC()
	return []billing.InvoiceSnapshot{snap}, nil
}

// ListInvoices は billing.InvoiceLister を満たす。返金の書類は元の請求書から相手を決めるので、請求書を先に読む。
func (p *Provider) ListInvoices(ctx context.Context, now time.Time, fn func(billing.InvoiceSnapshot, error)) error {
	q := url.Values{"created[gte]": {strconv.FormatInt(now.Add(-invoiceWindow).Unix(), 10)}}
	err := p.each(ctx, "/v1/invoices", q, func(raw json.RawMessage) error {
		var in invoice
		if err := json.Unmarshal(raw, &in); err != nil {
			return err
		}
		if snap, ok, err := in.snapshot(); ok || err != nil {
			fn(snap, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return p.each(ctx, "/v1/credit_notes", q, func(raw json.RawMessage) error {
		var cn creditNote
		if err := json.Unmarshal(raw, &cn); err != nil {
			return err
		}
		fn(cn.snapshot())
		return nil
	})
}

// InvoiceOwner は billing.InvoiceOwnerReader を満たす。クレジットノートには契約が載っていないので、元の請求書を読む。
func (p *Provider) InvoiceOwner(ctx context.Context, snap billing.InvoiceSnapshot) (string, map[string]string, error) {
	id := snap.ProviderID
	if snap.Kind == billing.InvoiceCredit {
		id = snap.OriginalID
	}
	b, err := p.call(ctx, http.MethodGet, "/v1/invoices/"+url.PathEscape(id), nil)
	if err != nil {
		return "", nil, err
	}
	var in invoice
	if err := json.Unmarshal(b, &in); err != nil {
		return "", nil, fmt.Errorf("stripe: invoice %s: %w", id, err)
	}
	sub := in.subscription()
	return sub.Subscription, sub.Metadata, nil
}

// InvoiceURL は billing.InvoiceLinker を満たす。PDF の URL を返す（期限があるので毎回読む）。
func (p *Provider) InvoiceURL(ctx context.Context, kind billing.InvoiceKind, providerID string) (string, error) {
	path := "/v1/invoices/"
	if kind == billing.InvoiceCredit {
		path = "/v1/credit_notes/"
	}
	b, err := p.call(ctx, http.MethodGet, path+url.PathEscape(providerID), nil)
	if err != nil {
		return "", err
	}
	var out struct {
		InvoicePDF string `json:"invoice_pdf"`
		PDF        string `json:"pdf"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return "", fmt.Errorf("stripe: %s: %w", providerID, err)
	}
	if u := out.InvoicePDF + out.PDF; u != "" {
		return u, nil
	}
	return "", fmt.Errorf("stripe: %s has no pdf", providerID)
}
