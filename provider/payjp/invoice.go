package payjp

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/imohiyoko/billing"
)

// chargeWindow は突き合わせで読む支払いの新しさ。PAY.JP で返金できるのは支払いから 180 日まで。
const chargeWindow = 181 * 24 * time.Hour

type charge struct {
	ID             string `json:"id"`
	Amount         int64  `json:"amount"`
	AmountRefunded int64  `json:"amount_refunded"`
	Currency       string `json:"currency"`
	Customer       string `json:"customer"`
	Subscription   string `json:"subscription"`
	Paid           bool   `json:"paid"`
	Captured       bool   `json:"captured"`
	CapturedAt     int64  `json:"captured_at"`
	Created        int64  `json:"created"`
}

// snapshot は支払いをスナップショットに変える。定期課金でない支払いと、済んでいない支払いは ok = false。
func (c charge) snapshot() (snap billing.InvoiceSnapshot, ok bool) {
	if c.Subscription == "" || !c.Paid || !c.Captured {
		return snap, false
	}
	at := c.CapturedAt
	if at == 0 {
		at = c.Created
	}
	paid := time.Unix(at, 0).UTC()
	return billing.InvoiceSnapshot{Provider: Name, ProviderID: c.ID, Kind: billing.InvoiceBill, SubscriptionID: c.Subscription,
		CustomerID: c.Customer, Status: billing.InvoicePaid, Currency: c.Currency, Total: c.Amount, IssuedAt: paid, PaidAt: paid,
		Unissued: true, Refunded: c.AmountRefunded}, true
}

func (ev event) charge() (snap billing.InvoiceSnapshot, ok bool, err error) {
	var c charge
	if err := json.Unmarshal(ev.Data, &c); err != nil {
		return snap, false, fmt.Errorf("payjp: charge: %w", err)
	}
	if snap, ok = c.snapshot(); !ok {
		return snap, false, nil
	}
	snap.OccurredAt = time.Unix(ev.Created, 0).UTC()
	if ev.Type == "charge.refunded" {
		snap.RefundedAt = snap.OccurredAt
	}
	return snap, true, nil
}

// ParseInvoiceWebhook は billing.InvoiceProvider を満たす。PAY.JP には請求書が無いので、定期課金の支払い（charge.*）を読む。
func (p *Provider) ParseInvoiceWebhook(h http.Header, body []byte) ([]billing.InvoiceSnapshot, error) {
	if err := p.verify(h); err != nil {
		return nil, err
	}
	var ev event
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, fmt.Errorf("payjp: event: %w", err)
	}
	if !strings.HasPrefix(ev.Type, "charge.") {
		return nil, nil
	}
	snap, ok, err := ev.charge()
	if err != nil || !ok {
		return nil, err
	}
	return []billing.InvoiceSnapshot{snap}, nil
}

func (p *Provider) verify(h http.Header) error {
	got := h.Get("X-Payjp-Webhook-Token")
	if p.WebhookToken == "" || subtle.ConstantTimeCompare([]byte(got), []byte(p.WebhookToken)) != 1 {
		return fmt.Errorf("%w: X-Payjp-Webhook-Token mismatch", billing.ErrUnauthenticated)
	}
	return nil
}

// ListInvoices は billing.InvoiceLister を満たす。請求書の番号が支払いの順になるように、古い順に渡す。
func (p *Provider) ListInvoices(ctx context.Context, now time.Time, fn func(billing.InvoiceSnapshot, error)) error {
	var snaps []billing.InvoiceSnapshot
	q := url.Values{"since": {strconv.FormatInt(now.Add(-chargeWindow).Unix(), 10)}}
	err := p.each(ctx, "/v1/charges", q, func(raw json.RawMessage) error {
		var c charge
		if err := json.Unmarshal(raw, &c); err != nil {
			return err
		}
		if snap, ok := c.snapshot(); ok {
			snaps = append(snaps, snap)
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.SortStableFunc(snaps, func(a, b billing.InvoiceSnapshot) int { return a.IssuedAt.Compare(b.IssuedAt) })
	for _, s := range snaps {
		fn(s, nil)
	}
	return nil
}

// InvoiceOwner は billing.InvoiceOwnerReader を満たす。支払いにはメタデータが載っていないので、定期課金を読む。
func (p *Provider) InvoiceOwner(ctx context.Context, snap billing.InvoiceSnapshot) (string, map[string]string, error) {
	b, err := p.get(ctx, "/v1/subscriptions/"+url.PathEscape(snap.SubscriptionID), nil)
	if errors.Is(err, billing.ErrNotFound) {
		// 消された定期課金。billing の契約なら記録にあるはずなので、関係ないものとして扱う
		return snap.SubscriptionID, map[string]string{}, nil
	}
	if err != nil {
		return "", nil, err
	}
	var sub struct {
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(b, &sub); err != nil {
		return "", nil, fmt.Errorf("payjp: subscription %s: %w", snap.SubscriptionID, err)
	}
	if sub.Metadata == nil {
		sub.Metadata = map[string]string{}
	}
	return snap.SubscriptionID, sub.Metadata, nil
}

// RefundHistory は billing.RefundHistorian を満たす。支払いには返金の日付が無いので、返金のイベントから読む。
func (p *Provider) RefundHistory(ctx context.Context, chargeID string) ([]billing.InvoiceSnapshot, error) {
	var out []billing.InvoiceSnapshot
	q := url.Values{"resource_id": {chargeID}, "type": {"charge.refunded"}}
	err := p.each(ctx, "/v1/events", q, func(raw json.RawMessage) error {
		var ev event
		if err := json.Unmarshal(raw, &ev); err != nil {
			return err
		}
		// 絞り込みが効かなかったときに、ほかの支払いや種類のイベントを混ぜない
		if ev.Type != "charge.refunded" {
			return nil
		}
		snap, ok, err := ev.charge()
		if ok && snap.ProviderID == chargeID {
			out = append(out, snap)
		}
		return err
	})
	slices.SortStableFunc(out, func(a, b billing.InvoiceSnapshot) int { return int(a.Refunded - b.Refunded) })
	return out, err
}
