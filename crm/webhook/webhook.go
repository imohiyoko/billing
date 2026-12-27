// Package webhook は契約の出来事を、署名付きの JSON で自前の CRM に送る営業側のアダプタ。
//
// 本文の例:
//
//	{"id":"stripe:evt_1:1","type":"subscription.started","occurred_at":"2026-12-27T00:00:00Z",
//	 "subscription":"stripe:sub_1","org_id":"org_1","payer_org_id":"org_1","plan_id":"pro","seats":5,
//	 "customer_refs":[{"system":"crm","kind":"account","id":"a1"},{"system":"stripe","kind":"customer","id":"cus_1"}],
//	 "subscription_refs":[{"system":"crm","kind":"deal","id":"d1"}]}
//
// 署名（Billing-Signature）と重複の扱いは、利用権の汎用 Webhook（sink/webhook）と同じ。
package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/imohiyoko/billing"
	sinkwebhook "github.com/imohiyoko/billing/sink/webhook"
)

// CRM は billing.CRM を満たす。
type CRM struct {
	URL    string
	Secret string
	Client *http.Client
	Now    func() time.Time
}

// Ref は外部の ID。
type Ref struct {
	System string `json:"system"`
	Kind   string `json:"kind"`
	ID     string `json:"id"`
}

// Payload は送る本文。
type Payload struct {
	ID               string    `json:"id"`
	Type             string    `json:"type"`
	OccurredAt       time.Time `json:"occurred_at"`
	Subscription     string    `json:"subscription"`
	OrgID            string    `json:"org_id"`
	PayerOrgID       string    `json:"payer_org_id,omitempty"`
	PlanID           string    `json:"plan_id"`
	Seats            int       `json:"seats,omitempty"`
	MachineSeats     int       `json:"machine_seats"` // 買い足したサービスアカウントの枠の数（0 も送る）
	CustomerRefs     []Ref     `json:"customer_refs"`
	SubscriptionRefs []Ref     `json:"subscription_refs"`
}

func refs(in []billing.ExternalRef) []Ref {
	out := make([]Ref, len(in))
	for i, r := range in {
		out[i] = Ref(r)
	}
	return out
}

// Notify は billing.CRM を満たす。
func (c *CRM) Notify(ctx context.Context, ev billing.CRMEvent) error {
	body, err := json.Marshal(Payload{
		ID: ev.ID, Type: string(ev.Type), OccurredAt: ev.OccurredAt.UTC(), Subscription: ev.Subscription,
		OrgID: ev.OrgID, PayerOrgID: ev.PayerOrgID, PlanID: ev.PlanID, Seats: ev.Seats, MachineSeats: ev.MachineSeats,
		CustomerRefs: refs(ev.CustomerRefs), SubscriptionRefs: refs(ev.SubscriptionRefs),
	})
	if err != nil {
		return billing.Permanent(err)
	}
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return billing.Permanent(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Billing-Signature", sinkwebhook.Sign(c.Secret, now, body))
	req.Header.Set("Idempotency-Key", ev.ID)
	client := c.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	switch {
	case resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		return fmt.Errorf("crm webhook: HTTP %d", resp.StatusCode)
	default:
		return billing.Permanent(fmt.Errorf("crm webhook: HTTP %d", resp.StatusCode))
	}
}
