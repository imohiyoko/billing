// Package introspection は、OAuth 2.0 のトークンイントロスペクション（RFC 7662）で購入の入り口の API の呼び出し元を確かめる。
//
// iam（github.com/imohiyoko/iam）の /oauth2/introspect で、billing をリソース（RFC 8707）として登録し、呼び出す側の
// サービスアカウントにそのリソース向けのトークンを出させる使い方を想定する。標準の形だけを使うので、ほかの認可サーバーでも使える。
//
// 確かめは imohiyoko-go の introspect に任せる（active・exp・nbf・aud、送信者制約）。送信者制約（cnf。DPoP・mTLS）の
// 付いたトークンは、billing では所持を確かめられないので受けない。
//
// スコープと Org（org_id）は httpapi.Caller に載せ、httpapi が API ごとに確かめる。
package introspection

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/imohiyoko/billing/httpapi"
	"github.com/imohiyoko/imohiyoko-go/audit"
	"github.com/imohiyoko/imohiyoko-go/introspect"
)

// Authenticator は httpapi.Authenticator を満たす。
type Authenticator struct {
	URL          string // イントロスペクションのエンドポイント（例: https://iam.example.com/oauth2/introspect）
	ClientID     string // イントロスペクションに使う連携先の認証情報（client_secret_basic）
	ClientSecret string
	Audience     string // billing のリソースの URI。空なら aud を確かめない
	// MinAAL は、人のトークンに求めるログインの強さ（NIST SP 800-63B の AAL。1〜3。iam の aal）。0 なら求めない。
	// 強さが分からないトークンは足りないとして断り、サービスアカウント（principal_type で分かるもの）には求めない。
	MinAAL int
	Client *http.Client
	Now    func() time.Time

	once sync.Once
	c    *introspect.Client
}

func (a *Authenticator) client() *introspect.Client {
	a.once.Do(func() {
		a.c = &introspect.Client{Endpoint: a.URL, ClientID: a.ClientID, ClientSecret: a.ClientSecret,
			Audience: a.Audience, HTTP: a.Client, Now: a.Now}
	})
	return a.c
}

// Authenticate は httpapi.Authenticator を満たす。
func (a *Authenticator) Authenticate(ctx context.Context, token string) (httpapi.Caller, error) {
	t, err := a.client().Check(ctx, token, introspect.Proof{})
	if errors.Is(err, introspect.ErrInactive) {
		return httpapi.Caller{}, fmt.Errorf("%w: %w", httpapi.ErrUnauthenticated, err)
	}
	if err != nil {
		// 認可サーバーの不調や、billing の認証情報の誤り。呼び出し元のせいではない
		return httpapi.Caller{}, fmt.Errorf("introspection: %w", err)
	}
	id := t.Principal()
	if id == "" {
		return httpapi.Caller{}, fmt.Errorf("%w: active token has neither sub nor client_id", httpapi.ErrUnauthenticated)
	}
	if !t.MeetsAAL(a.MinAAL) {
		return httpapi.Caller{}, &httpapi.StepUpError{Challenge: introspect.StepUpChallenge(a.MinAAL)}
	}
	typ := audit.ActorServiceAccount
	if t.PrincipalType == audit.ActorUser {
		typ = audit.ActorUser
	}
	return httpapi.Caller{ID: id, OrgID: t.OrgID, Scopes: t.Scopes, Type: typ, ClientID: t.ClientID}, nil
}
