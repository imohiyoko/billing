// Package httpapi は billing の HTTP の入り口。決済サービスの Webhook を受け取り、購入の入り口の API を出す。
package httpapi

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/imohiyoko/billing"
)

// Options は Handler の設定。
type Options struct {
	// APIKey は購入の入り口の API（/v1/...）の鍵。Authorization: Bearer で受け取る。空なら API を出さない。
	APIKey string
	Logger *slog.Logger
}

// maxBody は Webhook の本文の上限。
const maxBody = 1 << 20

// Handler は POST /webhooks/{provider}、GET /healthz、POST /v1/checkout、POST /v1/portal を受ける。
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
			if err := svc.Apply(r.Context(), s); err != nil {
				// 決済サービスに再送させる（設定を直せば次の再送で通る）
				logger.Error("billing: could not apply webhook", "provider", p.Name(), "event", s.EventID, "err", err)
				http.Error(w, "could not apply", http.StatusInternalServerError)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	})
	if opts.APIKey != "" {
		api := &api{svc: svc, providers: byName, key: opts.APIKey, logger: logger}
		mux.HandleFunc("POST /v1/checkout", api.auth(api.checkout))
		mux.HandleFunc("POST /v1/portal", api.auth(api.portal))
	}
	return mux
}

type api struct {
	svc       *billing.Service
	providers map[string]billing.Provider
	key       string
	logger    *slog.Logger
}

func (a *api) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(a.key)) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or wrong API key")
			return
		}
		next(w, r)
	}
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

func (a *api) checkout(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider         string    `json:"provider"`
		PlanID           string    `json:"plan_id"`
		Quantity         int       `json:"quantity"`
		OrgID            string    `json:"org_id"`
		PayerOrgID       string    `json:"payer_org_id"`
		SuccessURL       string    `json:"success_url"`
		CancelURL        string    `json:"cancel_url"`
		CustomerRefs     []refJSON `json:"customer_refs"`
		SubscriptionRefs []refJSON `json:"subscription_refs"`
	}
	if !decode(w, r, &in) {
		return
	}
	u, err := a.svc.Checkout(r.Context(), a.providers, billing.CheckoutRequest{
		Provider: in.Provider, PlanID: in.PlanID, Quantity: in.Quantity, OrgID: in.OrgID, PayerOrgID: in.PayerOrgID,
		SuccessURL: in.SuccessURL, CancelURL: in.CancelURL,
		CustomerRefs: refs(in.CustomerRefs), SubscriptionRefs: refs(in.SubscriptionRefs),
	})
	a.reply(w, u, err)
}

func (a *api) portal(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider  string `json:"provider"`
		OrgID     string `json:"org_id"`
		ReturnURL string `json:"return_url"`
	}
	if !decode(w, r, &in) {
		return
	}
	u, err := a.svc.Portal(r.Context(), a.providers, in.Provider, in.OrgID, in.ReturnURL)
	a.reply(w, u, err)
}

func (a *api) reply(w http.ResponseWriter, u string, err error) {
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"url": u})
	case errors.Is(err, billing.ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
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
