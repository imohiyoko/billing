package payjp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/imohiyoko/billing"
)

// DefaultAPIBase は PAY.JP の API の URL。
const DefaultAPIBase = "https://api.pay.jp"

// get は API の path を読む（秘密鍵が要る）。
func (p *Provider) get(ctx context.Context, path string, q url.Values) ([]byte, error) {
	if p.SecretKey == "" {
		return nil, fmt.Errorf("%w: payjp secret key is not set", billing.ErrUnsupported)
	}
	base := p.APIBase
	if base == "" {
		base = DefaultAPIBase
	}
	c := p.Client
	if c == nil {
		c = http.DefaultClient
	}
	u := strings.TrimRight(base, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(p.SecretKey, "")
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: payjp: GET %s", billing.ErrNotFound, path)
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("payjp: GET %s: HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return b, nil
}

// each は一覧 path を最後まで読み、1 件ずつ fn に渡す。
func (p *Provider) each(ctx context.Context, path string, q url.Values, fn func(json.RawMessage) error) error {
	q = maps.Clone(q)
	q.Set("limit", "100")
	for offset := 0; ; {
		q.Set("offset", strconv.Itoa(offset))
		b, err := p.get(ctx, path, q)
		if err != nil {
			return err
		}
		var page struct {
			Data    []json.RawMessage `json:"data"`
			HasMore bool              `json:"has_more"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return fmt.Errorf("payjp: GET %s: %w", path, err)
		}
		for _, raw := range page.Data {
			if err := fn(raw); err != nil {
				return fmt.Errorf("payjp: GET %s: %w", path, err)
			}
		}
		if !page.HasMore || len(page.Data) == 0 {
			return nil
		}
		offset += len(page.Data)
	}
}

// ListSubscriptions は billing.SubscriptionLister を満たす。削除していない定期課金を全部読む（秘密鍵が要る）。
func (p *Provider) ListSubscriptions(ctx context.Context, fn func(billing.Snapshot, error)) error {
	return p.each(ctx, "/v1/subscriptions", url.Values{}, func(raw json.RawMessage) error {
		var sub subscription
		if err := json.Unmarshal(raw, &sub); err != nil {
			return err
		}
		fn(sub.snapshot(false))
		return nil
	})
}
