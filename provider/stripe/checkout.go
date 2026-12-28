package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/imohiyoko/billing"
)

// DefaultAPIBase は Stripe の API の URL。
const DefaultAPIBase = "https://api.stripe.com"

func (p *Provider) post(ctx context.Context, path string, form url.Values) (map[string]any, error) {
	b, err := p.call(ctx, http.MethodPost, path, form)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("stripe: response: %w", err)
	}
	return out, nil
}

// call は API を呼び、2xx の応答の本文を返す。GET では form をクエリにする。
func (p *Provider) call(ctx context.Context, method, path string, form url.Values) ([]byte, error) {
	if p.SecretKey == "" {
		return nil, fmt.Errorf("%w: stripe secret key is not set", billing.ErrUnsupported)
	}
	base := p.APIBase
	if base == "" {
		base = DefaultAPIBase
	}
	u := strings.TrimRight(base, "/") + path
	var body io.Reader
	if method == http.MethodGet {
		if len(form) > 0 {
			u += "?" + form.Encode()
		}
	} else {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.SecretKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	c := p.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(b))
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
			msg = e.Error.Message
		}
		return nil, &apiError{status: resp.StatusCode, msg: msg}
	}
	return b, nil
}

// apiError は Stripe が返した誤り。
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return fmt.Sprintf("stripe: HTTP %d: %s", e.status, e.msg) }

func urlOf(out map[string]any) (string, error) {
	u, _ := out["url"].(string)
	if u == "" {
		return "", fmt.Errorf("stripe: response has no url")
	}
	return u, nil
}

// checkoutForm は、契約とクレジットの購入に共通の決済画面の設定を作る。
func (p *Provider) checkoutForm(mode, customerID, successURL, cancelURL, clientReference string, tax bool) url.Values {
	f := url.Values{}
	f.Set("mode", mode)
	f.Set("success_url", successURL)
	f.Set("cancel_url", cancelURL)
	if clientReference != "" {
		f.Set("client_reference_id", clientReference)
	}
	tax = tax && p.AutomaticTax
	if tax {
		f.Set("automatic_tax[enabled]", "true")
	}
	if p.CollectTaxID {
		f.Set("tax_id_collection[enabled]", "true")
	}
	if customerID != "" {
		f.Set("customer", customerID)
		// すでにいる顧客では、決済画面で入れた住所と会社名を顧客に書き戻す。住所は税の計算に、会社名は請求書の宛名に使われる
		if tax || p.CollectTaxID {
			f.Set("customer_update[address]", "auto")
		}
		if p.CollectTaxID {
			f.Set("customer_update[name]", "auto")
		}
	}
	return f
}

// openCheckout は決済画面を作り、その URL を返す。
func (p *Provider) openCheckout(ctx context.Context, f url.Values) (string, error) {
	out, err := p.post(ctx, "/v1/checkout/sessions", f)
	if err != nil {
		return "", err
	}
	return urlOf(out)
}

// CreateCheckout は billing.CheckoutProvider を満たす（Checkout Session、mode=subscription）。
func (p *Provider) CreateCheckout(ctx context.Context, req billing.ProviderCheckout) (string, error) {
	f := p.checkoutForm("subscription", req.CustomerID, req.SuccessURL, req.CancelURL, req.ClientReference, true)
	f.Set("line_items[0][price]", req.PriceID)
	f.Set("line_items[0][quantity]", strconv.Itoa(req.Quantity))
	if req.MachineQuantity > 0 {
		f.Set("line_items[1][price]", req.MachinePriceID)
		f.Set("line_items[1][quantity]", strconv.Itoa(req.MachineQuantity))
	}
	if req.UsagePriceID != "" {
		n := 1
		if req.MachineQuantity > 0 {
			n = 2
		}
		f.Set("line_items["+strconv.Itoa(n)+"][price]", req.UsagePriceID) // 従量の品目には数量を付けない
	}
	for i, id := range p.TaxRates {
		f.Set("subscription_data[default_tax_rates]["+strconv.Itoa(i)+"]", id)
	}
	for k, v := range req.Metadata {
		// 契約（subscription）に書くと、契約のイベントに載って戻ってくる
		f.Set("subscription_data[metadata]["+k+"]", v)
	}
	return p.openCheckout(ctx, f)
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
