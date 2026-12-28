package billing

import (
	"context"
	"time"
)

// Store は契約の記録と、反映先へ送る操作の待ち行列（outbox）を持つ。
type Store interface {
	// Update は 1 つのトランザクションで、イベントを処理済みにし、契約を読み、fn の結果で契約を書き、操作を積む。
	// eventID がすでに処理済みなら fn を呼ばずに dup = true を返す。
	// fn には契約の写しを渡す（無ければ found = false）。fn が返した契約を保存し、操作に Seq を振って積む。
	Update(ctx context.Context, eventID, subID string,
		fn func(sub Subscription, found bool) (Subscription, []Op, error)) (dup bool, err error)

	// fn が返した契約の Refs と CustomerRefs は、同じトランザクションで外部の ID として足す。
	// CustomerRefs は PayerOrgID の顧客（無ければ作る）に付ける。すでに別の持ち主に付いている ID は付け替えない。

	// Subscription は契約を 1 件返す（Refs は外部の ID）。
	Subscription(ctx context.Context, subID string) (Subscription, bool, error)
	// Customer は顧客を 1 件返す。
	Customer(ctx context.Context, orgID string) (Customer, bool, error)
	// FindRef は外部の ID の持ち主を返す。
	FindRef(ctx context.Context, ref ExternalRef) (Owner, bool, error)

	// Subscriptions は ID が after より後の契約を、ID の順に limit 件まで返す（Refs は持たない）。突き合わせに使う。
	Subscriptions(ctx context.Context, after string, limit int) ([]Subscription, error)
	// OrgSubscriptions は利用権を付けた相手が orgID の契約を、ID の順に返す（終えた契約も含む。Refs は持たない）。
	OrgSubscriptions(ctx context.Context, orgID string) ([]Subscription, error)
	// HasPending は契約 subID の送り先 dest（空は利用権の反映先）への操作で、送り終えていないものがあるかを返す。
	HasPending(ctx context.Context, subID, dest string) (bool, error)

	// UpdateInvoice は 1 つのトランザクションで請求書 id を読み、fn が返した書類（id のものと、その返金の書類）を書く。
	// 同じ id の更新は 1 本ずつにする。SelfIssued で Number が空の書類には、InvoiceNumber で種類ごとの続きの番号を振る。
	UpdateInvoice(ctx context.Context, id string, fn func(inv Invoice, found bool) ([]Invoice, error)) error
	// Invoice は請求書を 1 件返す。
	Invoice(ctx context.Context, id string) (Invoice, bool, error)
	// Invoices は条件に合う請求書を、IssuedAt の新しい順（同じなら ID の逆順）に返す。
	Invoices(ctx context.Context, f InvoiceFilter) ([]Invoice, error)

	// 使用量の記録と報告（従量課金）と、前払いのクレジット
	MeterStore
	CreditStore

	// EndingBy は EndsAt が t 以前で、まだ終えていない契約を返す。
	EndingBy(ctx context.Context, t time.Time) ([]Subscription, error)

	// Pending は送っていない操作を Seq の順に返す。
	Pending(ctx context.Context, limit int) ([]Op, error)
	// Done は操作を送り終えたことにする。
	Done(ctx context.Context, seq int64) error
	// Retry は失敗を記録し、後で送り直す。
	Retry(ctx context.Context, seq int64, cause string) error
	// Dead は送り直さない失敗として操作を待ち行列から外す。
	Dead(ctx context.Context, seq int64, cause string) error
}

// Backoff は操作の n 回目の失敗の後に待つ長さ。2 秒から倍々にし、10 分で止める。
func Backoff(n int) time.Duration {
	d := 2 * time.Second
	for i := 1; i < n && d < 10*time.Minute; i++ {
		d *= 2
	}
	return min(d, 10*time.Minute)
}
