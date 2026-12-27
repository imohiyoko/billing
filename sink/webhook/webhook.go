// Package webhook は利用権の操作を、署名付きの JSON で利用者の URL に送るシンク。iam を使わない人のためのもの。
//
// 本文の例:
//
//	{"id":"stripe:evt_1:0","type":"grant","occurred_at":"2026-12-27T00:00:00Z","subscription":"stripe:sub_1",
//	 "org_id":"org_1","payer_org_id":"org_1","plan_id":"pro","seats":5}
//
// ヘッダー Billing-Signature は "t=<UNIX 秒>,v1=<hex(HMAC-SHA256(secret, t + "." + 本文))>"。
// 受け取る側は時刻のずれと署名を確かめ、id で重複を捨てる。2xx を返すと送り終えたことになる。
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/imohiyoko/billing"
)

// Sink は billing.Sink を満たす。
type Sink struct {
	URL    string
	Secret string
	Client *http.Client
	Now    func() time.Time
}

// Payload は送る本文。
type Payload struct {
	ID           string    `json:"id"`
	Type         string    `json:"type"`
	OccurredAt   time.Time `json:"occurred_at"`
	Subscription string    `json:"subscription"`
	OrgID        string    `json:"org_id"`
	PayerOrgID   string    `json:"payer_org_id,omitempty"`
	PlanID       string    `json:"plan_id"`
	Seats        int       `json:"seats,omitempty"`
	Reason       string    `json:"reason,omitempty"`
}

// Sign は本文の署名ヘッダーの値を作る。受け取る側の確かめにも使える。
func Sign(secret string, t time.Time, body []byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

// Apply は billing.Sink を満たす。
func (s *Sink) Apply(ctx context.Context, op billing.Op) error {
	body, err := json.Marshal(Payload{
		ID: op.Key, Type: string(op.Kind), OccurredAt: op.CreatedAt.UTC(), Subscription: op.SourceRef,
		OrgID: op.OrgID, PayerOrgID: op.PayerOrgID, PlanID: op.PlanID, Seats: op.Seats, Reason: op.Reason,
	})
	if err != nil {
		return billing.Permanent(err)
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return billing.Permanent(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Billing-Signature", Sign(s.Secret, now, body))
	req.Header.Set("Idempotency-Key", op.Key)
	c := s.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	switch {
	case resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		return fmt.Errorf("webhook: HTTP %d", resp.StatusCode)
	default:
		return billing.Permanent(fmt.Errorf("webhook: HTTP %d", resp.StatusCode))
	}
}
