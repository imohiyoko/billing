package httpapi

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/imohiyoko/billing"
)

type taxJSON struct {
	RateID      string `json:"rate_id,omitempty"`
	RatePercent string `json:"rate_percent,omitempty"`
	Taxable     int64  `json:"taxable"`
	Amount      int64  `json:"amount"`
	Inclusive   bool   `json:"inclusive"`
}

type invoiceJSON struct {
	ID             string     `json:"id"`
	Kind           string     `json:"kind"`
	OriginalID     string     `json:"original_id,omitempty"`
	Provider       string     `json:"provider"`
	SubscriptionID string     `json:"subscription_id,omitempty"`
	OrgID          string     `json:"org_id,omitempty"`
	PayerOrgID     string     `json:"payer_org_id"`
	Number         string     `json:"number"`
	Status         string     `json:"status"`
	Currency       string     `json:"currency"`
	Total          int64      `json:"total"`
	Tax            int64      `json:"tax"`
	Taxes          []taxJSON  `json:"taxes"`
	IssuedAt       time.Time  `json:"issued_at"`
	PaidAt         *time.Time `json:"paid_at,omitempty"`
	SelfIssued     bool       `json:"self_issued"`
}

func toJSON(inv billing.Invoice) invoiceJSON {
	out := invoiceJSON{ID: inv.ID, Kind: string(inv.Kind), OriginalID: inv.OriginalID, Provider: inv.Provider,
		SubscriptionID: inv.SubscriptionID, OrgID: inv.OrgID, PayerOrgID: inv.PayerOrgID, Number: inv.Number,
		Status: string(inv.Status), Currency: inv.Currency, Total: inv.Total, Tax: inv.Tax, Taxes: []taxJSON{},
		IssuedAt: inv.IssuedAt, PaidAt: inv.PaidAt, SelfIssued: inv.SelfIssued}
	for _, t := range inv.Taxes {
		j := taxJSON{RateID: t.RateID, Taxable: t.Taxable, Amount: t.Amount, Inclusive: t.Inclusive}
		if t.RateBps > 0 {
			j.RatePercent = billing.FormatPercent(t.RateBps)
		}
		out.Taxes = append(out.Taxes, j)
	}
	return out
}

// invoices は請求書の一覧を新しい順に返す。Org に属する呼び出し元には自分の Org が負担するものだけを返す。
func (a *api) invoices(w http.ResponseWriter, r *http.Request, c Caller) {
	q := r.URL.Query()
	f := billing.InvoiceFilter{PayerOrgID: q.Get("org_id"), After: q.Get("after"), Limit: 50}
	if !forOrg(w, c, f.PayerOrgID) {
		return
	}
	if !c.All && c.OrgID != "" {
		f.PayerOrgID = c.OrgID
	}
	var err error
	if v := q.Get("limit"); v != "" {
		if f.Limit, err = strconv.Atoi(v); err != nil || f.Limit < 1 || f.Limit > 100 {
			writeError(w, http.StatusBadRequest, "invalid_request", "limit must be between 1 and 100")
			return
		}
	}
	for name, dst := range map[string]*time.Time{"from": &f.From, "to": &f.To} {
		if v := q.Get(name); v != "" {
			if *dst, err = time.Parse(time.RFC3339, v); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request", name+" must be an RFC 3339 time")
				return
			}
		}
	}
	if f.After != "" {
		// ほかの Org の請求書の ID を渡して、あるかどうかを確かめられないようにする
		cur, ok, err := a.svc.Store.Invoice(r.Context(), f.After)
		if err != nil {
			a.internal(w, err)
			return
		}
		if !ok || f.PayerOrgID != "" && cur.PayerOrgID != f.PayerOrgID {
			writeError(w, http.StatusBadRequest, "invalid_request", "after is not an invoice in this list")
			return
		}
	}
	limit := f.Limit
	f.Limit++ // 次のページがあるかを見る
	invs, err := a.svc.Store.Invoices(r.Context(), f)
	if err != nil {
		a.internal(w, err)
		return
	}
	next := ""
	if len(invs) > limit {
		invs = invs[:limit]
		next = invs[limit-1].ID
	}
	out := make([]invoiceJSON, len(invs))
	for i, inv := range invs {
		out[i] = toJSON(inv)
	}
	writeJSON(w, map[string]any{"invoices": out, "next_after": next})
}

// readInvoice はパスの請求書を読む。ほかの Org のものは、あるかどうかも教えない。
func (a *api) readInvoice(w http.ResponseWriter, r *http.Request, c Caller) (billing.Invoice, bool) {
	if !forOrg(w, c) {
		return billing.Invoice{}, false
	}
	id := r.PathValue("id")
	inv, ok, err := a.svc.Store.Invoice(r.Context(), id)
	if err != nil {
		a.internal(w, err)
		return inv, false
	}
	if !ok || !c.All && c.OrgID != "" && c.OrgID != inv.PayerOrgID {
		a.fail(w, fmt.Errorf("%w: invoice %s", billing.ErrNotFound, id))
		return inv, false
	}
	return inv, true
}

func (a *api) invoice(w http.ResponseWriter, r *http.Request, c Caller) {
	if inv, ok := a.readInvoice(w, r, c); ok {
		writeJSON(w, toJSON(inv))
	}
}

// invoiceDocument は請求書の書類を返す。宛名をアクセスログに残さないように、POST の本文で受け取る。
func (a *api) invoiceDocument(w http.ResponseWriter, r *http.Request, c Caller) {
	var in struct {
		Recipient   string `json:"recipient"`
		Description string `json:"description"`
	}
	if !decode(w, r, &in) {
		return
	}
	inv, ok := a.readInvoice(w, r, c)
	if !ok {
		return
	}
	if in.Description != "" && !c.All && c.OrgID != "" {
		// 内容は発行者の書類に残るので、買い手の側の呼び出し元には決めさせない
		writeError(w, http.StatusForbidden, "forbidden", "a caller that belongs to an org cannot set the description")
		return
	}
	a.logger.Info("billing: invoice document", "caller", c.ID, "invoice", inv.ID)
	doc, err := a.svc.InvoiceDocument(r.Context(), a.providers, inv.ID, in.Recipient, in.Description)
	switch {
	case err != nil:
		a.fail(w, err)
	case doc.URL != "":
		writeJSON(w, map[string]string{"url": doc.URL})
	default:
		writeJSON(w, map[string]string{"html": doc.HTML})
	}
}

func (a *api) internal(w http.ResponseWriter, err error) {
	a.logger.Error("billing: api", "err", err)
	writeError(w, http.StatusInternalServerError, "internal", "could not read or write the records")
}
