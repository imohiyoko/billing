// Package postgres は PostgreSQL に記録を持つ billing.Store。
//
// 表は billing_ で始まる名前にし、Migrate で作る。同じ契約の更新は、トランザクションの中のアドバイザリーロックで
// 1 本ずつにする。
package postgres

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/imohiyoko/billing"
)

//go:embed schema.sql
var schema string

// Store は billing.Store を満たす。
type Store struct {
	Pool *pgxpool.Pool
	Now  func() time.Time
}

// Open は url の PostgreSQL につなぎ、表を作る。
func Open(ctx context.Context, url string) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	s := &Store{Pool: pool}
	if err := s.Migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// Migrate は表が無ければ作る。何度呼んでもよい。
func (s *Store) Migrate(ctx context.Context) error {
	_, err := s.Pool.Exec(ctx, schema)
	if err != nil {
		return fmt.Errorf("postgres: migrate: %w", err)
	}
	return nil
}

// Close はつなぎを閉じる。
func (s *Store) Close() { s.Pool.Close() }

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

const subColumns = `id, provider, provider_id, customer_id, org_id, payer_org_id, plan_id, seats, machine_seats, status, ends_at,
	last_event_at, plans, meter`

func scanSub(row pgx.Row) (billing.Subscription, error) {
	var sub billing.Subscription
	var status string
	var plans []byte
	err := row.Scan(&sub.ID, &sub.Provider, &sub.ProviderID, &sub.CustomerID, &sub.OrgID, &sub.PayerOrgID,
		&sub.PlanID, &sub.Seats, &sub.MachineSeats, &status, &sub.EndsAt, &sub.LastEventAt, &plans, &sub.Meter)
	if err == nil {
		err = json.Unmarshal(plans, &sub.Plans)
	}
	sub.Status = billing.Status(status)
	if sub.EndsAt != nil {
		t := sub.EndsAt.UTC()
		sub.EndsAt = &t
	}
	sub.LastEventAt = sub.LastEventAt.UTC()
	return sub, err
}

func (s *Store) Update(ctx context.Context, eventID, subID string,
	fn func(billing.Subscription, bool) (billing.Subscription, []billing.Op, error)) (dup bool, err error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() {
		if err != nil || dup {
			_ = tx.Rollback(ctx)
		}
	}()
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1, 0))`, "billing:sub:"+subID); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `insert into billing_events (id) values ($1) on conflict do nothing`, eventID)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return true, nil
	}
	cur, err := scanSub(tx.QueryRow(ctx, `select `+subColumns+` from billing_subscriptions where id = $1`, subID))
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	next, ops, err := fn(cur, found)
	if err != nil {
		return false, err
	}
	plans, err := json.Marshal(next.Plans)
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `insert into billing_subscriptions (`+subColumns+`)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		on conflict (id) do update set provider = excluded.provider, provider_id = excluded.provider_id,
			customer_id = excluded.customer_id, org_id = excluded.org_id, payer_org_id = excluded.payer_org_id,
			plan_id = excluded.plan_id, seats = excluded.seats, machine_seats = excluded.machine_seats, status = excluded.status, ends_at = excluded.ends_at,
			last_event_at = excluded.last_event_at, plans = excluded.plans, meter = excluded.meter`,
		subID, next.Provider, next.ProviderID, next.CustomerID, next.OrgID, next.PayerOrgID, next.PlanID, next.Seats,
		next.MachineSeats, string(next.Status), next.EndsAt, next.LastEventAt, plans, next.Meter)
	if err != nil {
		return false, err
	}
	for _, r := range next.Refs {
		if err := addRef(ctx, tx, r, billing.OwnerSubscription, subID); err != nil {
			return false, err
		}
	}
	if next.PayerOrgID != "" {
		if err := addCustomer(ctx, tx, next.PayerOrgID, next.CustomerRefs); err != nil {
			return false, err
		}
	}
	for _, op := range ops {
		payload, err := json.Marshal(op)
		if err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `insert into billing_outbox (key, source_ref, kind, payload, next_attempt_at, created_at)
			values ($1, $2, $3, $4, $5, $5)`, op.Key, op.SourceRef, string(op.Kind), payload, s.now()); err != nil {
			return false, err
		}
	}
	return false, tx.Commit(ctx)
}

// addCustomer は顧客を無ければ作り、外部の ID を付ける。
func addCustomer(ctx context.Context, tx pgx.Tx, orgID string, refs []billing.ExternalRef) error {
	if _, err := tx.Exec(ctx, `insert into billing_customers (org_id) values ($1) on conflict do nothing`, orgID); err != nil {
		return err
	}
	for _, r := range refs {
		if err := addRef(ctx, tx, r, billing.OwnerCustomer, orgID); err != nil {
			return err
		}
	}
	return nil
}

func addRef(ctx context.Context, tx pgx.Tx, r billing.ExternalRef, ownerType, ownerID string) error {
	// すでに別の持ち主に付いている ID は付け替えない（最初に付けた方を残す）
	_, err := tx.Exec(ctx, `insert into billing_external_refs (system, kind, external_id, owner_type, owner_id)
		values ($1, $2, $3, $4, $5) on conflict do nothing`, r.System, r.Kind, r.ID, ownerType, ownerID)
	return err
}

func (s *Store) refsOf(ctx context.Context, ownerType, ownerID string) ([]billing.ExternalRef, error) {
	rows, err := s.Pool.Query(ctx, `select system, kind, external_id from billing_external_refs
		where owner_type = $1 and owner_id = $2 order by system, kind, external_id`, ownerType, ownerID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (billing.ExternalRef, error) {
		var r billing.ExternalRef
		return r, row.Scan(&r.System, &r.Kind, &r.ID)
	})
}

func (s *Store) Subscription(ctx context.Context, subID string) (billing.Subscription, bool, error) {
	sub, err := scanSub(s.Pool.QueryRow(ctx, `select `+subColumns+` from billing_subscriptions where id = $1`, subID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Subscription{}, false, nil
	}
	if err != nil {
		return sub, false, err
	}
	sub.Refs, err = s.refsOf(ctx, billing.OwnerSubscription, subID)
	return sub, err == nil, err
}

func (s *Store) Customer(ctx context.Context, orgID string) (billing.Customer, bool, error) {
	var exists bool
	if err := s.Pool.QueryRow(ctx, `select exists (select 1 from billing_customers where org_id = $1)`, orgID).Scan(&exists); err != nil || !exists {
		return billing.Customer{}, false, err
	}
	refs, err := s.refsOf(ctx, billing.OwnerCustomer, orgID)
	return billing.Customer{OrgID: orgID, Refs: refs}, err == nil, err
}

func (s *Store) FindRef(ctx context.Context, ref billing.ExternalRef) (billing.Owner, bool, error) {
	var o billing.Owner
	err := s.Pool.QueryRow(ctx, `select owner_type, owner_id from billing_external_refs
		where system = $1 and kind = $2 and external_id = $3`, ref.System, ref.Kind, ref.ID).Scan(&o.Type, &o.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, false, nil
	}
	return o, err == nil, err
}

func (s *Store) Subscriptions(ctx context.Context, after string, limit int) ([]billing.Subscription, error) {
	rows, err := s.Pool.Query(ctx, `select `+subColumns+` from billing_subscriptions where id > $1 order by id limit $2`,
		after, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (billing.Subscription, error) { return scanSub(row) })
}

func (s *Store) OrgSubscriptions(ctx context.Context, orgID string) ([]billing.Subscription, error) {
	rows, err := s.Pool.Query(ctx, `select `+subColumns+` from billing_subscriptions where org_id = $1 order by id collate "C"`, orgID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (billing.Subscription, error) { return scanSub(row) })
}

func (s *Store) HasPending(ctx context.Context, subID, dest string) (bool, error) {
	var ok bool
	err := s.Pool.QueryRow(ctx, `select exists (select 1 from billing_outbox
		where not dead and source_ref = $1 and coalesce(payload->>'Dest', '') = $2)`, subID, dest).Scan(&ok)
	return ok, err
}

func (s *Store) EndingBy(ctx context.Context, t time.Time) ([]billing.Subscription, error) {
	rows, err := s.Pool.Query(ctx, `select `+subColumns+` from billing_subscriptions
		where ends_at is not null and ends_at <= $1 and status <> $2 order by id`, t, string(billing.StatusEnded))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (billing.Subscription, error) { return scanSub(row) })
}

func (s *Store) Pending(ctx context.Context, limit int) ([]billing.Op, error) {
	// 同じ契約の前の操作が待ちなら後ろも出さないので、待ちのものも含めて順に読み、ここで選ぶ
	rows, err := s.Pool.Query(ctx, `select seq, payload, next_attempt_at from billing_outbox
		where not dead order by seq limit $1`, limit*4)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.now()
	held := map[string]bool{}
	var out []billing.Op
	for rows.Next() {
		var seq int64
		var payload []byte
		var next time.Time
		if err := rows.Scan(&seq, &payload, &next); err != nil {
			return nil, err
		}
		if len(out) >= limit {
			continue
		}
		var op billing.Op
		if err := json.Unmarshal(payload, &op); err != nil {
			return nil, err
		}
		if held[op.HoldKey()] {
			continue
		}
		if next.After(now) {
			held[op.HoldKey()] = true
			continue
		}
		op.Seq = seq
		op.CreatedAt = op.CreatedAt.UTC()
		out = append(out, op)
	}
	return out, rows.Err()
}

func (s *Store) Done(ctx context.Context, seq int64) error {
	_, err := s.Pool.Exec(ctx, `delete from billing_outbox where seq = $1`, seq)
	return err
}

func (s *Store) Retry(ctx context.Context, seq int64, cause string) error {
	var attempts int
	err := s.Pool.QueryRow(ctx, `update billing_outbox set attempts = attempts + 1, last_error = $2
		where seq = $1 returning attempts`, seq, cause).Scan(&attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.Pool.Exec(ctx, `update billing_outbox set next_attempt_at = $2 where seq = $1`,
		seq, s.now().Add(billing.Backoff(attempts)))
	return err
}

func (s *Store) Dead(ctx context.Context, seq int64, cause string) error {
	_, err := s.Pool.Exec(ctx, `update billing_outbox set dead = true, last_error = $2 where seq = $1`, seq, cause)
	return err
}
