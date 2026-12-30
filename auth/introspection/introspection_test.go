package introspection

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/imohiyoko/billing/httpapi"
)

func TestAuthenticate(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	responses := map[string]string{
		"sat_ok":      `{"active":true,"sub":"sa_1","scope":"billing:checkout billing:portal","aud":"https://billing.example","exp":1800000600,"org_id":"org_1"}`,
		"sat_list":    `{"active":true,"client_id":"crm","scope":"billing:checkout","aud":["https://other","https://billing.example"]}`,
		"sat_other":   `{"active":true,"sub":"sa_1","aud":"https://other"}`,
		"sat_noaud":   `{"active":true,"sub":"sa_1","token_type":"api_key"}`,
		"sat_expired": `{"active":true,"sub":"sa_1","aud":"https://billing.example","exp":1799999999}`,
		"user_ok":     `{"active":true,"sub":"u_1","client_id":"portal-app","principal_type":"user","aud":"https://billing.example","org_id":"org_1"}`,
		"user_weak":   `{"active":true,"sub":"u_1","principal_type":"user","aal":1,"aud":"https://billing.example","org_id":"org_1"}`,
		"user_mfa":    `{"active":true,"sub":"u_1","principal_type":"user","aal":2,"aud":"https://billing.example","org_id":"org_1"}`,
		"sat_typed":   `{"active":true,"sub":"sa_1","principal_type":"service_account","aud":"https://billing.example"}`,
		"sat_dpop":    `{"active":true,"sub":"sa_1","aud":"https://billing.example","cnf":{"jkt":"abc"}}`,
		"sat_nobody":  `{"active":true,"aud":"https://billing.example"}`,
		"sat_off":     `{"active":false}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		if id != "billing%3Aapi" || secret != "s%26cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = r.ParseForm()
		if r.Form.Get("token") == "boom" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(responses[r.Form.Get("token")]))
	}))
	defer srv.Close()
	newAuth := func() *Authenticator {
		return &Authenticator{URL: srv.URL, ClientID: "billing:api", ClientSecret: "s&cret", Audience: "https://billing.example",
			Client: srv.Client(), Now: func() time.Time { return now }}
	}
	a := newAuth()
	ctx := context.Background()

	c, err := a.Authenticate(ctx, "sat_ok")
	if err != nil || c.ID != "sa_1" || c.OrgID != "org_1" || !slices.Equal(c.Scopes, []string{"billing:checkout", "billing:portal"}) || c.All {
		t.Fatalf("ok = %+v %v", c, err)
	}
	if c.Type != "service_account" {
		t.Fatalf("ok type = %q", c.Type)
	}
	if c, err := a.Authenticate(ctx, "user_ok"); err != nil || c.ID != "u_1" || c.Type != "user" || c.ClientID != "portal-app" {
		t.Fatalf("user = %+v %v", c, err)
	}
	if c, err := a.Authenticate(ctx, "sat_list"); err != nil || c.ID != "crm" || c.OrgID != "" || c.ClientID != "crm" || c.Type != "service_account" {
		t.Fatalf("list aud = %+v %v", c, err)
	}
	for _, tok := range []string{"sat_other", "sat_noaud", "sat_expired", "sat_dpop", "sat_nobody", "sat_off"} {
		if _, err := a.Authenticate(ctx, tok); !errors.Is(err, httpapi.ErrUnauthenticated) {
			t.Errorf("%s: %v", tok, err)
		}
	}
	// 認可サーバーの不調と billing の認証情報の誤りは、呼び出し元のせいにしない
	if _, err := a.Authenticate(ctx, "boom"); err == nil || errors.Is(err, httpapi.ErrUnauthenticated) {
		t.Errorf("server error: %v", err)
	}
	bad := newAuth()
	bad.ClientSecret = "wrong"
	if _, err := bad.Authenticate(ctx, "sat_ok"); err == nil || errors.Is(err, httpapi.ErrUnauthenticated) {
		t.Errorf("bad client secret: %v", err)
	}
	// 強さを求める設定では、足りない人と分からない人を断り、サービスアカウントは通す
	strong := newAuth()
	strong.MinAAL = 2
	for _, tok := range []string{"user_ok", "user_weak"} {
		var e *httpapi.StepUpError
		if _, err := strong.Authenticate(ctx, tok); !errors.As(err, &e) || !strings.Contains(e.Challenge, `acr_values="urn:iam:aal2"`) {
			t.Errorf("%s: %v", tok, err)
		}
	}
	for _, tok := range []string{"user_mfa", "sat_typed"} {
		if _, err := strong.Authenticate(ctx, tok); err != nil {
			t.Errorf("%s: %v", tok, err)
		}
	}
	// aud を確かめない設定なら、aud の無いトークンも通る
	noAud := newAuth()
	noAud.Audience = ""
	if _, err := noAud.Authenticate(ctx, "sat_noaud"); err != nil {
		t.Errorf("no audience check: %v", err)
	}
}
