package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

// Catalog は決済サービスの価格をプランに変える。
type Catalog interface {
	// Plan は決済サービス provider の価格 priceID に対応するプランの ID を返す。
	Plan(provider, priceID string) (string, bool)
}

// MachineCatalog は、プランに足すサービスアカウントの枠の価格も引ける Catalog。
type MachineCatalog interface {
	// MachinePlan は決済サービス provider の価格 priceID が、どのプランのサービスアカウントの枠の価格かを返す。
	MachinePlan(provider, priceID string) (string, bool)
}

// ErrUnknownPrice は Catalog に無い価格の契約を受け取った。設定を直してから決済サービスに再送させる。
var ErrUnknownPrice = errors.New("billing: price is not in the catalog")

// ErrItems は契約の品目の組み合わせが合わない（本体が 1 つでない、別のプランの枠の品目など）。
var ErrItems = errors.New("billing: subscription items do not match the catalog")

// terms は契約の品目を Catalog で読んだ中身。
type terms struct {
	PlanID       string
	Seats        int
	MachineSeats int
	Meter        string // 従量の品目のメーター
}

// termsOf は契約の品目を Catalog で読む。本体（プランそのものの価格）がちょうど 1 つと、そのプランのサービスアカウントの枠の
// 品目と従量の品目がそれぞれ多くて 1 つ、であること。枠の品目が無ければ、契約のメタデータの数（snap.MachineSeats）を使う。
// 始まっていない契約と終わった契約は、価格が設定から消えていても処理できる（終えるのは記録のプランで行う）ので、そのときは
// 誤りにせず空のプランを返す。
func (s *Service) termsOf(snap Snapshot) (terms, error) {
	t := terms{MachineSeats: snap.MachineSeats}
	mc, _ := s.Catalog.(MachineCatalog)
	uc, _ := s.Catalog.(MeterCatalog)
	var bases, machines, usages int
	var machinePlan, usagePlan string
	var unknown []string
	for _, it := range snap.Items() {
		if plan, ok := s.Catalog.Plan(snap.Provider, it.PriceID); ok {
			t.PlanID, t.Seats = plan, it.Quantity
			bases++
			continue
		}
		if mc != nil {
			if plan, ok := mc.MachinePlan(snap.Provider, it.PriceID); ok {
				machinePlan, t.MachineSeats = plan, it.Quantity
				machines++
				continue
			}
		}
		if uc != nil {
			if plan, meter, ok := uc.UsagePlan(snap.Provider, it.PriceID); ok {
				usagePlan, t.Meter = plan, meter
				usages++
				continue
			}
		}
		unknown = append(unknown, it.PriceID)
	}
	if snap.State == SubPending || snap.State == SubEnded {
		if bases != 1 {
			t.PlanID = ""
		}
		return t, nil
	}
	switch {
	case len(unknown) > 0:
		return t, fmt.Errorf("%w: %s %s", ErrUnknownPrice, snap.Provider, strings.Join(unknown, ","))
	case bases != 1:
		return t, fmt.Errorf("%w: %s has %d plan items", ErrItems, snap.SubscriptionID, bases)
	case machines > 1:
		return t, fmt.Errorf("%w: %s has %d service account items", ErrItems, snap.SubscriptionID, machines)
	case machines == 1 && machinePlan != t.PlanID:
		return t, fmt.Errorf("%w: %s: service account item is for plan %s, not %s", ErrItems, snap.SubscriptionID, machinePlan, t.PlanID)
	case usages > 1:
		return t, fmt.Errorf("%w: %s has %d usage items", ErrItems, snap.SubscriptionID, usages)
	case usages == 1 && usagePlan != t.PlanID:
		return t, fmt.Errorf("%w: %s: usage item is for plan %s, not %s", ErrItems, snap.SubscriptionID, usagePlan, t.PlanID)
	}
	return t, nil
}

// ErrNoOrg は利用権を付ける相手が契約のメタデータに無い。
var ErrNoOrg = errors.New("billing: subscription has no org_id metadata")

// Service は契約のスナップショットを操作に変え、反映先に送る。
type Service struct {
	Store   Store
	Catalog Catalog
	Sink    Sink
	CRM     CRM // nil なら営業側には送らない
	// Issuer は、決済サービスが請求書を出さない支払いの請求書を billing が発行するときの発行者。nil なら発行しない
	Issuer *Issuer
	Logger *slog.Logger
	Now    func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// SubscriptionReader は契約を 1 件読める決済サービス。
type SubscriptionReader interface {
	// ReadSubscription は契約の今の状態を読む。EventID と OccurredAt は呼ぶ側が埋める。
	// 読む設定（API キー）が無ければ ErrUnsupported、契約が無ければ ErrNotFound を包んで返す。
	ReadSubscription(ctx context.Context, id string) (Snapshot, error)
}

// errSameTime は、記録と同じ時刻のスナップショットなので、どちらが新しいか分からない。
var errSameTime = errors.New("billing: cannot tell which snapshot is newer")

// reread は、記録と同じ時刻のスナップショットの代わりに、決済サービスから読み直した契約の今の状態を反映するときの条件。
type reread struct {
	base  Subscription // 読む前の記録。書くときに変わっていれば、読んだ状態の方が古いかもしれないので反映しない
	since time.Time    // プランが変わっていたときの、変わった時刻（分かるのは読んだ時刻まで）
}

// ApplyFrom は Apply と同じ。イベントの時刻は秒までで、届く順も決まっていないので、記録と同じ時刻のイベントでは
// どちらが新しいか分からない。そのときは決済サービス p から契約の今の状態を読んで反映する。
func (s *Service) ApplyFrom(ctx context.Context, p any, snap Snapshot) error {
	r, ok := p.(SubscriptionReader)
	if !ok {
		return s.Apply(ctx, snap)
	}
	id := SubscriptionID(snap.Provider, snap.SubscriptionID)
	var err error
	for range 3 { // 読んでいる間に記録が変わったら、読み直す
		base, _, serr := s.Store.Subscription(ctx, id)
		if serr != nil {
			return serr
		}
		if err = s.apply(ctx, snap, true, nil); !errors.Is(err, errSameTime) {
			return err
		}
		at := s.now().UTC()
		cur, rerr := r.ReadSubscription(ctx, snap.SubscriptionID)
		switch {
		case errors.Is(rerr, ErrUnsupported) || errors.Is(rerr, ErrNotFound):
			return s.Apply(ctx, snap) // 読めないので、後から届いた方を使う
		case rerr != nil:
			return rerr
		}
		cur.Provider, cur.EventID, cur.OccurredAt = snap.Provider, snap.EventID, snap.OccurredAt
		re := &reread{base: base, since: at}
		if was, terr := s.termsOf(snap); terr == nil {
			if now, terr := s.termsOf(cur); terr == nil && now.PlanID == was.PlanID {
				re.since = snap.OccurredAt.UTC() // イベントのときから同じプランだった
			}
		}
		if err = s.apply(ctx, cur, false, re); !errors.Is(err, errSameTime) {
			return err
		}
	}
	return err // 決済サービスに再送させる
}

// Apply はスナップショットを契約に反映し、反映先に送る操作を積む。送るのは Dispatch。
func (s *Service) Apply(ctx context.Context, snap Snapshot) error {
	return s.apply(ctx, snap, false, nil)
}

// sameRecord は、契約の記録の、スナップショットで変わる所が同じかを返す。
func sameRecord(a, b Subscription) bool {
	return a.LastEventAt.Equal(b.LastEventAt) && a.Status == b.Status && a.PlanID == b.PlanID && a.Seats == b.Seats &&
		a.MachineSeats == b.MachineSeats && a.Meter == b.Meter && sameTime(a.EndsAt, b.EndsAt)
}

// apply は Apply の中身。strict なら、記録と同じ時刻のスナップショットは反映せずに errSameTime を返す。
func (s *Service) apply(ctx context.Context, snap Snapshot, strict bool, re *reread) error {
	t, err := s.termsOf(snap)
	if err != nil {
		return err
	}
	subID := SubscriptionID(snap.Provider, snap.SubscriptionID)
	now := s.now()
	_, err = s.Store.Update(ctx, snap.Provider+":"+snap.EventID, subID,
		func(sub Subscription, found bool) (Subscription, []Op, error) {
			if found && snap.OccurredAt.Before(sub.LastEventAt) {
				return sub, nil, nil // 古いスナップショット
			}
			if strict && found && snap.OccurredAt.Equal(sub.LastEventAt) {
				return sub, nil, errSameTime
			}
			if re != nil && !sameRecord(sub, re.base) {
				return sub, nil, errSameTime
			}
			if !found {
				sub = Subscription{ID: subID, Provider: snap.Provider, ProviderID: snap.SubscriptionID}
			}
			confirmed := sub.LastEventAt
			sub.CustomerID = snap.CustomerID
			sub.LastEventAt = snap.OccurredAt
			if sub.OrgID == "" {
				sub.OrgID = snap.Metadata[MetaOrgID]
				sub.PayerOrgID = snap.Metadata[MetaPayerOrgID]
				if sub.PayerOrgID == "" {
					sub.PayerOrgID = sub.OrgID
				}
			}
			next, ops, err := plan(sub, snap, t)
			if err != nil {
				return sub, nil, err
			}
			if n := len(next.Plans); next.PlanID != "" && (n == 0 || next.Plans[n-1].PlanID != next.PlanID) {
				p := PlanPeriod{PlanID: next.PlanID, Since: snap.OccurredAt.UTC()}
				if re != nil {
					p.Since = re.since
				}
				if n > 0 {
					p.After = confirmed.UTC()
				}
				next.Plans = append(slices.Clone(next.Plans), p)
			}
			next.Refs, next.CustomerRefs = refsFrom(snap)
			if s.CRM != nil {
				ops = append(ops, crmOps(ops)...)
			}
			for i := range ops {
				ops[i].Key = fmt.Sprintf("%s:%s:%d", snap.Provider, snap.EventID, i)
				ops[i].CreatedAt = now
			}
			return next, ops, nil
		})
	return err
}

// refsFrom はスナップショットから外部の ID を読む。決済サービスの顧客 ID は顧客に付ける。
func refsFrom(snap Snapshot) (sub, cust []ExternalRef) {
	if snap.CustomerID != "" {
		cust = append(cust, ExternalRef{System: snap.Provider, Kind: "customer", ID: snap.CustomerID})
	}
	keys := make([]string, 0, len(snap.Metadata))
	for k := range snap.Metadata {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v := snap.Metadata[k]
		if v == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(k, MetaCustomerRef); ok {
			if sys, kind, ok := strings.Cut(rest, "."); ok && sys != "" && kind != "" {
				cust = append(cust, ExternalRef{System: sys, Kind: kind, ID: v})
			}
		} else if rest, ok := strings.CutPrefix(k, MetaSubscriptionRef); ok {
			if sys, kind, ok := strings.Cut(rest, "."); ok && sys != "" && kind != "" {
				sub = append(sub, ExternalRef{System: sys, Kind: kind, ID: v})
			}
		}
	}
	return sub, cust
}

// plan は今の記録 sub とスナップショット（品目を読んだ中身 t）から、次の記録と送る操作を決める。
func plan(sub Subscription, snap Snapshot, t terms) (Subscription, []Op, error) {
	var ops []Op
	planID := t.PlanID
	op := func(kind OpKind, planID string) Op {
		return Op{SourceRef: sub.ID, Kind: kind, OrgID: sub.OrgID, PayerOrgID: sub.PayerOrgID,
			PlanID: planID, Seats: t.Seats, MachineSeats: t.MachineSeats}
	}
	// 一時停止は購入の取り消しではないので、そのときの数をそのまま載せる（Webhook と営業側に伝わる）
	suspend := func() Op {
		o := op(OpSuspend, planID)
		o.Reason = ReasonUnpaid
		return o
	}
	want := StatusNone
	switch snap.State {
	case SubActive, SubCanceling:
		want = StatusActive
	case SubUnpaid:
		want = StatusSuspended
	case SubEnded:
		want = StatusEnded
	case SubPending:
		return sub, nil, nil
	}

	sub.EndsAt = nil
	if snap.State == SubCanceling && !snap.PeriodEnd.IsZero() {
		t := snap.PeriodEnd
		sub.EndsAt = &t
	}

	live := sub.Status == StatusActive || sub.Status == StatusSuspended
	switch {
	case want == StatusEnded:
		if live {
			ops = append(ops, op(OpEnd, sub.PlanID))
		}
		sub.Status = StatusEnded
		return sub, ops, nil

	case !live:
		if sub.Status == StatusEnded {
			return sub, nil, nil // 終えた契約は戻さない（決済サービスは新しい契約を作る）
		}
		if sub.OrgID == "" {
			return sub, nil, ErrNoOrg
		}
		ops = append(ops, op(OpGrant, planID))
		if want == StatusSuspended {
			ops = append(ops, suspend())
		}

	case planID != sub.PlanID:
		// プランを替えるときは、新しい利用権を付けてから古い方を終える（使えない時間を作らない）
		ops = append(ops, op(OpGrant, planID), op(OpEnd, sub.PlanID))
		if want == StatusSuspended {
			ops = append(ops, suspend())
		}

	default:
		// 人のシート数は 0 には変えない（シート制でないプラン）。サービスアカウントの枠は 0 にもできる（追加をやめる）
		if (t.Seats != sub.Seats && t.Seats > 0) || t.MachineSeats != sub.MachineSeats {
			ops = append(ops, op(OpSetSeats, planID))
		}
		switch {
		case want == StatusSuspended && sub.Status == StatusActive:
			ops = append(ops, suspend())
		case want == StatusActive && sub.Status == StatusSuspended:
			ops = append(ops, op(OpResume, planID))
		}
	}
	sub.PlanID = planID
	sub.Seats = t.Seats
	sub.MachineSeats = t.MachineSeats
	sub.Meter = t.Meter
	sub.Status = want
	return sub, ops, nil
}

// Tick は解約済みで期間の終わりを過ぎた契約の利用権を終える。
// 期間の終わりにイベントを送らない決済サービスのため。
func (s *Service) Tick(ctx context.Context) error {
	now := s.now()
	subs, err := s.Store.EndingBy(ctx, now)
	if err != nil {
		return err
	}
	for _, sub := range subs {
		eventID := fmt.Sprintf("tick:%s:%d", sub.ID, sub.EndsAt.Unix())
		_, err := s.Store.Update(ctx, eventID, sub.ID, func(cur Subscription, found bool) (Subscription, []Op, error) {
			if !found || cur.EndsAt == nil || cur.EndsAt.After(now) || cur.Status == StatusEnded {
				return cur, nil, nil
			}
			ops := []Op{{Key: eventID, SourceRef: cur.ID, Kind: OpEnd, OrgID: cur.OrgID, PayerOrgID: cur.PayerOrgID,
				PlanID: cur.PlanID, Seats: cur.Seats, MachineSeats: cur.MachineSeats, CreatedAt: now}}
			if s.CRM != nil {
				crm := crmOps(ops)
				for i := range crm {
					crm[i].Key = eventID + ":crm"
				}
				ops = append(ops, crm...)
			}
			cur.Status = StatusEnded
			return cur, ops, nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Dispatch は積んである操作を反映先と営業側に送る。同じ契約・同じ送り先の操作は順番に送り、失敗したらその残りは
// 次回に回す。営業側が落ちていても、利用権の反映は止めない。
// 送り終えた数を返す。
func (s *Service) Dispatch(ctx context.Context) (int, error) {
	ops, err := s.Store.Pending(ctx, 100)
	if err != nil {
		return 0, err
	}
	blocked := map[string]bool{}
	sent := 0
	for _, op := range ops {
		if blocked[op.HoldKey()] {
			continue
		}
		var err error
		switch {
		case op.Dest == DestCRM && s.CRM == nil:
			s.log().Warn("billing: CRM is not configured; dropping CRM event", "key", op.Key)
		case op.Dest == DestCRM:
			err = s.notifyCRM(ctx, op)
		default:
			err = s.Sink.Apply(ctx, op)
		}
		var perm *PermanentError
		switch {
		case err == nil:
			if err := s.Store.Done(ctx, op.Seq); err != nil {
				return sent, err
			}
			sent++
		case errors.As(err, &perm):
			s.log().Error("billing: operation dropped", "key", op.Key, "kind", op.Kind, "subscription", op.SourceRef, "err", err)
			if err := s.Store.Dead(ctx, op.Seq, err.Error()); err != nil {
				return sent, err
			}
		default:
			s.log().Warn("billing: operation will be retried", "key", op.Key, "kind", op.Kind, "subscription", op.SourceRef, "err", err)
			blocked[op.HoldKey()] = true
			if err := s.Store.Retry(ctx, op.Seq, err.Error()); err != nil {
				return sent, err
			}
		}
	}
	return sent, nil
}
