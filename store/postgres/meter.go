package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/imohiyoko/billing"
)

func (s *Store) MeterSubscriptions(ctx context.Context, f billing.MeterSubscriptionFilter) ([]billing.Subscription, error) {
	if f.Meter == "" {
		return nil, nil
	}
	rows, err := s.Pool.Query(ctx, `select `+subColumns+` from billing_subscriptions
		where meter <> '' and meter = $1 and ($2 = '' or org_id = $2) and ($3 = '' or provider = $3) and ($4 = '' or customer_id = $4)
		order by id`, f.Meter, f.OrgID, f.Provider, f.CustomerID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (billing.Subscription, error) { return scanSub(row) })
}

func (s *Store) AddMeterEvents(ctx context.Context, evs []billing.MeterEvent) ([]billing.MeterEventResult, error) {
	out := make([]billing.MeterEventResult, len(evs))
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		// 先にクレジットをロックする。同じ残高を 2 つの使用量に充てない
		lots, err := lockCredits(ctx, tx, evs)
		if err != nil {
			return err
		}
		var b pgx.Batch
		now := s.now()
		for i, e := range evs {
			b.Queue(`insert into billing_meter_events
				(org_id, event_id, subscription_id, meter, operation, quantity, units, occurred_at, recorded_at)
				values ($1, $2, $3, $4, $5, $6, $7, $8, $9) on conflict do nothing`,
				e.OrgID, e.EventID, e.SubscriptionID, e.Meter, e.Operation, e.Quantity, e.Units, e.OccurredAt, now,
			).Exec(func(tag pgconn.CommandTag) error {
				out[i].Added = tag.RowsAffected() == 1
				return nil
			})
		}
		if err := tx.SendBatch(ctx, &b).Close(); err != nil {
			return err
		}
		return useCredits(ctx, tx, lots, evs, out)
	})
	return out, err
}

func (s *Store) BuildMeterReports(ctx context.Context, before time.Time) error {
	// 選んだ行はロックし、ほかで処理中の行は飛ばすので、何台で動かしても 1 件の使用量は 1 つの報告にだけ入る
	_, err := s.Pool.Exec(ctx, `
		with picked as materialized (
			select org_id, event_id, subscription_id, meter, units - credit_units as units, occurred_at,
				date_trunc('minute', occurred_at) as minute
			from billing_meter_events where report_id is null and subscription_id <> '' and units > credit_units and occurred_at < $1
			for update skip locked
		), groups as materialized (
			select gen_random_uuid()::text as id, subscription_id, meter, minute, sum(units)::bigint as units, max(occurred_at) as occurred_at
			from picked group by subscription_id, meter, minute
		), made as (
			insert into billing_meter_reports (id, subscription_id, meter, units, occurred_at, next_attempt_at, created_at)
			select id, subscription_id, meter, units, occurred_at, $2, $2 from groups
		)
		update billing_meter_events e set report_id = g.id
		from picked p join groups g using (subscription_id, meter, minute)
		where e.org_id = p.org_id and e.event_id = p.event_id`, before, s.now())
	return err
}

func (s *Store) ClaimMeterReports(ctx context.Context, lease time.Duration, limit int) ([]billing.MeterReport, error) {
	now := s.now()
	rows, err := s.Pool.Query(ctx, `
		with due as materialized (
			select id, maybe_sent_at from billing_meter_reports
			where state = 'pending' and next_attempt_at <= $1
			order by next_attempt_at, occurred_at limit $3 for update skip locked
		)
		update billing_meter_reports r set next_attempt_at = $2, maybe_sent_at = coalesce(r.maybe_sent_at, $1)
		from due where r.id = due.id
		returning r.id, r.subscription_id, r.meter, r.units, r.occurred_at, due.maybe_sent_at`, now, now.Add(lease), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (billing.MeterReport, error) {
		var r billing.MeterReport
		err := row.Scan(&r.ID, &r.SubscriptionID, &r.Meter, &r.Units, &r.OccurredAt, &r.MaybeSentAt)
		r.OccurredAt = r.OccurredAt.UTC()
		return r, err
	})
}

func (s *Store) SettleMeterReport(ctx context.Context, id string, state billing.ReportState, maybeSentAt *time.Time, cause string) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var attempts int
		if err := tx.QueryRow(ctx, `select attempts from billing_meter_reports where id = $1 for update`, id).Scan(&attempts); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `update billing_meter_reports set state = $2, maybe_sent_at = $3, last_error = $4,
			attempts = $5, next_attempt_at = $6 where id = $1`,
			id, string(state), maybeSentAt, cause, attempts+1, s.now().Add(billing.Backoff(attempts+1)))
		return err
	})
}

func (s *Store) MeterTotals(ctx context.Context, f billing.MeterTotalFilter) ([]billing.MeterTotal, error) {
	rows, err := s.Pool.Query(ctx, `
		select e.meter, e.operation, sum(e.quantity)::bigint, sum(e.units)::bigint,
			sum(e.credit_units)::bigint, coalesce(sum(e.units - e.credit_units) filter (where e.subscription_id = ''), 0)::bigint,
			coalesce(sum(e.units - e.credit_units) filter (where r.state = 'sent'), 0)::bigint,
			coalesce(sum(e.units - e.credit_units) filter (where r.state = 'dead'), 0)::bigint
		from billing_meter_events e left join billing_meter_reports r on r.id = e.report_id
		where e.org_id = $1 and e.occurred_at >= $2 and e.occurred_at < $3
		group by e.meter, e.operation order by e.meter collate "C", e.operation collate "C"`, f.OrgID, f.From, f.To)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (billing.MeterTotal, error) {
		var t billing.MeterTotal
		return t, row.Scan(&t.Meter, &t.Operation, &t.Quantity, &t.Units, &t.CreditUnits, &t.UncoveredUnits, &t.SentUnits, &t.DeadUnits)
	})
}
