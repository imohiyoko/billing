package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/imohiyoko/billing"
)

// メーターの名前（event_name）は 100 文字まで、送る値は payload の value と stripe_customer_id（メーターの既定のキー）。
const (
	payloadCustomer = "stripe_customer_id"
	payloadValue    = "value"
)

// meterTTL は、確かめたメーターの設定を使い回す長さ。
const meterTTL = 10 * time.Minute

// Meters は使用量を Stripe のメーターに送る。billing.MeterReporter を満たす。
type Meters struct {
	Provider *Provider // SecretKey が要る

	// 確かめたメーターを覚える
	mu sync.Mutex
	at time.Time
	m  map[string]error // event_name -> 使えない理由（使えるなら nil）
}

type meter struct {
	EventName       string `json:"event_name"`
	EventTimeWindow string `json:"event_time_window"`
	Aggregation     struct {
		Formula string `json:"formula"`
	} `json:"default_aggregation"`
	CustomerMapping struct {
		Key string `json:"event_payload_key"`
	} `json:"customer_mapping"`
	ValueSettings struct {
		Key string `json:"event_payload_key"`
	} `json:"value_settings"`
}

// usable はメーターの設定が、送る報告を正しく足し上げるものかを確かめる。
func (m meter) usable() error {
	switch {
	case m.Aggregation.Formula != "sum":
		return fmt.Errorf("stripe: meter %q aggregates by %q; it must be sum", m.EventName, m.Aggregation.Formula)
	case m.EventTimeWindow != "":
		// 事前集計のメーターは、同じ時間の前の報告を上書きする
		return fmt.Errorf("stripe: meter %q is pre-aggregated by %s; it must take raw events", m.EventName, m.EventTimeWindow)
	case m.CustomerMapping.Key != payloadCustomer || m.ValueSettings.Key != payloadValue:
		return fmt.Errorf("stripe: meter %q must use the default payload keys", m.EventName)
	}
	return nil
}

// checkMeter はメーターがあって正しく設定されているかを確かめる。Stripe は、メーターが無い報告も成功として受け取り、
// 後から黙って捨てる（イベントでだけ知らせる）ので、送る前に確かめる。
func (c *Meters) checkMeter(ctx context.Context, name string) error {
	p, now := c.Provider, time.Now
	if p.Now != nil {
		now = p.Now
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// 使えないメーターは、直したらすぐ使えるように早めに読み直す
	ttl := meterTTL
	if err, ok := c.m[name]; !ok || err != nil {
		ttl = time.Minute
	}
	if c.m == nil || now().Sub(c.at) > ttl {
		m := map[string]error{}
		err := p.each(ctx, "/v1/billing/meters", url.Values{"status": {"active"}}, func(raw json.RawMessage) error {
			var mt meter
			if err := json.Unmarshal(raw, &mt); err != nil {
				return err
			}
			m[mt.EventName] = mt.usable()
			return nil
		})
		if err != nil {
			return err
		}
		c.m, c.at = m, now()
	}
	err, ok := c.m[name]
	if !ok {
		return fmt.Errorf("stripe: no active meter %q", name)
	}
	return err
}

// Name は billing.MeterReporter を満たす。
func (c *Meters) Name() string { return Name }

// ReportMeter は billing.MeterReporter を満たす（Meter Event）。
func (c *Meters) ReportMeter(ctx context.Context, customerID string, r billing.MeterReport) error {
	if err := c.checkMeter(ctx, r.Meter); err != nil {
		return fmt.Errorf("%w: %w", billing.ErrNotDelivered, err)
	}
	// Idempotency-Key は使わない（5xx の応答も覚えられて、送り直しても同じ失敗が返るため）。重複は identifier で見分ける
	_, err := c.Provider.call(ctx, http.MethodPost, "/v1/billing/meter_events", url.Values{
		"event_name":                       {r.Meter},
		"identifier":                       {r.ID},
		"timestamp":                        {strconv.FormatInt(r.OccurredAt.Unix(), 10)},
		"payload[" + payloadCustomer + "]": {customerID},
		"payload[" + payloadValue + "]":    {strconv.FormatInt(r.Units, 10)},
	})
	var ae *apiError
	if !errors.As(err, &ae) {
		return err // 成功か、届いたか分からない通信の失敗
	}
	switch {
	case ae.status == http.StatusBadRequest && strings.Contains(ae.msg, "already exists with identifier"):
		return nil // 前の送信が届いていた（専用のコードは無く、文で見分ける）
	case ae.status == http.StatusUnauthorized || ae.status == http.StatusForbidden || ae.status == http.StatusConflict ||
		ae.status == http.StatusTooManyRequests:
		return fmt.Errorf("%w: %w", billing.ErrNotDelivered, err)
	case ae.status >= 400 && ae.status < 500:
		return billing.Permanent(err)
	}
	return err
}
