// Package payjp は PAY.JP（API v1）のアダプタ。Webhook のトークンを確かめ、定期課金（Subscription）のイベントを
// スナップショットに変える。
//
// PAY.JP の定期課金には数量が無いので、シート数は契約のメタデータ seats から読む（無ければ 0）。
// 解約（canceled）した契約は期間の終わりまで使え、終わりは billing の Tick が処理する。
// 削除した定期課金は一覧に出なくなるので、突き合わせでは billing の Missing に出る。
package payjp

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/imohiyoko/billing"
)

// Name はこのアダプタの名前。
const Name = "payjp"

// MetaSeats はシート数を書く契約のメタデータのキー。
const MetaSeats = "seats"

// MetaMachineSeats は追加のサービスアカウントの枠の数を書く契約のメタデータのキー。PAY.JP の定期課金は品目を 1 つしか
// 持てないので、枠の料金はプランの金額に含め、数はここに書く。
const MetaMachineSeats = "machine_seats"

// Provider は billing.Provider を満たす。
type Provider struct {
	// WebhookToken は管理画面に出る Webhook のトークン（whook_...）。PAY.JP は署名をしないので、このトークンを比べる。
	WebhookToken string

	// SecretKey は API の秘密鍵（sk_...）。突き合わせで定期課金の一覧を読むときだけ使う。
	SecretKey string
	APIBase   string // 空なら DefaultAPIBase
	Client    *http.Client
}

func (p *Provider) Name() string { return Name }

func (p *Provider) Capabilities() billing.Capabilities {
	return billing.Capabilities{Retry: true}
}

type event struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Created int64           `json:"created"`
	Data    json.RawMessage `json:"data"`
}

type subscription struct {
	ID               string            `json:"id"`
	Customer         string            `json:"customer"`
	Status           string            `json:"status"`
	CurrentPeriodEnd int64             `json:"current_period_end"`
	Metadata         map[string]string `json:"metadata"`
	Plan             struct {
		ID string `json:"id"`
	} `json:"plan"`
}

// ParseWebhook は billing.Provider を満たす。
func (p *Provider) ParseWebhook(h http.Header, body []byte) ([]billing.Snapshot, error) {
	got := h.Get("X-Payjp-Webhook-Token")
	if p.WebhookToken == "" || subtle.ConstantTimeCompare([]byte(got), []byte(p.WebhookToken)) != 1 {
		return nil, fmt.Errorf("%w: X-Payjp-Webhook-Token mismatch", billing.ErrUnauthenticated)
	}
	var ev event
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, fmt.Errorf("payjp: event: %w", err)
	}
	if !strings.HasPrefix(ev.Type, "subscription.") {
		return nil, nil
	}
	var sub subscription
	if err := json.Unmarshal(ev.Data, &sub); err != nil {
		return nil, fmt.Errorf("payjp: subscription: %w", err)
	}
	snap, err := sub.snapshot(ev.Type == "subscription.deleted")
	if err != nil {
		return nil, err
	}
	snap.EventID = ev.ID
	snap.OccurredAt = time.Unix(ev.Created, 0).UTC()
	return []billing.Snapshot{snap}, nil
}

// snapshot は定期課金のオブジェクトをスナップショットに変える。EventID と OccurredAt は埋めない。
func (sub subscription) snapshot(deleted bool) (billing.Snapshot, error) {
	var state billing.SubState
	switch {
	case deleted:
		state = billing.SubEnded
	case sub.Status == "active" || sub.Status == "trial":
		state = billing.SubActive
	case sub.Status == "paused":
		// 課金に失敗すると paused になり、自動では戻らない
		state = billing.SubUnpaid
	case sub.Status == "canceled":
		state = billing.SubCanceling
	default:
		return billing.Snapshot{}, fmt.Errorf("payjp: unknown subscription status %q", sub.Status)
	}
	seats, err := metaCount(sub.ID, sub.Metadata, MetaSeats)
	if err != nil {
		return billing.Snapshot{}, err
	}
	machine, err := metaCount(sub.ID, sub.Metadata, MetaMachineSeats)
	if err != nil {
		return billing.Snapshot{}, err
	}
	snap := billing.Snapshot{
		Provider:       Name,
		SubscriptionID: sub.ID,
		CustomerID:     sub.Customer,
		PriceID:        sub.Plan.ID,
		Quantity:       seats,
		MachineSeats:   machine,
		State:          state,
		Metadata:       sub.Metadata,
	}
	if sub.CurrentPeriodEnd > 0 {
		snap.PeriodEnd = time.Unix(sub.CurrentPeriodEnd, 0).UTC()
	}
	return snap, nil
}

// metaCount は契約のメタデータ key の数（無ければ 0）を読む。
func metaCount(subID string, meta map[string]string, key string) (int, error) {
	v, ok := meta[key]
	if !ok {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("payjp: subscription %s: metadata %s %q is not a non-negative integer", subID, key, v)
	}
	return n, nil
}
