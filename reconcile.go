package billing

import (
	"context"
	"fmt"
	"time"
)

// 突き合わせ（reconcile）は、Webhook の取りこぼしや反映の失敗で生まれたずれを見つけて直す。
//
//   - 決済サービスとの突き合わせ: 決済サービスの契約の一覧を読み、billing の記録と違うものを、イベントと同じ道で直す。
//   - 反映先との突き合わせ: 反映先の利用権を読み、billing の記録と違うものに、直す操作を積む。
//
// どちらも、決済サービスや反映先のアダプタが読む機能を持つときだけ使える。

// SubscriptionLister は契約の一覧を読める決済サービス。
type SubscriptionLister interface {
	Name() string
	// ListSubscriptions は決済サービスの契約を全部読み、1 件ずつ fn に渡す。EventID と OccurredAt は呼ぶ側が埋める。
	// 1 件だけ読めない契約は err 付きで渡し、一覧を続ける。一覧そのものが読めないときは error を返す。
	ListSubscriptions(ctx context.Context, fn func(snap Snapshot, err error)) error
}

// SinkEntitlement は反映先にある、billing が付けた利用権。
type SinkEntitlement struct {
	SourceRef string // billing の契約 ID
	PlanID    string
	Seats     int
	// MachineSeats は買い足したサービスアカウントの枠の数
	MachineSeats int
	Status       Status // StatusActive、StatusSuspended、StatusEnded
	// SuspendReason は止めた理由。billing が止めたものは ReasonUnpaid。それ以外は人が止めたものとして再開しない
	SuspendReason string
}

// SinkReader は利用権を読める反映先。
type SinkReader interface {
	// Entitlements は Org orgID に billing が付けた利用権を返す（終えたものも含めてよい）。
	Entitlements(ctx context.Context, orgID string) ([]SinkEntitlement, error)
}

// ReconcileReport は突き合わせの結果。
type ReconcileReport struct {
	Checked int      // 見た契約の数
	Fixed   int      // 直した（直す操作を積んだ）契約の数
	Missing []string // billing では使える状態なのに、決済サービスの一覧に無かった契約（人が見る）
	Held    []string // 反映先で人が終えた・止めた利用権なので、直さなかった契約（人が見る）
	Errors  []string // 見られなかった契約と理由
}

func (r *ReconcileReport) fail(id string, err error) {
	r.Errors = append(r.Errors, fmt.Sprintf("%s: %v", id, err))
}

// listedAt は、これから読む一覧の時刻を返す。イベントの時刻は秒までなので、秒に切り捨てて揃える。切り捨てないと、
// 一覧を読んだ後の、同じ秒のうちに起きたイベントを、古いものとして捨ててしまう。
func (s *Service) listedAt() time.Time { return s.now().Truncate(time.Second) }

// ReconcileProvider は決済サービス p の契約の一覧で billing の記録を直す。
//
// 記録と違う契約は、一覧を読み始めた時刻のスナップショットとして Apply する。その後に届いたイベントの方が新しいので、
// そちらが勝つ。記録に無い契約は、使える状態のもの（取りこぼした開始）だけを取り込む。
// billing では使える状態なのに一覧に無い契約は、消されたのか読み損ねたのか分からないので、直さずに Missing で返す。
func (s *Service) ReconcileProvider(ctx context.Context, p SubscriptionLister) (ReconcileReport, error) {
	var rep ReconcileReport
	start := s.listedAt()
	seen := map[string]bool{}
	err := p.ListSubscriptions(ctx, func(snap Snapshot, err error) {
		if err != nil {
			rep.fail(p.Name(), err)
			return
		}
		snap.Provider = p.Name()
		id := SubscriptionID(snap.Provider, snap.SubscriptionID)
		seen[id] = true
		rep.Checked++
		fixed, err := s.reconcileSnapshot(ctx, snap, start)
		if err != nil {
			rep.fail(id, err)
		} else if fixed {
			rep.Fixed++
		}
	})
	if err != nil {
		return rep, err
	}
	after := ""
	for {
		subs, err := s.Store.Subscriptions(ctx, after, 200)
		if err != nil {
			return rep, err
		}
		if len(subs) == 0 {
			break
		}
		for _, sub := range subs {
			if sub.Provider == p.Name() && !seen[sub.ID] && (sub.Status == StatusActive || sub.Status == StatusSuspended) {
				rep.Missing = append(rep.Missing, sub.ID)
			}
		}
		after = subs[len(subs)-1].ID
	}
	return rep, nil
}

func (s *Service) reconcileSnapshot(ctx context.Context, snap Snapshot, at time.Time) (bool, error) {
	id := SubscriptionID(snap.Provider, snap.SubscriptionID)
	rec, found, err := s.Store.Subscription(ctx, id)
	if err != nil {
		return false, err
	}
	if !found {
		if snap.State == SubPending || snap.State == SubEnded {
			return false, nil // 始まっていない契約と、記録に無いまま終わった契約は取り込まない
		}
	} else {
		t, err := s.termsOf(snap)
		if err != nil {
			return false, err
		}
		next, ops, err := plan(rec, snap, t)
		if err != nil {
			return false, err
		}
		if len(ops) == 0 && next.Status == rec.Status && next.PlanID == rec.PlanID && next.Seats == rec.Seats &&
			next.MachineSeats == rec.MachineSeats && next.Meter == rec.Meter && sameTime(next.EndsAt, rec.EndsAt) {
			return false, nil // 記録と同じ
		}
	}
	snap.EventID = fmt.Sprintf("reconcile:%d:%s", s.now().UnixNano(), snap.SubscriptionID)
	snap.OccurredAt = at
	if err := s.Apply(ctx, snap); err != nil {
		return false, err
	}
	return true, nil
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// ReconcileSink は反映先 r の利用権を billing の記録に合わせる。違うものには直す操作を積み、Dispatch が送る。
// 反映先への操作が待ちになっている契約は、送り終えれば合うはずなので見ない。
// 反映先で人が終えた・止めた利用権は直さず、Held で返す。
func (s *Service) ReconcileSink(ctx context.Context, r SinkReader) (ReconcileReport, error) {
	var rep ReconcileReport
	cache := map[string][]SinkEntitlement{}
	after := ""
	for {
		subs, err := s.Store.Subscriptions(ctx, after, 200)
		if err != nil {
			return rep, err
		}
		if len(subs) == 0 {
			break
		}
		for _, sub := range subs {
			if sub.Status == StatusNone || sub.OrgID == "" {
				continue
			}
			rep.Checked++
			fixed, err := s.reconcileSub(ctx, r, sub, cache, &rep)
			if err != nil {
				rep.fail(sub.ID, err)
			} else if fixed {
				rep.Fixed++
			}
		}
		after = subs[len(subs)-1].ID
	}
	return rep, nil
}

func (s *Service) reconcileSub(ctx context.Context, r SinkReader, rec Subscription, cache map[string][]SinkEntitlement, rep *ReconcileReport) (bool, error) {
	pending, err := s.Store.HasPending(ctx, rec.ID, "")
	if err != nil || pending {
		return false, err
	}
	ents, ok := cache[rec.OrgID]
	if !ok {
		ents, err = r.Entitlements(ctx, rec.OrgID)
		if err != nil {
			return false, err
		}
		cache[rec.OrgID] = ents
	}
	ops, held := repairOps(rec, ents)
	if held {
		rep.Held = append(rep.Held, rec.ID)
	}
	if len(ops) == 0 {
		return false, nil
	}
	now := s.now()
	eventID := fmt.Sprintf("repair:%d:%s", now.UnixNano(), rec.ID)
	changed := false
	_, err = s.Store.Update(ctx, eventID, rec.ID, func(cur Subscription, found bool) (Subscription, []Op, error) {
		// 読んでから記録が変わっていたら、その変更の操作が合わせるので何もしない
		if !found || !cur.LastEventAt.Equal(rec.LastEventAt) || cur.Status != rec.Status || cur.PlanID != rec.PlanID ||
			cur.Seats != rec.Seats || cur.MachineSeats != rec.MachineSeats {
			return cur, nil, nil
		}
		for i := range ops {
			ops[i].Key = fmt.Sprintf("%s:%d", eventID, i)
			ops[i].CreatedAt = now
		}
		changed = true
		return cur, ops, nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// repairOps は反映先の利用権 ents を記録 rec に合わせる操作を返す。
// 人が終えた（billing が終えていないのに終わっている）利用権を付け直す操作と、人が止めた（未払い以外の理由の）利用権を
// 再開する操作は出さず、held = true を返す。
func repairOps(rec Subscription, ents []SinkEntitlement) (ops []Op, held bool) {
	op := func(kind OpKind, planID string) Op {
		return Op{SourceRef: rec.ID, Kind: kind, OrgID: rec.OrgID, PayerOrgID: rec.PayerOrgID, PlanID: planID, Seats: rec.Seats,
			MachineSeats: rec.MachineSeats}
	}
	suspend := func() Op {
		o := op(OpSuspend, rec.PlanID)
		o.Reason = ReasonUnpaid
		return o
	}
	var cur *SinkEntitlement
	endedHere := false
	for i, e := range ents {
		if e.SourceRef != rec.ID {
			continue
		}
		if e.Status == StatusEnded {
			if e.PlanID == rec.PlanID {
				endedHere = true
			}
			continue
		}
		if e.PlanID == rec.PlanID && rec.Status != StatusEnded {
			cur = &ents[i]
			continue
		}
		// 終えたはずの利用権（プランの変更の残りや、終えた契約のもの）
		ops = append(ops, op(OpEnd, e.PlanID))
	}
	switch rec.Status {
	case StatusActive, StatusSuspended:
		if cur == nil {
			if endedHere {
				return ops, true // 人が終えた
			}
			// 付けてから終える順にするため、古いものを終える操作より前に置く
			fix := []Op{op(OpGrant, rec.PlanID)}
			if rec.Status == StatusSuspended {
				fix = append(fix, suspend())
			}
			return append(fix, ops...), false
		}
		if (rec.Seats > 0 && cur.Seats != rec.Seats) || cur.MachineSeats != rec.MachineSeats {
			ops = append(ops, op(OpSetSeats, rec.PlanID))
		}
		switch {
		case rec.Status == StatusSuspended && cur.Status == StatusActive:
			ops = append(ops, suspend())
		case rec.Status == StatusActive && cur.Status == StatusSuspended:
			if cur.SuspendReason != ReasonUnpaid {
				return ops, true // 人が止めた
			}
			ops = append(ops, op(OpResume, rec.PlanID))
		}
	}
	return ops, false
}
