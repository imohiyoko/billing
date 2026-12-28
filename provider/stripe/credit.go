package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/imohiyoko/billing"
)

// CreateCreditCheckout は billing.CreditCheckoutProvider を満たす（Checkout Session、mode=payment）。支払いの後に請求書も作る。
func (p *Provider) CreateCreditCheckout(ctx context.Context, req billing.ProviderCreditCheckout) (string, error) {
	f := p.checkoutForm("payment", req.CustomerID, req.SuccessURL, req.CancelURL, req.ClientReference, !req.Untaxed)
	f.Set("line_items[0][price]", req.PriceID)
	f.Set("line_items[0][quantity]", strconv.Itoa(req.Quantity))
	if !req.Untaxed {
		for i, id := range p.TaxRates {
			f.Set("line_items[0][tax_rates]["+strconv.Itoa(i)+"]", id)
		}
	}
	if req.Coupon != "" {
		f.Set("discounts[0][coupon]", req.Coupon)
	}
	f.Set("invoice_creation[enabled]", "true")
	for k, v := range req.Metadata {
		f.Set("metadata["+k+"]", v)
		if k == billing.MetaOrgID || k == billing.MetaPayerOrgID {
			f.Set("invoice_creation[invoice_data][metadata]["+k+"]", v) // 請求書の相手を見分ける
		}
	}
	return p.openCheckout(ctx, f)
}

// session は決済画面。PaymentIntent は、イベントでは ID、突き合わせの一覧では中身（expand）になる。
type session struct {
	ID            string            `json:"id"`
	Mode          string            `json:"mode"`
	PaymentStatus string            `json:"payment_status"`
	Customer      string            `json:"customer"`
	AmountTotal   int64             `json:"amount_total"`
	Currency      string            `json:"currency"`
	Created       int64             `json:"created"`
	Metadata      map[string]string `json:"metadata"`
	PaymentIntent json.RawMessage   `json:"payment_intent"`
}

type charge struct {
	PaymentIntent  string `json:"payment_intent"`
	Amount         int64  `json:"amount"`
	AmountRefunded int64  `json:"amount_refunded"`
}

// credit は決済画面をクレジットの支払いに変える。クレジットでないものと、まだ支払いが済んでいないものは ok = false。
func (s session) credit(paidAt int64) (snap billing.CreditSnapshot, ok bool, err error) {
	if s.Mode != "payment" || s.Metadata[billing.MetaCreditUnits] == "" || s.PaymentStatus != "paid" && s.PaymentStatus != "no_payment_required" {
		return snap, false, nil
	}
	snap = billing.CreditSnapshot{Provider: Name, PaymentID: s.ID, Purchase: &billing.CreditPurchase{At: time.Unix(paidAt, 0).UTC(),
		CustomerID: s.Customer, Amount: s.AmountTotal, Currency: s.Currency, Metadata: s.Metadata}}
	if len(s.PaymentIntent) == 0 || string(s.PaymentIntent) == "null" {
		if s.AmountTotal > 0 {
			return snap, false, fmt.Errorf("stripe: checkout session %s has no payment intent", s.ID)
		}
		return snap, true, nil // 全額の割引。支払いが無いので、決済画面の ID を使う
	}
	if json.Unmarshal(s.PaymentIntent, &snap.PaymentID) == nil {
		return snap, true, nil
	}
	var pi struct {
		ID     string  `json:"id"`
		Charge *charge `json:"latest_charge"`
	}
	if err := json.Unmarshal(s.PaymentIntent, &pi); err != nil || pi.ID == "" {
		return snap, false, fmt.Errorf("stripe: checkout session %s: unreadable payment intent: %v", s.ID, err)
	}
	snap.PaymentID = pi.ID
	if pi.Charge != nil {
		snap.Refund = &billing.CreditRefund{Refunded: pi.Charge.AmountRefunded, Total: pi.Charge.Amount}
	}
	return snap, true, nil
}

// ParseCreditWebhook は billing.CreditProvider を満たす。支払いは checkout.session.completed と、後から支払いが済む方法の
// checkout.session.async_payment_succeeded、返金は charge.refunded を読む。
func (p *Provider) ParseCreditWebhook(h http.Header, body []byte) ([]billing.CreditSnapshot, error) {
	if err := p.Verify(h.Get("Stripe-Signature"), body); err != nil {
		return nil, err
	}
	var ev event
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, fmt.Errorf("stripe: event: %w", err)
	}
	var snap billing.CreditSnapshot
	switch ev.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded":
		var s session
		if err := json.Unmarshal(ev.Data.Object, &s); err != nil {
			return nil, fmt.Errorf("stripe: checkout session: %w", err)
		}
		var ok bool
		var err error
		if snap, ok, err = s.credit(ev.Created); err != nil || !ok {
			return nil, err
		}
	case "charge.refunded":
		var c charge
		if err := json.Unmarshal(ev.Data.Object, &c); err != nil {
			return nil, fmt.Errorf("stripe: charge: %w", err)
		}
		if c.PaymentIntent == "" {
			return nil, nil
		}
		snap = billing.CreditSnapshot{Provider: Name, PaymentID: c.PaymentIntent,
			Refund: &billing.CreditRefund{Refunded: c.AmountRefunded, Total: c.Amount}}
	default:
		return nil, nil
	}
	snap.OccurredAt = time.Unix(ev.Created, 0).UTC()
	return []billing.CreditSnapshot{snap}, nil
}

// ListCredits は billing.CreditLister を満たす。
func (p *Provider) ListCredits(ctx context.Context, now time.Time, fn func(billing.CreditSnapshot, error)) error {
	q := url.Values{"status": {"complete"}, "expand[]": {"data.payment_intent.latest_charge"},
		"created[gte]": {strconv.FormatInt(now.Add(-invoiceWindow).Unix(), 10)}}
	return p.each(ctx, "/v1/checkout/sessions", q, func(raw json.RawMessage) error {
		var s session
		if err := json.Unmarshal(raw, &s); err != nil {
			return err
		}
		if snap, ok, err := s.credit(s.Created); ok || err != nil {
			fn(snap, err)
		}
		return nil
	})
}
