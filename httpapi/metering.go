package httpapi

import (
	"errors"
	"net/http"
	"time"

	"github.com/imohiyoko/billing"
)

// recordUsage は連携先からの使用量の報告を受ける。1 件ごとの結果を返し、数えられない件があっても残りは記録する。
func (a *api) recordUsage(w http.ResponseWriter, r *http.Request, c Caller) {
	var in struct {
		Events []struct {
			EventID    string    `json:"event_id"`
			OrgID      string    `json:"org_id"`
			Operation  string    `json:"operation"`
			Quantity   *int64    `json:"quantity"`
			OccurredAt time.Time `json:"occurred_at"`
		} `json:"events"`
	}
	if !decode(w, r, &in) {
		return
	}
	evs := make([]billing.UsageInput, len(in.Events))
	for i, e := range in.Events {
		if !forOrg(w, c, e.OrgID) {
			return
		}
		evs[i] = billing.UsageInput{EventID: e.EventID, OrgID: e.OrgID, Operation: e.Operation, Quantity: 1, OccurredAt: e.OccurredAt}
		if e.Quantity != nil {
			if *e.Quantity < 1 {
				writeError(w, http.StatusBadRequest, "invalid_request", "quantity must be 1 or more")
				return
			}
			evs[i].Quantity = *e.Quantity
		}
	}
	res, err := a.svc.RecordUsage(r.Context(), evs)
	if err != nil {
		if errors.Is(err, billing.ErrInvalid) || errors.Is(err, billing.ErrUnsupported) {
			a.fail(w, err)
		} else {
			a.internal(w, err)
		}
		return
	}
	type result struct {
		EventID   string `json:"event_id"`
		Status    string `json:"status"`
		Reason    string `json:"reason,omitempty"`
		Units     int64  `json:"units,omitempty"`
		Credit    int64  `json:"credit_units,omitempty"`
		Uncovered int64  `json:"uncovered_units,omitempty"`
	}
	out := make([]result, len(res))
	for i, x := range res {
		out[i] = result{EventID: x.EventID, Status: string(x.Status), Reason: x.Reason, Units: x.Units,
			Credit: x.CreditUnits, Uncovered: x.UncoveredUnits}
		if x.Status == billing.UsageRejected && x.Reason != billing.UsageNoSubscription {
			a.logger.Warn("billing: usage was not counted", "caller", c.ID, "org_id", evs[i].OrgID, "event_id", x.EventID,
				"operation", evs[i].Operation, "reason", x.Reason)
		}
	}
	writeJSON(w, map[string]any{"results": out})
}

// orgOf は読む相手の Org を返す。Org に属する呼び出し元は、省くと自分の Org になる。
func orgOf(w http.ResponseWriter, r *http.Request, c Caller) (string, bool) {
	if !forOrg(w, c) {
		return "", false
	}
	orgID := r.URL.Query().Get("org_id")
	if orgID == "" && !c.All {
		orgID = c.OrgID
	}
	if orgID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "org_id is required")
		return "", false
	}
	return orgID, forOrg(w, c, orgID)
}

// readUsage は Org の使用量の合計を返す。
func (a *api) readUsage(w http.ResponseWriter, r *http.Request, c Caller) {
	q := r.URL.Query()
	orgID, ok := orgOf(w, r, c)
	if !ok {
		return
	}
	f := billing.MeterTotalFilter{OrgID: orgID}
	var err1, err2 error
	f.From, err1 = time.Parse(time.RFC3339, q.Get("from"))
	f.To, err2 = time.Parse(time.RFC3339, q.Get("to"))
	if err1 != nil || err2 != nil || !f.From.Before(f.To) {
		writeError(w, http.StatusBadRequest, "invalid_request", "from and to must be RFC 3339 times, and from must be before to")
		return
	}
	totals, err := a.svc.Store.MeterTotals(r.Context(), f)
	if err != nil {
		a.internal(w, err)
		return
	}
	type operation struct {
		Operation string `json:"operation"`
		Quantity  int64  `json:"quantity"`
		Units     int64  `json:"units"`
	}
	type meter struct {
		Meter          string      `json:"meter"`
		Units          int64       `json:"units"`
		CreditUnits    int64       `json:"credit_units"`
		UncoveredUnits int64       `json:"uncovered_units"`
		SentUnits      int64       `json:"sent_units"`
		DeadUnits      int64       `json:"failed_units"`
		Operations     []operation `json:"operations"`
	}
	out := []meter{}
	for _, t := range totals {
		if len(out) == 0 || out[len(out)-1].Meter != t.Meter {
			out = append(out, meter{Meter: t.Meter})
		}
		m := &out[len(out)-1]
		m.Units += t.Units
		m.CreditUnits += t.CreditUnits
		m.UncoveredUnits += t.UncoveredUnits
		m.SentUnits += t.SentUnits
		m.DeadUnits += t.DeadUnits
		m.Operations = append(m.Operations, operation{t.Operation, t.Quantity, t.Units})
	}
	writeJSON(w, map[string]any{"org_id": f.OrgID, "from": f.From, "to": f.To, "meters": out})
}
