// Package billing は決済サービスの契約の状態を受け取り、利用権の反映先（シンク）に送る操作に変える。
//
// 本体は決済サービスも反映先も知らない。決済サービスの違いは Provider の実装（provider/ の下）が、
// 反映先の違いは Sink の実装（sink/ の下）が受け持つ。本体が扱うのは、決済サービスから見た契約の
// スナップショット（Snapshot）と、反映先へ送る操作（Op）だけ。
package billing

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// SubState は決済サービスから見た契約の状態を、本体の言葉に揃えたもの。
type SubState string

const (
	// SubPending は支払いがまだ確定していない（始まっていない）。利用権は付けない。
	SubPending SubState = "pending"
	// SubActive は使える。支払いの再試行中（猶予）もここに入れる。
	SubActive SubState = "active"
	// SubUnpaid は再試行も尽きて未払い。利用権を一時停止する。
	SubUnpaid SubState = "unpaid"
	// SubCanceling は解約済みで、PeriodEnd までは使える。PeriodEnd に利用権を終える。
	SubCanceling SubState = "canceling"
	// SubEnded は終わった。利用権を終える。
	SubEnded SubState = "ended"
)

// Snapshot は、決済サービスのイベント 1 件から読み取った、ある時点の契約の状態。
// 差分ではなく状態を受け取るので、イベントの順番が入れ替わっても古いものを捨てるだけで済む。
type Snapshot struct {
	Provider       string // 決済サービスの名前（"stripe" など）
	EventID        string // 決済サービスのイベント ID。重複の判定に使う
	OccurredAt     time.Time
	SubscriptionID string // 決済サービスの契約 ID
	CustomerID     string // 決済サービスの顧客 ID
	// PriceID と Quantity は契約の品目の 1 つ目（決済サービスの価格・プランの ID と数量）、Extra は 2 つ目以降。
	// どれが本体（プラン。数量はシート数）で、どれが追加のサービスアカウント（数量は買い足した枠の数）や従量の品目かは、本体
	// （Service）が Catalog で決める。決済サービスは品目の並びを決めないので、1 つ目が本体とは限らない。
	PriceID  string
	Quantity int // シート数。シート制でなければ 0
	Extra    []Item
	// MachineSeats は、品目を 1 つしか持てない決済サービスが契約のメタデータ machine_seats で持つ、追加の
	// サービスアカウントの数（PAY.JP）。追加の品目があればそちらを使う。
	MachineSeats int
	State        SubState
	PeriodEnd    time.Time         // 今の期間の終わり（分からなければゼロ値）
	Metadata     map[string]string // 契約に付けた値。org_id と payer_org_id を読む
}

// Item は契約の品目（決済サービスの価格と数量）。
type Item struct {
	PriceID  string
	Quantity int
}

// Items は契約の品目をすべて返す（1 つ目と Extra）。
func (s Snapshot) Items() []Item {
	return append([]Item{{PriceID: s.PriceID, Quantity: s.Quantity}}, s.Extra...)
}

// 契約のメタデータのキー。購入の入り口で決済サービスの契約に書いておく。
const (
	MetaOrgID      = "org_id"       // 利用権を付ける相手（Org や顧客の ID）
	MetaPayerOrgID = "payer_org_id" // 負担する相手（省略すると org_id）

	// MetaCustomerRef と MetaSubscriptionRef は外部の ID を書くキーの接頭辞。
	// "customer_ref.<system>.<kind>" は顧客に、"subscription_ref.<system>.<kind>" は契約に付く。
	// 例: customer_ref.salesforce.account = 001..., subscription_ref.salesforce.opportunity = 006...
	MetaCustomerRef     = "customer_ref."
	MetaSubscriptionRef = "subscription_ref."
)

// Capabilities は決済サービスが自分でできること。本体が補う範囲を決めるのに使う。
type Capabilities struct {
	Quantity  bool // 契約に数量（シート数）を持てる
	Proration bool // 途中の変更を日割りできる
	Retry     bool // 支払いの失敗を自動で再試行する
	Invoices  bool // 請求書を出せる
	Tax       bool // 税を計算できる
	Metered   bool // 使った量で請求できる
}

// Provider は決済サービスのアダプタ。
type Provider interface {
	Name() string
	Capabilities() Capabilities
	// ParseWebhook は Webhook の真正性を確かめ、契約のスナップショットに変える。
	// 契約に関係しないイベントは空で返す。真正でなければ ErrUnauthenticated を包んで返す。
	ParseWebhook(h http.Header, body []byte) ([]Snapshot, error)
}

// ErrUnauthenticated は Webhook の署名やトークンが合わない。
var ErrUnauthenticated = errors.New("billing: webhook is not authentic")

// OpKind は反映先への操作の種類。
type OpKind string

const (
	OpGrant    OpKind = "grant"
	OpSuspend  OpKind = "suspend"
	OpResume   OpKind = "resume"
	OpSetSeats OpKind = "set_seats"
	OpEnd      OpKind = "end"
)

// 一時停止の理由。
const ReasonUnpaid = "unpaid"

// Op は反映先へ送る操作。利用権は (SourceRef, PlanID) で特定する。反映先の ID は持たない。
type Op struct {
	Seq        int64  // 積んだ順。同じ契約・同じ送り先の操作はこの順に送る
	Dest       string // 送り先。空は利用権の反映先（Sink）、DestCRM は営業側（CRM）
	Key        string // 冪等にするためのキー（イベント ID と並び順）
	SourceRef  string // billing の契約 ID（Subscription.ID）
	Kind       OpKind
	OrgID      string
	PayerOrgID string
	PlanID     string
	Seats      int
	// MachineSeats は買い足したサービスアカウントの枠の数（iam の machine_seats。無料枠はプランが持つ）。0 にもなる
	MachineSeats int
	Reason       string    // suspend のとき
	CreatedAt    time.Time // 積んだ時刻
}

// DestCRM は営業側に送る操作の送り先。そのときの Kind は CRMEventType の値。
const DestCRM = "crm"

// HoldKey は順番を守る単位（送り先と契約）。前の操作が待ちなら、同じ HoldKey の後ろの操作も待たせる。
func (o Op) HoldKey() string { return o.Dest + "|" + o.SourceRef }

// Sink は利用権の反映先。Apply は同じ Op を何度受けても結果が同じになるようにする。
// やり直しても直らない失敗（設定の誤り、人の判断が要るもの）は Permanent で包んで返す。
type Sink interface {
	Apply(ctx context.Context, op Op) error
}

// PermanentError はやり直しても直らない失敗。その操作は再送せず、人が見る。
type PermanentError struct{ Err error }

func (e *PermanentError) Error() string { return "permanent: " + e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

// Permanent は err をやり直さない失敗として包む。
func Permanent(err error) error { return &PermanentError{Err: err} }

// Status は billing が反映先に伝えた利用権の状態。
type Status string

const (
	StatusNone      Status = ""
	StatusActive    Status = "active"
	StatusSuspended Status = "suspended"
	StatusEnded     Status = "ended"
)

// Subscription は billing の契約の記録。反映先に今どう伝えてあるかを持つ。
type Subscription struct {
	ID           string // Provider + ":" + ProviderID
	Provider     string
	ProviderID   string
	CustomerID   string
	OrgID        string
	PayerOrgID   string
	PlanID       string
	Seats        int
	MachineSeats int    // 買い足したサービスアカウントの枠の数
	Meter        string // 従量の価格のメーター。従量の品目が無ければ空
	Status       Status
	EndsAt       *time.Time // 解約済みで、この時刻に終える
	LastEventAt  time.Time  // 反映した最新のスナップショットの時刻
	// Plans はプランの移り変わり（古い順）。請求書に、支払いのときのプランを書くために持つ。
	Plans []PlanPeriod

	// Refs はこの契約に付ける外部の ID（営業側の商談など）。CustomerRefs は負担する相手（顧客）に付ける外部の ID
	// （決済サービスの顧客、営業側の取引先など）。どちらも保存のときに足すだけで、消さない。
	Refs         []ExternalRef
	CustomerRefs []ExternalRef
}

// PlanPeriod は、契約が Since から PlanID だったこと。
type PlanPeriod struct {
	PlanID string
	Since  time.Time
	// After は、前のプランだったと最後に確かめた時刻（最初のプランではゼロ値）。変更のイベントを取りこぼすと、Since は変更に
	// 気づいた時刻になるので、After と Since の間がどちらのプランだったかは言い切れない。
	After time.Time
}

// planSlack は、支払いと、それで始まる・更新される契約のイベントとの、時刻のずれの許容。
const planSlack = time.Minute

// PlanAt は支払いの時刻 t のプランを返す。記録より前のことや、どちらのプランか言い切れないときは false。
// ほかのプランに変えて元に戻した間のイベントを取りこぼすと、記録に残らないので気づけない。
func (s Subscription) PlanAt(t time.Time) (string, bool) {
	if t.Sub(s.LastEventAt) > planSlack {
		return "", false // 支払いまで契約を確かめていない。プランの変更のイベントが、まだ届いていないのかもしれない
	}
	for i := len(s.Plans) - 1; i >= 0; i-- {
		p := s.Plans[i]
		if !t.Before(p.Since) {
			return p.PlanID, true
		}
		nearStart := p.Since.Sub(t) <= planSlack
		if i == 0 {
			if nearStart {
				return p.PlanID, true
			}
			return "", false
		}
		if !t.After(p.After) {
			continue
		}
		switch nearEnd := t.Sub(p.After) <= planSlack; {
		case nearStart && !nearEnd:
			return p.PlanID, true
		case nearStart || !nearEnd:
			return "", false
		}
	}
	return "", false
}

// Customer は billing の顧客。負担する相手（PayerOrgID）1 つに対応し、外部の ID を種類ごとにいくつでも持てる。
// 名前や連絡先は持たない（営業側や iam が持つ）。
type Customer struct {
	OrgID string
	Refs  []ExternalRef
}

// ExternalRef は外部のシステムの ID。(System, Kind, ID) は billing 全体で 1 つの持ち主にしか付かない。
type ExternalRef struct {
	System string // "stripe"、"salesforce"、"crm" など
	Kind   string // "customer"、"account"、"opportunity" など
	ID     string
}

// Owner は外部の ID の持ち主。
type Owner struct {
	Type string // "customer" か "subscription"
	ID   string // 顧客なら OrgID、契約なら Subscription.ID
}

const (
	OwnerCustomer     = "customer"
	OwnerSubscription = "subscription"
)

// SubscriptionID は決済サービスの契約 ID から billing の契約 ID を作る。
func SubscriptionID(provider, providerID string) string { return provider + ":" + providerID }

// NopSink はどこにも反映しないシンク。支払いの記録だけを持ちたいときに使う。
type NopSink struct{}

func (NopSink) Apply(context.Context, Op) error { return nil }
