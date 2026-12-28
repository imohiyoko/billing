package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"

	"github.com/imohiyoko/billing"
)

// each は一覧 path を最後まで読み、1 件ずつ fn に渡す（秘密鍵が要る）。
func (p *Provider) each(ctx context.Context, path string, q url.Values, fn func(json.RawMessage) error) error {
	q = maps.Clone(q)
	q.Set("limit", "100")
	for {
		b, err := p.call(ctx, http.MethodGet, path, q)
		if err != nil {
			return err
		}
		var page struct {
			Data    []json.RawMessage `json:"data"`
			HasMore bool              `json:"has_more"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return fmt.Errorf("stripe: GET %s: %w", path, err)
		}
		var last struct {
			ID string `json:"id"`
		}
		for _, raw := range page.Data {
			err := json.Unmarshal(raw, &last)
			if err == nil {
				err = fn(raw)
			}
			if err != nil {
				return fmt.Errorf("stripe: GET %s: %w", path, err)
			}
		}
		if !page.HasMore || len(page.Data) == 0 {
			return nil
		}
		q.Set("starting_after", last.ID)
	}
}

// ListSubscriptions は billing.SubscriptionLister を満たす。終えた契約も含めて全部読む（秘密鍵が要る）。
func (p *Provider) ListSubscriptions(ctx context.Context, fn func(billing.Snapshot, error)) error {
	return p.each(ctx, "/v1/subscriptions", url.Values{"status": {"all"}}, func(raw json.RawMessage) error {
		var sub subscription
		if err := json.Unmarshal(raw, &sub); err != nil {
			return err
		}
		fn(sub.snapshot())
		return nil
	})
}
