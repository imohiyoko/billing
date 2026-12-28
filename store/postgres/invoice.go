package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/imohiyoko/billing"
)

func scanInvoice(row pgx.Row) (inv billing.Invoice, err error) {
	var body []byte
	if err = row.Scan(&body); err == nil {
		err = json.Unmarshal(body, &inv)
	}
	return inv, err
}

func (s *Store) UpdateInvoice(ctx context.Context, id string, fn func(billing.Invoice, bool) ([]billing.Invoice, error)) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1, 0))`, "billing:invoice:"+id); err != nil {
			return err
		}
		cur, err := scanInvoice(tx.QueryRow(ctx, `select body from billing_invoices where id = $1`, id))
		found := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		out, err := fn(cur, found)
		if err != nil {
			return err
		}
		for _, inv := range out {
			if inv.SelfIssued && inv.Number == "" {
				var n int64
				// 行のロックで番号が 1 つずつ進む。トランザクションが戻れば番号も戻るので、欠番ができない
				err := tx.QueryRow(ctx, `insert into billing_invoice_numbers (kind, last) values ($1, 1)
					on conflict (kind) do update set last = billing_invoice_numbers.last + 1 returning last`, string(inv.Kind)).Scan(&n)
				if err != nil {
					return err
				}
				inv.Number = billing.InvoiceNumber(inv.Kind, n)
			}
			body, err := json.Marshal(inv)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `insert into billing_invoices (id, payer_org_id, issued_at, body) values ($1, $2, $3, $4)
				on conflict (id) do update set payer_org_id = excluded.payer_org_id, issued_at = excluded.issued_at,
					body = excluded.body`, inv.ID, inv.PayerOrgID, inv.IssuedAt, body); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) Invoice(ctx context.Context, id string) (billing.Invoice, bool, error) {
	inv, err := scanInvoice(s.Pool.QueryRow(ctx, `select body from billing_invoices where id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Invoice{}, false, nil
	}
	return inv, err == nil, err
}

func (s *Store) Invoices(ctx context.Context, f billing.InvoiceFilter) ([]billing.Invoice, error) {
	opt := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	rows, err := s.Pool.Query(ctx, `select body from billing_invoices
		where ($1 = '' or payer_org_id = $1)
			and ($2::timestamptz is null or issued_at >= $2)
			and ($3::timestamptz is null or issued_at < $3)
			and ($4 = '' or (issued_at, id) < (select issued_at, id from billing_invoices where id = $4))
		order by issued_at desc, id desc limit $5`, f.PayerOrgID, opt(f.From), opt(f.To), f.After, f.Limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (billing.Invoice, error) { return scanInvoice(row) })
}
