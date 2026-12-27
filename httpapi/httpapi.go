// Package httpapi は billing の HTTP の入り口。決済サービスの Webhook を受け取る。
package httpapi

import (
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/imohiyoko/billing"
)

// maxBody は Webhook の本文の上限。
const maxBody = 1 << 20

// Handler は POST /webhooks/{provider} と GET /healthz を受ける。
func Handler(svc *billing.Service, providers []billing.Provider, logger *slog.Logger) http.Handler {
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
	return mux
}
