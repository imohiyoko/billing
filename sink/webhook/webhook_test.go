package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/imohiyoko-go/webhook"
)

func TestApply(t *testing.T) {
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	status := http.StatusOK
	var got Payload
	var sig, key string
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		sig, key = r.Header.Get("Billing-Signature"), r.Header.Get("Idempotency-Key")
		w.WriteHeader(status)
	}))
	defer srv.Close()
	s := &Sink{URL: srv.URL, Secret: "secret", Client: srv.Client(), Now: func() time.Time { return now }}
	op := billing.Op{Key: "stripe:evt_1:0", Kind: billing.OpGrant, SourceRef: "stripe:sub_1", OrgID: "org_1",
		PlanID: "pro", Seats: 3, CreatedAt: now}
	ctx := context.Background()

	if err := s.Apply(ctx, op); err != nil {
		t.Fatal(err)
	}
	if got.ID != op.Key || got.Type != "grant" || got.Subscription != "stripe:sub_1" || got.OrgID != "org_1" ||
		got.PlanID != "pro" || got.Seats != 3 || !got.OccurredAt.Equal(now) || key != op.Key {
		t.Fatalf("payload = %+v key = %q", got, key)
	}
	if sig != Sign("secret", now, raw) {
		t.Fatalf("signature = %q", sig)
	}

	var perm *billing.PermanentError
	status = http.StatusServiceUnavailable
	if err := s.Apply(ctx, op); err == nil || errors.As(err, &perm) {
		t.Fatalf("503: %v", err)
	}
	status = http.StatusBadRequest
	if err := s.Apply(ctx, op); !errors.As(err, &perm) {
		t.Fatalf("400: %v", err)
	}
}

func TestSignMatchesShared(t *testing.T) {
	// 受け取る側が imohiyoko-go の webhook.VerifyV1 で確かめられる
	at := time.Unix(1798329600, 0)
	sig := Sign("s3cret", at, []byte(`{"id":"x"}`))
	if sig != "t=1798329600,v1="+hexMAC("s3cret", "1798329600.{\"id\":\"x\"}") {
		t.Fatalf("形が変わった：%s", sig)
	}
	if err := webhook.VerifyV1(sig, []byte(`{"id":"x"}`), [][]byte{[]byte("s3cret")}, webhook.Options{Now: func() time.Time { return at }}); err != nil {
		t.Fatal(err)
	}
}

func hexMAC(secret, msg string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}
