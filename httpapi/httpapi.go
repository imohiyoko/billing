// Package httpapi は billing の HTTP の入り口。決済サービスの Webhook を受け取り、購入の入り口の API を出す。
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/imohiyoko-go/audit"
	"github.com/imohiyoko/imohiyoko-go/usage"
)

// Options は Handler の設定。
type Options struct {
	// APIKey は購入の入り口の API（/v1/...）の固定の鍵。Authorization: Bearer で受け取り、すべての API を許す。
	APIKey string
	// Authenticators は固定の鍵のほかに Bearer のトークンを確かめるもの（iam のイントロスペクションなど）。順に試す。
	// APIKey も Authenticators も無ければ API を出さない。
	Authenticators []Authenticator
	Logger         *slog.Logger
	// Usage は購入の入り口の API の呼び出しを数える（無ければ数えない）。呼び出し元・操作・接続元ごとのまとめになる。
	// 操作の重要度は Sensitivity。
	Usage *usage.Counter
}

// API ごとに要るスコープ。トークンで呼ぶときに確かめる（固定の鍵はすべて許す）。
const (
	ScopeCheckout = "billing:checkout"
	ScopePortal   = "billing:portal"
	ScopeInvoices = "billing:invoices"
	// ScopeUsage は使用量を報告する（請求の額が動く）。サービスの側の呼び出し元にだけ許す
	ScopeUsage     = "billing:usage"
	ScopeUsageRead = "billing:usage.read"
)

// Caller は API の呼び出し元。
type Caller struct {
	ID     string   // サービスアカウントや連携先の ID（ログに出す）
	OrgID  string   // 呼び出し元が属する Org。空でなければ、その Org の契約だけを扱える
	Scopes []string // 許されたスコープ
	All    bool     // すべての API とすべての Org を許す（固定の鍵）
	// Type は呼び出し元の種類（audit.ActorUser か audit.ActorServiceAccount）。空ならサービスアカウント。
	Type string
	// ClientID はトークンの連携先（client_id）。呼び出しのまとめに使う。無ければ空。
	ClientID string
}

// subject は呼び出しのまとめや監査で使う主体。
func (c Caller) subject() audit.Subject {
	t := c.Type
	if t == "" {
		t = audit.ActorServiceAccount
	}
	return audit.Subject{Actor: audit.Actor{Type: t, ID: c.ID}, OrgID: c.OrgID}
}

func (c Caller) allows(scope string) bool {
	if c.All {
		return true
	}
	for _, s := range c.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// Authenticator は Bearer のトークンから呼び出し元を確かめる。
// トークンが受け付けられないときは ErrUnauthenticated を包んで返す。それ以外の失敗（認可サーバーの不調など）は 503 になる。
type Authenticator interface {
	Authenticate(ctx context.Context, token string) (Caller, error)
}

// ErrUnauthenticated はトークンが受け付けられない。
var ErrUnauthenticated = errors.New("httpapi: unauthenticated")

// StepUpError は、トークンは使えるが、ログインの強さが足りない。401 と Challenge（WWW-Authenticate。RFC 9470）を返し、
// 呼び出し元に強いログインのやり直しを促す。
type StepUpError struct{ Challenge string }

func (e *StepUpError) Error() string { return "httpapi: insufficient user authentication" }

// staticKey は固定の鍵の Authenticator。
type staticKey string

func (k staticKey) Authenticate(_ context.Context, token string) (Caller, error) {
	if subtle.ConstantTimeCompare([]byte(token), []byte(k)) != 1 {
		return Caller{}, ErrUnauthenticated
	}
	return Caller{ID: "api-key", All: true, Type: audit.ActorServiceAccount}, nil
}

// maxBody は Webhook の本文の上限。
const maxBody = 1 << 20

// Handler は POST /webhooks/{provider}、GET /healthz、購入の入り口・請求書・使用量・クレジットの API（/v1/...）を受ける。
func Handler(svc *billing.Service, providers []billing.Provider, opts Options) http.Handler {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	byName := map[string]billing.Provider{}
	for _, p := range providers {
		byName[p.Name()] = p
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /webhooks/{provider}", func(w http.ResponseWriter, r *http.Request) {
		p, ok := byName[r.PathValue("provider")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
			return
		}
		snaps, err := p.ParseWebhook(r.Header, body)
		if errors.Is(err, billing.ErrUnauthenticated) {
			logger.Warn("billing: rejected webhook", "provider", p.Name(), "err", err)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if err != nil {
			logger.Error("billing: could not parse webhook", "provider", p.Name(), "err", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		for _, s := range snaps {
			if err := svc.ApplyFrom(r.Context(), p, s); err != nil {
				// 決済サービスに再送させる（設定を直せば次の再送で通る）
				logger.Error("billing: could not apply webhook", "provider", p.Name(), "event", s.EventID, "err", err)
				http.Error(w, "could not apply", http.StatusInternalServerError)
				return
			}
		}
		if ip, ok := p.(billing.InvoiceProvider); ok {
			invs, err := ip.ParseInvoiceWebhook(r.Header, body)
			if err != nil {
				logger.Error("billing: could not parse invoice webhook", "provider", p.Name(), "err", err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			for _, s := range invs {
				if _, err := svc.ApplyInvoiceFrom(r.Context(), p, s); err != nil {
					logger.Error("billing: could not apply invoice webhook", "provider", p.Name(), "invoice", s.ProviderID, "err", err)
					http.Error(w, "could not apply", http.StatusInternalServerError)
					return
				}
			}
		}
		if cp, ok := p.(billing.CreditProvider); ok {
			credits, err := cp.ParseCreditWebhook(r.Header, body)
			if err != nil {
				logger.Error("billing: could not parse credit webhook", "provider", p.Name(), "err", err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			for _, s := range credits {
				if _, err := svc.ApplyCredit(r.Context(), s); err != nil {
					logger.Error("billing: could not apply credit webhook", "provider", p.Name(), "payment", s.PaymentID, "err", err)
					http.Error(w, "could not apply", http.StatusInternalServerError)
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	})
	var auths []Authenticator
	if opts.APIKey != "" {
		auths = append(auths, staticKey(opts.APIKey))
	}
	auths = append(auths, opts.Authenticators...)
	if len(auths) > 0 {
		api := &api{svc: svc, providers: byName, auths: auths, logger: logger, usage: opts.Usage}
		mux.HandleFunc("POST /v1/checkout", api.auth(ScopeCheckout, api.checkout))
		mux.HandleFunc("POST /v1/portal", api.auth(ScopePortal, api.portal))
		mux.HandleFunc("GET /v1/invoices", api.auth(ScopeInvoices, api.invoices))
		mux.HandleFunc("GET /v1/invoices/{id}", api.auth(ScopeInvoices, api.invoice))
		mux.HandleFunc("POST /v1/invoices/{id}/document", api.auth(ScopeInvoices, api.invoiceDocument))
		mux.HandleFunc("POST /v1/usage", api.auth(ScopeUsage, api.recordUsage))
		mux.HandleFunc("GET /v1/usage", api.auth(ScopeUsageRead, api.readUsage))
		mux.HandleFunc("POST /v1/credits/checkout", api.auth(ScopeCheckout, api.creditCheckout))
		mux.HandleFunc("GET /v1/credits", api.auth(ScopeUsageRead, api.readCredits))
	}
	return mux
}

type api struct {
	svc       *billing.Service
	providers map[string]billing.Provider
	auths     []Authenticator
	logger    *slog.Logger
	usage     *usage.Counter
}

// auth は呼び出し元を確かめてから next を呼ぶ。確かめた呼び出し元だけを数える（スコープが足りない 403 は失敗として数える）。
func (a *api) auth(scope string, next func(http.ResponseWriter, *http.Request, Caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token == "" {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing bearer token")
			return
		}
		var caller Caller
		var lastErr error
		var stepUp *StepUpError
		found := false
		for _, au := range a.auths {
			c, err := au.Authenticate(r.Context(), token)
			if err == nil {
				caller, found = c, true
				break
			}
			if e := (*StepUpError)(nil); errors.As(err, &e) {
				stepUp = e
				continue
			}
			if !errors.Is(err, ErrUnauthenticated) {
				lastErr = err
			}
		}
		switch {
		case !found && stepUp != nil:
			w.Header().Set("WWW-Authenticate", stepUp.Challenge)
			writeError(w, http.StatusUnauthorized, "insufficient_user_authentication", "a stronger authentication is required")
			return
		case !found && lastErr != nil:
			a.logger.Error("billing: could not authenticate the caller", "err", lastErr)
			writeError(w, http.StatusServiceUnavailable, "auth_unavailable", "could not verify the token")
			return
		case !found:
			writeError(w, http.StatusUnauthorized, "unauthorized", "the token was not accepted")
			return
		}
		var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !caller.allows(scope) {
				writeError(w, http.StatusForbidden, "insufficient_scope", "the token needs scope "+scope)
				return
			}
			next(w, r, caller)
		})
		if a.usage != nil {
			h = a.usage.Middleware(h, usage.HTTPOptions{ClientID: func(*http.Request) string { return caller.ClientID }})
		}
		h.ServeHTTP(w, r.WithContext(audit.WithSubject(r.Context(), caller.subject())))
	}
}

// forOrg は呼び出し元が Org の契約を扱えるかを確かめる。Org に属する呼び出し元は自分の Org だけを扱える。
// Org に属さないサービスアカウントは、ほかのサービスとしてすべての Org を扱える。人のトークンに org_id が無いときは、
// どの Org の人か分からないので断る。
func forOrg(w http.ResponseWriter, c Caller, orgIDs ...string) bool {
	if c.All || (c.OrgID == "" && c.Type != audit.ActorUser) {
		return true
	}
	if c.OrgID == "" {
		writeError(w, http.StatusForbidden, "org_required", "a user token needs an org_id")
		return false
	}
	for _, id := range orgIDs {
		if id != "" && id != c.OrgID {
			writeError(w, http.StatusForbidden, "forbidden_org", "the caller can only act for its own org")
			return false
		}
	}
	return true
}

type refJSON struct {
	System string `json:"system"`
	Kind   string `json:"kind"`
	ID     string `json:"id"`
}

func refs(in []refJSON) []billing.ExternalRef {
	out := make([]billing.ExternalRef, len(in))
	for i, r := range in {
		out[i] = billing.ExternalRef(r)
	}
	return out
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return false
	}
	return true
}

func (a *api) checkout(w http.ResponseWriter, r *http.Request, c Caller) {
	var in struct {
		Provider         string               `json:"provider"`
		PlanID           string               `json:"plan_id"`
		Quantity         int                  `json:"quantity"`
		MachineSeats     int                  `json:"machine_seats"`
		Usage            billing.UsageBilling `json:"usage"`
		OrgID            string               `json:"org_id"`
		PayerOrgID       string               `json:"payer_org_id"`
		SuccessURL       string               `json:"success_url"`
		CancelURL        string               `json:"cancel_url"`
		CustomerRefs     []refJSON            `json:"customer_refs"`
		SubscriptionRefs []refJSON            `json:"subscription_refs"`
	}
	if !decode(w, r, &in) || !forOrg(w, c, in.OrgID, in.PayerOrgID) {
		return
	}
	a.logger.Info("billing: checkout", "caller", c.ID, "org_id", in.OrgID, "plan_id", in.PlanID)
	u, err := a.svc.Checkout(r.Context(), a.providers, billing.CheckoutRequest{
		Provider: in.Provider, PlanID: in.PlanID, Quantity: in.Quantity, MachineSeats: in.MachineSeats, Usage: in.Usage, OrgID: in.OrgID, PayerOrgID: in.PayerOrgID,
		SuccessURL: in.SuccessURL, CancelURL: in.CancelURL,
		CustomerRefs: refs(in.CustomerRefs), SubscriptionRefs: refs(in.SubscriptionRefs),
	})
	a.reply(w, u, err)
}

func (a *api) portal(w http.ResponseWriter, r *http.Request, c Caller) {
	var in struct {
		Provider  string `json:"provider"`
		OrgID     string `json:"org_id"`
		ReturnURL string `json:"return_url"`
	}
	if !decode(w, r, &in) || !forOrg(w, c, in.OrgID) {
		return
	}
	a.logger.Info("billing: portal", "caller", c.ID, "org_id", in.OrgID)
	u, err := a.svc.Portal(r.Context(), a.providers, in.Provider, in.OrgID, in.ReturnURL)
	a.reply(w, u, err)
}

func (a *api) reply(w http.ResponseWriter, u string, err error) {
	if err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, map[string]string{"url": u})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// fail は決済サービスを呼ぶ API の失敗を返す。
func (a *api) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, billing.ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, billing.ErrNoDescription):
		writeError(w, http.StatusConflict, "description_required", err.Error())
	case errors.Is(err, billing.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, billing.ErrUnsupported):
		writeError(w, http.StatusNotImplemented, "unsupported", err.Error())
	default:
		a.logger.Error("billing: api", "err", err)
		writeError(w, http.StatusBadGateway, "provider_error", "the payment provider returned an error")
	}
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": msg})
}
