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

	// Subscription は契約を 1 件返す。
	Subscription(ctx context.Context, subID string) (Subscription, bool, error)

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
