package httpapi

import (
	"net/http"
	"time"

	"github.com/imohiyoko/billing"
)

// creditCheckout はクレジットを買う決済画面を作る。
func (a *api) creditCheckout(w http.ResponseWriter, r *http.Request, c Caller) {
	var in struct {
		Provider   string `json:"provider"`
		Credit     string `json:"credit"`
		Quantity   int    `json:"quantity"`
		OrgID      string `json:"org_id"`
		PayerOrgID string `json:"payer_org_id"`
		SuccessURL string `json:"success_url"`
		CancelURL  string `json:"cancel_url"`
	}
	if !decode(w, r, &in) || !forOrg(w, c, in.OrgID, in.PayerOrgID) {
		return
	}
	a.logger.Info("billing: credit checkout", "caller", c.ID, "org_id", in.OrgID, "credit", in.Credit)
	u, err := a.svc.CreditCheckout(r.Context(), a.providers, billing.CreditCheckoutRequest(in))
	a.reply(w, u, err)
}

// readCredits は Org の今の残高を返す。
func (a *api) readCredits(w http.ResponseWriter, r *http.Request, c Caller) {
	orgID, ok := orgOf(w, r, c)
	if !ok {
		return
	}
	balances, err := a.svc.Credits(r.Context(), orgID)
	if err != nil {
		a.internal(w, err)
		return
	}
	type lot struct {
		ID        string    `json:"id"`
		Kind      string    `json:"kind"`
		Units     int64     `json:"units"`
		Used      int64     `json:"used_units"`
		Refunded  int64     `json:"refunded_units"`
		Remaining int64     `json:"remaining_units"`
		StartsAt  time.Time `json:"starts_at"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	type meter struct {
		Meter     string `json:"meter"`
		Allowed   bool   `json:"allowed"`
		Postpaid  bool   `json:"postpaid"`
		Remaining int64  `json:"remaining_units"`
		Paid      int64  `json:"paid_units"`
		Free      int64  `json:"free_units"`
		Credits   []lot  `json:"credits"`
	}
	out := make([]meter, len(balances))
	for i, b := range balances {
		m := meter{Meter: b.Meter, Allowed: b.Allowed(), Postpaid: b.Postpaid, Remaining: b.Remaining(), Credits: []lot{}}
		for _, l := range b.Lots {
			if l.Kind == billing.CreditPaid {
				m.Paid += l.Remaining()
			} else {
				m.Free += l.Remaining()
			}
			m.Credits = append(m.Credits, lot{ID: l.ID, Kind: string(l.Kind), Units: l.Units, Used: l.Used, Refunded: l.Revoked,
				Remaining: l.Remaining(), StartsAt: l.StartsAt, ExpiresAt: l.ExpiresAt})
		}
		out[i] = m
	}
	writeJSON(w, map[string]any{"org_id": orgID, "meters": out})
}
