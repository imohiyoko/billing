package postgres

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/imohiyoko/billing"
)

const lotColumns = `id, org_id, payer_org_id, kind, meter, subscription_id, units, used, revoked, amount, currency, starts_at, expires_at`

func scanLot(row pgx.Row) (billing.CreditLot, error) {
	var l billing.CreditLot
	err := row.Scan(&l.ID, &l.OrgID, &l.PayerOrgID, &l.Kind, &l.Meter, &l.SubscriptionID, &l.Units, &l.Used, &l.Revoked,
		&l.Amount, &l.Currency, &l.StartsAt, &l.ExpiresAt)
	l.StartsAt, l.ExpiresAt = l.StartsAt.UTC(), l.ExpiresAt.UTC()
	return l, err
}

func (s *Store) GrantCredit(ctx context.Context, l billing.CreditLot, refs []billing.ExternalRef) (changed bool, err error) {
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if l.PayerOrgID != "" {
			if err := addCustomer(ctx, tx, l.PayerOrgID, refs); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `insert into billing_credit_lots as cur
			(id, org_id, payer_org_id, kind, meter, subscription_id, units, amount, currency, starts_at, expires_at, created_at)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			on conflict (id) do update set units = excluded.units where cur.subscription_id <> '' and excluded.units > cur.units`,
			l.ID, l.OrgID, l.PayerOrgID, string(l.Kind), l.Meter, l.SubscriptionID, l.Units, l.Amount, l.Currency, l.StartsAt, l.ExpiresAt, s.now())
		changed = tag.RowsAffected() == 1
		return err
	})
	return changed && err == nil, err
}

func (s *Store) RevokeCredit(ctx context.Context, lotID string, revoked int64, at time.Time) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `update billing_credit_lots set revoked = $2, revoked_at = $3
		where id = $1 and revoked <> $2 and (revoked_at is null or revoked_at < $3 or (revoked_at = $3 and revoked < $2))`, lotID, revoked, at)
	return tag.RowsAffected() == 1, err
}

func (s *Store) CreditLot(ctx context.Context, id string) (billing.CreditLot, bool, error) {
	l, err := scanLot(s.Pool.QueryRow(ctx, `select `+lotColumns+` from billing_credit_lots where id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.CreditLot{}, false, nil
	}
	return l, err == nil, err
}

func (s *Store) CreditLots(ctx context.Context, orgID string, after time.Time) ([]billing.CreditLot, error) {
	rows, err := s.Pool.Query(ctx, `select `+lotColumns+` from billing_credit_lots
		where org_id = $1 and expires_at > $2 order by expires_at, id`, orgID, after)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (billing.CreditLot, error) { return scanLot(row) })
}

// lockCredits は使用量 evs に充てられるかもしれない、残りのあるクレジットをロックして読む。ID の順にロックするので、
// 同時に記録してもデッドロックしない。
func lockCredits(ctx context.Context, tx pgx.Tx, evs []billing.MeterEvent) ([]*billing.CreditLot, error) {
	if len(evs) == 0 {
		return nil, nil
	}
	var orgs []string
	first := evs[0].OccurredAt
	for _, e := range evs {
		if !slices.Contains(orgs, e.OrgID) {
			orgs = append(orgs, e.OrgID)
		}
		if e.OccurredAt.Before(first) {
			first = e.OccurredAt
		}
	}
	rows, err := tx.Query(ctx, `select `+lotColumns+` from billing_credit_lots
		where org_id = any($1) and expires_at > $2 and units > used + revoked order by id for update`, orgs, first)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*billing.CreditLot, error) {
		l, err := scanLot(row)
		return &l, err
	})
}

// useCredits は、新しく記録した使用量に、ロックしたクレジットを充てる。
func useCredits(ctx context.Context, tx pgx.Tx, lots []*billing.CreditLot, evs []billing.MeterEvent, out []billing.MeterEventResult) error {
	if len(lots) == 0 {
		return nil
	}
	var b pgx.Batch
	for i, e := range evs {
		if !out[i].Added {
			continue
		}
		for _, u := range billing.AllocateCredits(lots, e) {
			out[i].CreditUnits += u.Units
			b.Queue(`update billing_credit_lots set used = used + $2 where id = $1`, u.LotID, u.Units)
			b.Queue(`insert into billing_credit_uses (lot_id, org_id, event_id, units, used_at) values ($1, $2, $3, $4, $5)`,
				u.LotID, u.OrgID, u.EventID, u.Units, e.OccurredAt)
		}
		if out[i].CreditUnits > 0 {
			b.Queue(`update billing_meter_events set credit_units = $3 where org_id = $1 and event_id = $2`, e.OrgID, e.EventID, out[i].CreditUnits)
		}
	}
	if b.Len() == 0 {
		return nil
	}
	return tx.SendBatch(ctx, &b).Close()
}
