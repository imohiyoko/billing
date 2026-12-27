package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/imohiyoko/billing"
)

// ListSubscriptions は billing.SubscriptionLister を満たす。終えた契約も含めて全部読む（秘密鍵が要る）。
func (p *Provider) ListSubscriptions(ctx context.Context, fn func(billing.Snapshot, error)) error {
	after := ""
	for {
		q := url.Values{"status": {"all"}, "limit": {"100"}}
		if after != "" {
			q.Set("starting_after", after)
		}
		b, err := p.call(ctx, http.MethodGet, "/v1/subscriptions", q)
		if err != nil {
			return err
		}
		var page struct {
			Data    []subscription `json:"data"`
			HasMore bool           `json:"has_more"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return fmt.Errorf("stripe: list subscriptions: %w", err)
		}
		for _, sub := range page.Data {
			fn(sub.snapshot())
		}
		if !page.HasMore || len(page.Data) == 0 {
			return nil
		}
		after = page.Data[len(page.Data)-1].ID
	}
}
