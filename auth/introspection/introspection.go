// Package introspection は、OAuth 2.0 のトークンイントロスペクション（RFC 7662）で購入の入り口の API の呼び出し元を確かめる。
//
// iam（github.com/imohiyoko/iam）の /oauth2/introspect で、billing をリソース（RFC 8707）として登録し、呼び出す側の
// サービスアカウントにそのリソース向けのトークンを出させる使い方を想定する。標準の形だけを使うので、ほかの認可サーバーでも使える。
//
// 確かめること:
//   - active が true で、期限（exp）が切れていない
//   - Audience を設定していれば、aud にそれが含まれる
//   - 送信者制約（cnf。DPoP・mTLS）の付いたトークンは、billing では所持を確かめられないので受けない
//
// スコープと Org（org_id）は httpapi.Caller に載せ、httpapi が API ごとに確かめる。
package introspection

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/imohiyoko/billing/httpapi"
)

// Authenticator は httpapi.Authenticator を満たす。
type Authenticator struct {
	URL          string // イントロスペクションのエンドポイント（例: https://iam.example.com/oauth2/introspect）
	ClientID     string // イントロスペクションに使う連携先の認証情報（client_secret_basic）
	ClientSecret string
	Audience     string // billing のリソースの URI。空なら aud を確かめない
	Client       *http.Client
	Now          func() time.Time
}

type response struct {
	Active    bool            `json:"active"`
	Scope     string          `json:"scope"`
	Sub       string          `json:"sub"`
	ClientID  string          `json:"client_id"`
	Aud       json.RawMessage `json:"aud"`
	Exp       int64           `json:"exp"`
	OrgID     string          `json:"org_id"`
	Cnf       json.RawMessage `json:"cnf"`
	TokenType string          `json:"token_type"`
}

func (r response) audiences() []string {
	var one string
	if json.Unmarshal(r.Aud, &one) == nil {
		return []string{one}
	}
	var many []string
	_ = json.Unmarshal(r.Aud, &many)
	return many
}

// Authenticate は httpapi.Authenticator を満たす。
func (a *Authenticator) Authenticate(ctx context.Context, token string) (httpapi.Caller, error) {
	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.URL, strings.NewReader(form.Encode()))
	if err != nil {
		return httpapi.Caller{}, err
	}
	// RFC 6749 2.3.1: client_secret_basic の ID と秘密はフォームの形で符号化してから Basic にする
	req.SetBasicAuth(url.QueryEscape(a.ClientID), url.QueryEscape(a.ClientSecret))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	c := a.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return httpapi.Caller{}, fmt.Errorf("introspection: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		// 認可サーバーの不調や、billing の認証情報の誤り。呼び出し元のせいではない
		return httpapi.Caller{}, fmt.Errorf("introspection: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var r response
	if err := json.Unmarshal(b, &r); err != nil {
		return httpapi.Caller{}, fmt.Errorf("introspection: response: %w", err)
	}
	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}
	switch {
	case !r.Active:
		return httpapi.Caller{}, fmt.Errorf("%w: token is not active", httpapi.ErrUnauthenticated)
	case r.Exp != 0 && !now.Before(time.Unix(r.Exp, 0)):
		return httpapi.Caller{}, fmt.Errorf("%w: token has expired", httpapi.ErrUnauthenticated)
	case a.Audience != "" && !slices.Contains(r.audiences(), a.Audience):
		return httpapi.Caller{}, fmt.Errorf("%w: token is not for this audience", httpapi.ErrUnauthenticated)
	case len(r.Cnf) > 0 && string(r.Cnf) != "null":
		return httpapi.Caller{}, fmt.Errorf("%w: sender-constrained tokens are not supported", httpapi.ErrUnauthenticated)
	}
	id := r.Sub
	if id == "" {
		id = r.ClientID
	}
	if id == "" {
		return httpapi.Caller{}, fmt.Errorf("%w: active token has neither sub nor client_id", httpapi.ErrUnauthenticated)
	}
	return httpapi.Caller{ID: id, OrgID: r.OrgID, Scopes: strings.Fields(r.Scope)}, nil
}
