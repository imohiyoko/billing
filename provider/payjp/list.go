package payjp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/imohiyoko/billing"
)

// DefaultAPIBase は PAY.JP の API の URL。
const DefaultAPIBase = "https://api.pay.jp"

// ListSubscriptions は billing.SubscriptionLister を満たす。削除していない定期課金を全部読む（秘密鍵が要る）。
func (p *Provider) ListSubscriptions(ctx context.Context, fn func(billing.Snapshot, error)) error {
	if p.SecretKey == "" {
		return fmt.Errorf("%w: payjp secret key is not set", billing.ErrUnsupported)
	}
	base := p.APIBase
	if base == "" {
		base = DefaultAPIBase
	}
	c := p.Client
	if c == nil {
		c = http.DefaultClient
	}
	for offset := 0; ; {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			strings.TrimRight(base, "/")+"/v1/subscriptions?limit=100&offset="+strconv.Itoa(offset), nil)
		if err != nil {
			return err
		}
		req.SetBasicAuth(p.SecretKey, "")
		resp, err := c.Do(req)
		if err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode >= 300 {
			return fmt.Errorf("payjp: list subscriptions: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
		}
		var page struct {
			Data    []subscription `json:"data"`
			HasMore bool           `json:"has_more"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return fmt.Errorf("payjp: list subscriptions: %w", err)
		}
		for _, sub := range page.Data {
			fn(sub.snapshot(false))
		}
		if !page.HasMore || len(page.Data) == 0 {
			return nil
		}
		offset += len(page.Data)
	}
}
