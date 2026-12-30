package billing_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

// subReader は契約の今の状態を返す決済サービス。
type subReader struct {
	cur   billing.Snapshot
	err   error
	reads int
	hook  func() // 読んでいる間に起きること
}

func (r *subReader) ReadSubscription(context.Context, string) (billing.Snapshot, error) {
	r.reads++
	cur := r.cur
	if h := r.hook; h != nil {
		r.hook = nil
		h()
	}
	return cur, r.err
}

// 同じ秒の 2 つのイベントが逆の順で届いても、決済サービスの今の状態になる。
func TestApplyFromSameTime(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	snap := func(id string, qty int, at time.Time) billing.Snapshot {
		s := listed("sub_1", billing.SubActive, "price_basic", qty)
		s.Provider, s.EventID, s.OccurredAt = "stripe", id, at
		return s
	}
	for name, c := range map[string]struct {
		err    error
		seats  int
		failed bool
	}{
		"current state is read":     {nil, 5, false},
		"no API key":                {billing.ErrUnsupported, 3, false},
		"gone from the provider":    {billing.ErrNotFound, 3, false},
		"provider is not reachable": {errors.New("timeout"), 5, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			r := &subReader{cur: listed("sub_1", billing.SubActive, "price_basic", 5), err: c.err}
			if err := e.svc.ApplyFrom(ctx, r, snap("evt_new", 5, at)); err != nil || r.reads != 0 {
				t.Fatalf("first event: %v, reads = %d", err, r.reads)
			}
			old := snap("evt_old", 3, at)
			if err := e.svc.ApplyFrom(ctx, r, old); (err != nil) != c.failed || r.reads != 1 {
				t.Fatalf("same time: %v, reads = %d", err, r.reads)
			}
			if sub, _, _ := e.store.Subscription(ctx, "stripe:sub_1"); sub.Seats != c.seats {
				t.Fatalf("seats = %d, want %d", sub.Seats, c.seats)
			}
			if c.failed { // 再送で通る（処理済みにしていない）
				r.err = nil
				if err := e.svc.ApplyFrom(ctx, r, old); err != nil || r.reads != 2 {
					t.Fatalf("redelivery: %v, reads = %d", err, r.reads)
				}
			}
			// 時刻が違えば読まない
			r.reads = 0
			if err := e.svc.ApplyFrom(ctx, r, snap("evt_later", 7, at.Add(time.Second))); err != nil || r.reads != 0 {
				t.Fatalf("later event: %v, reads = %d", err, r.reads)
			}
			if sub, _, _ := e.store.Subscription(ctx, "stripe:sub_1"); sub.Seats != 7 {
				t.Fatalf("seats = %d", sub.Seats)
			}
		})
	}
}

// 読んでいる間にほかの通知が記録を変えたら、古い読み取りで上書きせずに読み直す。
func TestApplyFromRereadsWhenTheRecordChanged(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	snap := func(id string, qty int) billing.Snapshot {
		s := listed("sub_1", billing.SubActive, "price_basic", qty)
		s.Provider, s.EventID, s.OccurredAt = "stripe", id, e.now
		return s
	}
	if err := e.svc.Apply(ctx, snap("evt_1", 1)); err != nil {
		t.Fatal(err)
	}
	r := &subReader{cur: listed("sub_1", billing.SubActive, "price_basic", 3)}
	r.hook = func() {
		r.cur = listed("sub_1", billing.SubActive, "price_basic", 5)
		if err := e.svc.ApplyFrom(ctx, r, snap("evt_b", 5)); err != nil {
			t.Error(err)
		}
	}
	if err := e.svc.ApplyFrom(ctx, r, snap("evt_a", 2)); err != nil {
		t.Fatal(err)
	}
	if sub, _, _ := e.store.Subscription(ctx, "stripe:sub_1"); sub.Seats != 5 || r.reads != 3 {
		t.Fatalf("seats = %d, reads = %d", sub.Seats, r.reads)
	}
}

// 読み直した状態に、イベントより後のプランの変更が入っていても、イベントの時刻まで遡らせない。
func TestApplyFromDoesNotBackdateThePlan(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	at := e.now
	snap := func(id, price string) billing.Snapshot {
		s := listed("sub_1", billing.SubActive, price, 1)
		s.Provider, s.EventID, s.OccurredAt = "stripe", id, at
		return s
	}
	if err := e.svc.Apply(ctx, snap("evt_1", "price_basic")); err != nil {
		t.Fatal(err)
	}
	e.now = at.Add(10 * time.Minute)
	r := &subReader{cur: listed("sub_1", billing.SubActive, "price_pro", 1)}
	if err := e.svc.ApplyFrom(ctx, r, snap("evt_2", "price_basic")); err != nil {
		t.Fatal(err)
	}
	sub, _, _ := e.store.Subscription(ctx, "stripe:sub_1")
	if n := len(sub.Plans); sub.PlanID != "pro" || n != 2 || !sub.Plans[n-1].Since.Equal(e.now) {
		t.Fatalf("plans = %+v", sub.Plans)
	}
	// 同じ秒にプランが変わったのなら、その時刻から
	e, r.cur = newEnv(t), listed("sub_1", billing.SubActive, "price_pro", 1)
	if err := e.svc.Apply(ctx, snap("evt_1", "price_basic")); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ApplyFrom(ctx, r, snap("evt_2", "price_pro")); err != nil {
		t.Fatal(err)
	}
	if sub, _, _ = e.store.Subscription(ctx, "stripe:sub_1"); len(sub.Plans) != 2 || !sub.Plans[1].Since.Equal(at) {
		t.Fatalf("plans = %+v", sub.Plans)
	}
}

// 一覧を読み始めたのと同じ秒に起きたイベントは、時刻が秒に切り捨てられていても捨てない。
func TestReconcileKeepsEventsOfTheSameSecond(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.now = e.now.Add(300 * time.Millisecond)
	l := &fakeLister{snaps: []billing.Snapshot{listed("sub_1", billing.SubActive, "price_basic", 3)}}
	if rep, err := e.svc.ReconcileProvider(ctx, l); err != nil || rep.Fixed != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	s := listed("sub_1", billing.SubActive, "price_basic", 5)
	s.Provider, s.EventID, s.OccurredAt = "stripe", "evt_1", e.now.Truncate(time.Second)
	if err := e.svc.Apply(ctx, s); err != nil {
		t.Fatal(err)
	}
	if sub, _, _ := e.store.Subscription(ctx, "stripe:sub_1"); sub.Seats != 5 {
		t.Fatalf("seats = %d", sub.Seats)
	}
}
