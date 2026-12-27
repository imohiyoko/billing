// Package stripe は Stripe のアダプタ。Webhook の署名を確かめ、契約（Subscription）のイベントをスナップショットに変える。
// 秘密鍵があれば、決済画面（Checkout Session）と顧客ポータルも作れる。
//
// SDK は使わず、標準ライブラリだけで書く。契約の品目（items）は 1 つだけを前提にする。
package stripe

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/imohiyoko/billing"
)

// Name はこのアダプタの名前。
const Name = "stripe"

// Provider は billing.Provider を満たす。
type Provider struct {
	// WebhookSecret は Webhook のエンドポイントの署名シークレット（whsec_...）。
	WebhookSecret string
	// Tolerance は署名の時刻のずれの許容。0 なら 5 分。
	Tolerance time.Duration
	Now       func() time.Time

	// SecretKey は API の秘密鍵（sk_... か、権限を絞った rk_...）。決済画面と顧客ポータルを作るときだけ使う。
	SecretKey string
	APIBase   string // 空なら DefaultAPIBase
	Client    *http.Client
}

func (p *Provider) Name() string { return Name }

func (p *Provider) Capabilities() billing.Capabilities {
	return billing.Capabilities{Quantity: true, Proration: true, Retry: true, Invoices: true, Tax: true}
}

func (p *Provider) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Verify は Stripe-Signature ヘッダーを確かめる（https://docs.stripe.com/webhooks#verify-manually）。
func (p *Provider) Verify(header string, body []byte) error {
	if p.WebhookSecret == "" {
		return fmt.Errorf("%w: webhook secret is not set", billing.ErrUnauthenticated)
	}
	var ts string
	var sigs []string
	for part := range strings.SplitSeq(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(sigs) == 0 {
		return fmt.Errorf("%w: malformed Stripe-Signature", billing.ErrUnauthenticated)
	}
	tol := p.Tolerance
	if tol == 0 {
		tol = 5 * time.Minute
	}
	if d := p.now().Sub(time.Unix(sec, 0)); d > tol || d < -tol {
		return fmt.Errorf("%w: timestamp outside tolerance", billing.ErrUnauthenticated)
	}
	mac := hmac.New(sha256.New, []byte(p.WebhookSecret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	want := mac.Sum(nil)
	for _, s := range sigs {
		got, err := hex.DecodeString(s)
		if err == nil && hmac.Equal(got, want) {
			return nil
		}
	}
	return fmt.Errorf("%w: signature mismatch", billing.ErrUnauthenticated)
}

type event struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Created int64  `json:"created"`
	Data    struct {
		Object json.RawMessage `json:"object"`
	} `json:"data"`
}

type subscription struct {
	ID               string            `json:"id"`
	Customer         string            `json:"customer"`
	Status           string            `json:"status"`
	CurrentPeriodEnd int64             `json:"current_period_end"` // 2025-03-31 より前の API バージョン
	Metadata         map[string]string `json:"metadata"`
	Items            struct {
		Data []struct {
			Quantity         int   `json:"quantity"`
			CurrentPeriodEnd int64 `json:"current_period_end"`
			Price            struct {
				ID string `json:"id"`
			} `json:"price"`
		} `json:"data"`
	} `json:"items"`
}

// ParseWebhook は billing.Provider を満たす。
func (p *Provider) ParseWebhook(h http.Header, body []byte) ([]billing.Snapshot, error) {
	if err := p.Verify(h.Get("Stripe-Signature"), body); err != nil {
		return nil, err
	}
	var ev event
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, fmt.Errorf("stripe: event: %w", err)
	}
	if !strings.HasPrefix(ev.Type, "customer.subscription.") {
		return nil, nil
	}
	var sub subscription
	if err := json.Unmarshal(ev.Data.Object, &sub); err != nil {
		return nil, fmt.Errorf("stripe: subscription: %w", err)
	}
	snap, err := sub.snapshot()
	if err != nil {
		return nil, err
	}
	if ev.Type == "customer.subscription.deleted" {
		snap.State = billing.SubEnded
	}
	snap.EventID = ev.ID
	snap.OccurredAt = time.Unix(ev.Created, 0).UTC()
	return []billing.Snapshot{snap}, nil
}

// snapshot は契約のオブジェクトをスナップショットに変える。EventID と OccurredAt は埋めない。
func (sub subscription) snapshot() (billing.Snapshot, error) {
	if len(sub.Items.Data) != 1 {
		return billing.Snapshot{}, fmt.Errorf("stripe: subscription %s has %d items; exactly one is supported", sub.ID, len(sub.Items.Data))
	}
	item := sub.Items.Data[0]
	end := item.CurrentPeriodEnd
	if end == 0 {
		end = sub.CurrentPeriodEnd
	}
	state, err := mapState(sub.Status)
	if err != nil {
		return billing.Snapshot{}, err
	}
	snap := billing.Snapshot{
		Provider:       Name,
		SubscriptionID: sub.ID,
		CustomerID:     sub.Customer,
		PriceID:        item.Price.ID,
		Quantity:       item.Quantity,
		State:          state,
		Metadata:       sub.Metadata,
	}
	if end > 0 {
		snap.PeriodEnd = time.Unix(end, 0).UTC()
	}
	return snap, nil
}

var errUnknownStatus = errors.New("stripe: unknown subscription status")

// mapState は Stripe の契約の状態を billing の状態に変える。
// 解約の予約（cancel_at_period_end）は期間の終わりまで active のままで、終わりに deleted が届くので、ここでは見ない。
func mapState(status string) (billing.SubState, error) {
	switch status {
	case "active", "trialing":
		return billing.SubActive, nil
	case "past_due":
		// 再試行の途中。Stripe の設定で、再試行が尽きたら unpaid か canceled に移る
		return billing.SubActive, nil
	case "unpaid", "paused":
		return billing.SubUnpaid, nil
	case "canceled", "incomplete_expired":
		return billing.SubEnded, nil
	case "incomplete":
		return billing.SubPending, nil
	}
	return "", fmt.Errorf("%w: %q", errUnknownStatus, status)
}
