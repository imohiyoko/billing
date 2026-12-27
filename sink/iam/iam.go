// Package iam は iam（github.com/imohiyoko/iam）の利用権の管理 API に反映するシンク。
//
// 使う API は /v1/admin/entitlements の下だけで、iam の内部には依存しない。資格情報は、権限
// entitlements:manage だけを持つサービスアカウントの API キーにする。
//
// 利用権は source = subscription、source_ref = billing の契約 ID で付け、(source_ref, plan_id) で探す。
// iam の付ける操作は冪等ではないので、付ける前に Org の利用権を一覧して、同じものがあれば付けない。
//
// 管理者が iam で手で終えた・止めた利用権は、billing から付け直したり再開したりしない（不正利用などで先に止めることがあるため）。
// そのときの操作は、やり直さない失敗（ErrEndedOutside・ErrSuspendedOutside）としてログに残る。
package iam

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/imohiyoko/billing"
)

// Sink は billing.Sink を満たす。
type Sink struct {
	BaseURL string // 例: https://iam.example.com
	APIKey  string
	Client  *http.Client
}

type entitlement struct {
	ID     string `json:"id"`
	OrgID  string `json:"org_id"`
	PlanID string `json:"plan_id"`
	Seats  int    `json:"seats"`
	// MachineSeats は買い足したサービスアカウントの枠の数（iam の ADR 0148）。古い iam は返さないので 0 になる
	MachineSeats int    `json:"machine_seats"`
	Source       string `json:"source"`
	SourceRef    string `json:"source_ref"`
	PayerOrgID   string `json:"payer_org_id"`
	Status       string `json:"status"`
	Reason       string `json:"suspend_reason"`
}

type apiError struct {
	Status int
	Code   string
	Body   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("iam: HTTP %d %s", e.Status, strings.TrimSpace(e.Body))
}

func (s *Sink) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return http.DefaultClient
}

func (s *Sink) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.BaseURL, "/")+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.APIKey)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		e := &apiError{Status: resp.StatusCode, Body: string(b)}
		var parsed struct {
			Code  string `json:"code"`
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &parsed) == nil {
			e.Code = parsed.Code
			if e.Code == "" {
				e.Code = parsed.Error
			}
		}
		return e
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// find は (source_ref, plan_id) の終えていない利用権を探す。ended は、終えていないものが無く、終えたものがあるとき true。
func (s *Sink) find(ctx context.Context, op billing.Op) (cur *entitlement, ended bool, err error) {
	var list struct {
		Entitlements []entitlement `json:"entitlements"`
	}
	if err := s.do(ctx, http.MethodGet, "/v1/admin/orgs/"+url.PathEscape(op.OrgID)+"/entitlements", nil, &list); err != nil {
		return nil, false, err
	}
	for i, e := range list.Entitlements {
		if e.Source != "subscription" || e.SourceRef != op.SourceRef || e.PlanID != op.PlanID {
			continue
		}
		if e.Status != "ended" {
			return &list.Entitlements[i], false, nil
		}
		ended = true
	}
	return nil, ended, nil
}

func (s *Sink) action(ctx context.Context, id, verb string, in any) error {
	return s.do(ctx, http.MethodPost, "/v1/admin/entitlements/"+url.PathEscape(id)+":"+verb, in, nil)
}

// errNotYet は操作の相手の利用権がまだ無い（付ける操作が届いていない）。やり直せば直る。
var errNotYet = errors.New("iam: entitlement not found yet")

// ErrEndedOutside は、billing が終えていない利用権が iam で終えてある（管理者が手で終えたなど）。billing は付け直さない。
var ErrEndedOutside = errors.New("iam: entitlement was ended outside billing")

// ErrSuspendedOutside は、利用権が未払い以外の理由（管理者が手で止めたなど）で止めてある。billing は再開しない。
var ErrSuspendedOutside = errors.New("iam: entitlement was suspended outside billing")

// Apply は billing.Sink を満たす。
func (s *Sink) Apply(ctx context.Context, op billing.Op) error {
	err := s.apply(ctx, op)
	var ae *apiError
	if errors.As(err, &ae) {
		switch {
		case ae.Status == http.StatusConflict && ae.Code == "entitlement_ended" && op.Kind != billing.OpGrant:
			return nil // すでに終えてある
		case ae.Status == http.StatusTooManyRequests || ae.Status >= 500 || ae.Status == http.StatusUnauthorized:
			return err // 一時的なもの（API キーの入れ替え中も含む）
		default:
			// 400・403・404・409 はやり直しても直らない（設定の誤り、シートが足りないなど）
			return billing.Permanent(err)
		}
	}
	return err
}

func (s *Sink) apply(ctx context.Context, op billing.Op) error {
	cur, ended, err := s.find(ctx, op)
	if err != nil {
		return err
	}
	switch op.Kind {
	case billing.OpGrant:
		if cur != nil {
			return nil
		}
		in := map[string]any{
			"org_id": op.OrgID, "plan_id": op.PlanID, "source": "subscription", "source_ref": op.SourceRef,
		}
		if op.PayerOrgID != "" {
			in["payer_org_id"] = op.PayerOrgID
		}
		if op.Seats > 0 {
			in["seats"] = op.Seats
		}
		if op.MachineSeats > 0 {
			in["machine_seats"] = op.MachineSeats
		}
		return s.do(ctx, http.MethodPost, "/v1/admin/entitlements", in, nil)
	case billing.OpEnd:
		if cur == nil {
			return nil
		}
		return s.action(ctx, cur.ID, "end", nil)
	}
	if cur == nil && ended {
		return billing.Permanent(fmt.Errorf("%w: %s %s", ErrEndedOutside, op.SourceRef, op.PlanID))
	}
	if cur == nil {
		return errNotYet
	}
	switch op.Kind {
	case billing.OpSuspend:
		if cur.Status == "suspended" {
			return nil
		}
		return s.action(ctx, cur.ID, "suspend", map[string]string{"reason": op.Reason})
	case billing.OpResume:
		if cur.Status == "active" {
			return nil
		}
		if cur.Reason != billing.ReasonUnpaid {
			return billing.Permanent(fmt.Errorf("%w: %s %s (reason %q)", ErrSuspendedOutside, op.SourceRef, op.PlanID, cur.Reason))
		}
		return s.action(ctx, cur.ID, "resume", nil)
	case billing.OpSetSeats:
		// 変わった数だけを送る。人のシート数は 0 にしない（シート制でないプランは 0 のまま）。サービスアカウントの枠は 0 にもできる
		in := map[string]int{}
		if op.Seats > 0 && cur.Seats != op.Seats {
			in["seats"] = op.Seats
		}
		if cur.MachineSeats != op.MachineSeats {
			in["machine_seats"] = op.MachineSeats
		}
		if len(in) == 0 {
			return nil
		}
		return s.action(ctx, cur.ID, "set-seats", in)
	}
	return billing.Permanent(fmt.Errorf("iam: unknown operation %q", op.Kind))
}

// Entitlements は billing.SinkReader を満たす。Org の利用権のうち、billing が付けたもの（source = subscription）を返す。
func (s *Sink) Entitlements(ctx context.Context, orgID string) ([]billing.SinkEntitlement, error) {
	var list struct {
		Entitlements []entitlement `json:"entitlements"`
	}
	if err := s.do(ctx, http.MethodGet, "/v1/admin/orgs/"+url.PathEscape(orgID)+"/entitlements", nil, &list); err != nil {
		return nil, err
	}
	var out []billing.SinkEntitlement
	for _, e := range list.Entitlements {
		if e.Source != "subscription" {
			continue
		}
		var st billing.Status
		switch e.Status {
		case "active":
			st = billing.StatusActive
		case "suspended":
			st = billing.StatusSuspended
		case "ended":
			st = billing.StatusEnded
		default:
			return nil, fmt.Errorf("iam: entitlement %s has unknown status %q", e.ID, e.Status)
		}
		out = append(out, billing.SinkEntitlement{SourceRef: e.SourceRef, PlanID: e.PlanID, Seats: e.Seats, MachineSeats: e.MachineSeats,
			Status: st, SuspendReason: e.Reason})
	}
	return out, nil
}
