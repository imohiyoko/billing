package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/imohiyoko/billing"
)

// DefaultAPIBase は Stripe の API の URL。
const DefaultAPIBase = "https://api.stripe.com"

func (p *Provider) post(ctx context.Context, path string, form url.Values) (map[string]any, error) {
	if p.SecretKey == "" {
		return nil, fmt.Errorf("%w: stripe secret key is not set", billing.ErrUnsupported)
	}
	base := p.APIBase
	if base == "" {
		base = DefaultAPIBase
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.SecretKey)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c := p.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(b))
		if e, ok := out["error"].(map[string]any); ok {
			if m, ok := e["message"].(string); ok {
				msg = m
			}
		}
		return nil, fmt.Errorf("stripe: HTTP %d: %s", resp.StatusCode, msg)
	}
	return out, nil
}

func urlOf(out map[string]any) (string, error) {
	u, _ := out["url"].(string)
	if u == "" {
		return "", fmt.Errorf("stripe: response has no url")
	}
	return u, nil
}

// CreateCheckout は billing.CheckoutProvider を満たす（Checkout Session、mode=subscription）。
func (p *Provider) CreateCheckout(ctx context.Context, req billing.ProviderCheckout) (string, error) {
	f := url.Values{}
	f.Set("mode", "subscription")
	f.Set("line_items[0][price]", req.PriceID)
	f.Set("line_items[0][quantity]", strconv.Itoa(req.Quantity))
	f.Set("success_url", req.SuccessURL)
	f.Set("cancel_url", req.CancelURL)
	if req.ClientReference != "" {
		f.Set("client_reference_id", req.ClientReference)
	}
	if req.CustomerID != "" {
		f.Set("customer", req.CustomerID)
	}
	keys := make([]string, 0, len(req.Metadata))
	for k := range req.Metadata {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		// 契約（subscription）に書くと、契約のイベントに載って戻ってくる
		f.Set("subscription_data[metadata]["+k+"]", req.Metadata[k])
	}
	out, err := p.post(ctx, "/v1/checkout/sessions", f)
	if err != nil {
		return "", err
	}
	return urlOf(out)
}

// CreatePortal は billing.CheckoutProvider を満たす（Customer Portal）。
func (p *Provider) CreatePortal(ctx context.Context, customerID, returnURL string) (string, error) {
	f := url.Values{}
	f.Set("customer", customerID)
	f.Set("return_url", returnURL)
	out, err := p.post(ctx, "/v1/billing_portal/sessions", f)
	if err != nil {
		return "", err
	}
	return urlOf(out)
}
