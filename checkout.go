package billing

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// CheckoutProvider は決済画面と顧客ポータルを作れる決済サービス。Provider に加えて実装する。
type CheckoutProvider interface {
	Provider
	// CreateCheckout は契約を始める決済画面を作り、その URL を返す。
	CreateCheckout(ctx context.Context, req ProviderCheckout) (string, error)
	// CreatePortal は顧客が支払い方法や契約を変える画面を作り、その URL を返す。
	CreatePortal(ctx context.Context, customerID, returnURL string) (string, error)
}

// ProviderCheckout は決済サービスに渡す決済画面の中身。
type ProviderCheckout struct {
	PriceID  string
	Quantity int
	// MachinePriceID と MachineQuantity は追加のサービスアカウントの枠の品目。MachineQuantity が 0 なら品目を足さない
	MachinePriceID  string
	MachineQuantity int
	UsagePriceID    string // 従量の品目の価格。空なら品目を足さない
	CustomerID      string // 決済サービスの顧客 ID。分かっていれば同じ顧客で作る
	SuccessURL      string
	CancelURL       string
	// Metadata は契約に書く値（org_id、payer_org_id、外部の ID）。Webhook で戻ってくる
	Metadata map[string]string
	// ClientReference は決済画面に付ける参照（負担する相手）
	ClientReference string
}

// CheckoutRequest は購入の入り口への依頼。
type CheckoutRequest struct {
	Provider         string
	PlanID           string
	Quantity         int
	MachineSeats     int          // 買い足すサービスアカウントの枠の数（無料枠は iam のプランが持つ）。0 なら足さない
	Usage            UsageBilling // 使った分の払い方。省くと、プランに従量の価格があれば後払い
	OrgID            string
	PayerOrgID       string // 省略すると OrgID
	SuccessURL       string
	CancelURL        string
	CustomerRefs     []ExternalRef // 営業側の取引先など
	SubscriptionRefs []ExternalRef // 営業側の商談など
}

// PriceCatalog は Catalog の逆引き（プランから決済サービスの価格）もできる。
type PriceCatalog interface {
	Catalog
	Price(provider, planID string) (string, bool)
}

// MachinePriceCatalog はプランのサービスアカウントの枠の価格も逆引きできる。
type MachinePriceCatalog interface {
	MachinePrice(provider, planID string) (string, bool)
}

var (
	// ErrInvalid は依頼の中身が足りない・おかしい。
	ErrInvalid = errors.New("billing: invalid request")
	// ErrUnsupported は決済サービスがその操作に対応していない。
	ErrUnsupported = errors.New("billing: not supported by the payment provider")
	// ErrNotFound は顧客がまだいない。
	ErrNotFound = errors.New("billing: not found")
)

// maxMetaKey は Stripe のメタデータのキーの長さの上限。ほかの決済サービスもこれに合わせる。
const maxMetaKey = 40

// Checkout は決済画面を作り、その URL を返す。
func (s *Service) Checkout(ctx context.Context, providers map[string]Provider, req CheckoutRequest) (string, error) {
	p, ok := providers[req.Provider].(CheckoutProvider)
	if !ok {
		if _, known := providers[req.Provider]; known {
			return "", fmt.Errorf("%w: checkout with %s", ErrUnsupported, req.Provider)
		}
		return "", fmt.Errorf("%w: unknown provider %q", ErrInvalid, req.Provider)
	}
	if req.OrgID == "" || req.PlanID == "" || req.SuccessURL == "" || req.CancelURL == "" || req.Quantity < 0 ||
		req.MachineSeats < 0 {
		return "", fmt.Errorf("%w: org_id, plan_id, success_url and cancel_url are required", ErrInvalid)
	}
	cat, ok := s.Catalog.(PriceCatalog)
	if !ok {
		return "", fmt.Errorf("%w: catalog cannot look up prices", ErrUnsupported)
	}
	price, ok := cat.Price(req.Provider, req.PlanID)
	if !ok {
		return "", fmt.Errorf("%w: plan %q has no single price for %s", ErrInvalid, req.PlanID, req.Provider)
	}
	machinePrice := ""
	if req.MachineSeats > 0 {
		mc, ok := s.Catalog.(MachinePriceCatalog)
		if ok {
			machinePrice, ok = mc.MachinePrice(req.Provider, req.PlanID)
		}
		if !ok {
			return "", fmt.Errorf("%w: plan %q has no single service account price for %s", ErrInvalid, req.PlanID, req.Provider)
		}
	}
	payer := req.PayerOrgID
	if payer == "" {
		payer = req.OrgID
	}
	meta := map[string]string{MetaOrgID: req.OrgID, MetaPayerOrgID: payer}
	add := func(prefix string, refs []ExternalRef) error {
		for _, r := range refs {
			if r.System == "" || r.Kind == "" || r.ID == "" {
				return fmt.Errorf("%w: external refs need system, kind and id", ErrInvalid)
			}
			k := prefix + r.System + "." + r.Kind
			if len(k) > maxMetaKey {
				return fmt.Errorf("%w: %q is longer than %d characters", ErrInvalid, k, maxMetaKey)
			}
			meta[k] = r.ID
		}
		return nil
	}
	if err := add(MetaCustomerRef, req.CustomerRefs); err != nil {
		return "", err
	}
	if err := add(MetaSubscriptionRef, req.SubscriptionRefs); err != nil {
		return "", err
	}
	customerID, err := s.providerCustomer(ctx, req.Provider, payer)
	if err != nil {
		return "", err
	}
	usagePrice, err := s.usagePrice(ctx, req, customerID)
	if err != nil {
		return "", err
	}
	qty := req.Quantity
	if qty == 0 {
		qty = 1
	}
	return p.CreateCheckout(ctx, ProviderCheckout{PriceID: price, Quantity: qty, MachinePriceID: machinePrice,
		MachineQuantity: req.MachineSeats, UsagePriceID: usagePrice, CustomerID: customerID,
		SuccessURL: req.SuccessURL, CancelURL: req.CancelURL, Metadata: meta, ClientReference: payer})
}

// usagePrice は契約に付ける従量の価格を返す（付けないなら空）。同じ顧客に同じメーターの使える契約がもうあれば、使った分が
// 両方の契約に請求されるので断る。
func (s *Service) usagePrice(ctx context.Context, req CheckoutRequest, customerID string) (string, error) {
	switch req.Usage {
	case "", UsagePostpaid:
	case UsagePrepaid:
		return "", nil
	default:
		return "", fmt.Errorf("%w: usage must be %s or %s", ErrInvalid, UsagePostpaid, UsagePrepaid)
	}
	price, meter, err := "", "", ErrNoUsagePrice
	if mc, ok := s.Catalog.(MeterCatalog); ok {
		price, meter, err = mc.UsagePrice(req.Provider, req.PlanID)
	}
	if errors.Is(err, ErrNoUsagePrice) && req.Usage == "" {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if customerID != "" {
		n, err := s.liveOnMeter(ctx, req.Provider, customerID, meter)
		if err != nil {
			return "", err
		}
		if n > 0 {
			return "", fmt.Errorf("%w: the payer already has a subscription on meter %q", ErrInvalid, meter)
		}
	}
	return price, nil
}

// Portal は負担する相手 payerOrgID の顧客ポータルを作り、その URL を返す。
func (s *Service) Portal(ctx context.Context, providers map[string]Provider, provider, payerOrgID, returnURL string) (string, error) {
	p, ok := providers[provider].(CheckoutProvider)
	if !ok {
		if _, known := providers[provider]; known {
			return "", fmt.Errorf("%w: portal with %s", ErrUnsupported, provider)
		}
		return "", fmt.Errorf("%w: unknown provider %q", ErrInvalid, provider)
	}
	if payerOrgID == "" || returnURL == "" {
		return "", fmt.Errorf("%w: org_id and return_url are required", ErrInvalid)
	}
	customerID, err := s.providerCustomer(ctx, provider, payerOrgID)
	if err != nil {
		return "", err
	}
	if customerID == "" {
		return "", fmt.Errorf("%w: %s has no %s customer yet", ErrNotFound, payerOrgID, provider)
	}
	return p.CreatePortal(ctx, customerID, returnURL)
}

// providerCustomer は負担する相手の、決済サービスの顧客 ID を返す（まだ無ければ空）。
func (s *Service) providerCustomer(ctx context.Context, provider, payerOrgID string) (string, error) {
	c, ok, err := s.Store.Customer(ctx, payerOrgID)
	if err != nil || !ok {
		return "", err
	}
	i := slices.IndexFunc(c.Refs, func(r ExternalRef) bool { return r.System == provider && r.Kind == "customer" })
	if i < 0 {
		return "", nil
	}
	return c.Refs[i].ID, nil
}
