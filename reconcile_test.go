package billing_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
)

type fakeLister struct {
	snaps []billing.Snapshot
	errs  []error
}

func (f *fakeLister) Name() string { return "stripe" }

func (f *fakeLister) ListSubscriptions(_ context.Context, fn func(billing.Snapshot, error)) error {
	for _, s := range f.snaps {
		fn(s, nil)
	}
	for _, err := range f.errs {
		fn(billing.Snapshot{}, err)
	}
	return nil
}

func listed(id string, state billing.SubState, price string, qty int) billing.Snapshot {
	return billing.Snapshot{SubscriptionID: id, PriceID: price, Quantity: qty, State: state,
		Metadata: map[string]string{"org_id": "org_1"}}
}

func TestReconcileProvider(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.send(billing.SubActive, "price_basic", 3) // sub_1: 記録は basic・3 席
	e.sink.ops = nil

	l := &fakeLister{snaps: []billing.Snapshot{
		listed("sub_1", billing.SubActive, "price_basic", 5),  // 席の変更を取りこぼした
		listed("sub_2", billing.SubActive, "price_pro", 0),    // 開始を取りこぼした
		listed("sub_3", billing.SubEnded, "price_gone", 0),    // 記録に無く終わったものは取り込まない
		listed("sub_4", billing.SubPending, "price_basic", 0), // 始まっていないものは取り込まない
	}, errs: []error{errors.New("two items")}}
	e.now = e.now.Add(time.Hour)
	rep, err := e.svc.ReconcileProvider(ctx, l)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Checked != 4 || rep.Fixed != 2 || len(rep.Errors) != 1 || len(rep.Missing) != 0 {
		t.Fatalf("report = %+v", rep)
	}
	e.dispatch()
	if got := e.sink.kinds(); got != "set_seats:basic grant:pro" {
		t.Fatalf("ops = %q", got)
	}
	if _, ok, _ := e.store.Subscription(ctx, "stripe:sub_3"); ok {
		t.Fatal("ended subscription was imported")
	}

	// 2 回目は直すものが無い
	e.sink.ops = nil
	rep, err = e.svc.ReconcileProvider(ctx, &fakeLister{snaps: l.snaps})
	if err != nil || rep.Fixed != 0 {
		t.Fatalf("second run: %+v %v", rep, err)
	}

	// 突き合わせより後に届いたイベントが勝つ
	e.send(billing.SubUnpaid, "price_basic", 5)
	if got := e.sink.kinds(); got != "suspend:basic" {
		t.Fatalf("after event: %q", got)
	}

	// 使える状態の契約が一覧に無ければ、直さずに知らせる
	rep, err = e.svc.ReconcileProvider(ctx, &fakeLister{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rep.Missing, []string{"stripe:sub_1", "stripe:sub_2"}) || rep.Fixed != 0 {
		t.Fatalf("missing = %+v", rep)
	}
}

func TestReconcileProviderUnknownPrice(t *testing.T) {
	e := newEnv(t)
	e.send(billing.SubActive, "price_basic", 0)
	rep, err := e.svc.ReconcileProvider(context.Background(),
		&fakeLister{snaps: []billing.Snapshot{listed("sub_1", billing.SubActive, "price_new", 0)}})
	if err != nil || len(rep.Errors) != 1 || rep.Fixed != 0 {
		t.Fatalf("report = %+v %v", rep, err)
	}
}

type fakeReader struct {
	ents  map[string][]billing.SinkEntitlement
	reads int
}

func (f *fakeReader) Entitlements(_ context.Context, org string) ([]billing.SinkEntitlement, error) {
	f.reads++
	return f.ents[org], nil
}

func TestReconcileSink(t *testing.T) {
	ref := "stripe:sub_1"
	ent := func(plan string, seats int, st billing.Status) billing.SinkEntitlement {
		e := billing.SinkEntitlement{SourceRef: ref, PlanID: plan, Seats: seats, Status: st}
		if st == billing.StatusSuspended {
			e.SuspendReason = billing.ReasonUnpaid
		}
		return e
	}
	manual := func(e billing.SinkEntitlement) billing.SinkEntitlement { e.SuspendReason = "abuse"; return e }
	cases := []struct {
		name  string
		setup func(e *env)
		have  []billing.SinkEntitlement
		want  string
		held  bool
	}{
		{"matches", func(e *env) { e.send(billing.SubActive, "price_basic", 3) },
			[]billing.SinkEntitlement{ent("basic", 3, billing.StatusActive)}, "", false},
		{"missing grant", func(e *env) { e.send(billing.SubActive, "price_basic", 3) },
			nil, "grant:basic", false},
		{"missing while suspended", func(e *env) {
			e.send(billing.SubActive, "price_basic", 3)
			e.send(billing.SubUnpaid, "price_basic", 3)
		}, nil, "grant:basic suspend:basic", false},
		{"ended by hand is not granted again", func(e *env) { e.send(billing.SubActive, "price_basic", 3) },
			[]billing.SinkEntitlement{ent("basic", 3, billing.StatusEnded)}, "", true},
		{"suspended by hand is not resumed", func(e *env) { e.send(billing.SubActive, "price_basic", 3) },
			[]billing.SinkEntitlement{manual(ent("basic", 3, billing.StatusSuspended))}, "", true},
		{"suspended by hand still gets seats", func(e *env) { e.send(billing.SubActive, "price_basic", 3) },
			[]billing.SinkEntitlement{manual(ent("basic", 2, billing.StatusSuspended))}, "set_seats:basic", true},
		{"old plan ended, new plan missing", func(e *env) {
			e.send(billing.SubActive, "price_basic", 3)
			e.send(billing.SubActive, "price_pro", 3)
		}, []billing.SinkEntitlement{ent("basic", 3, billing.StatusEnded)}, "grant:pro", false},
		{"seats and resume", func(e *env) { e.send(billing.SubActive, "price_basic", 3) },
			[]billing.SinkEntitlement{ent("basic", 2, billing.StatusSuspended)}, "set_seats:basic resume:basic", false},
		{"suspend", func(e *env) {
			e.send(billing.SubActive, "price_basic", 3)
			e.send(billing.SubUnpaid, "price_basic", 3)
		}, []billing.SinkEntitlement{ent("basic", 3, billing.StatusActive)}, "suspend:basic", false},
		{"leftover plan", func(e *env) {
			e.send(billing.SubActive, "price_basic", 3)
			e.send(billing.SubActive, "price_pro", 3)
		}, []billing.SinkEntitlement{ent("basic", 3, billing.StatusActive), ent("pro", 3, billing.StatusActive)}, "end:basic", false},
		{"grant before end", func(e *env) {
			e.send(billing.SubActive, "price_basic", 3)
			e.send(billing.SubActive, "price_pro", 3)
		}, []billing.SinkEntitlement{ent("basic", 3, billing.StatusActive)}, "grant:pro end:basic", false},
		{"ended", func(e *env) {
			e.send(billing.SubActive, "price_basic", 3)
			e.send(billing.SubEnded, "price_basic", 3)
		}, []billing.SinkEntitlement{ent("basic", 3, billing.StatusActive)}, "end:basic", false},
		{"other source refs are ignored", func(e *env) { e.send(billing.SubActive, "price_basic", 3) },
			[]billing.SinkEntitlement{ent("basic", 3, billing.StatusActive),
				{SourceRef: "stripe:other", PlanID: "basic", Status: billing.StatusActive}}, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			c.setup(e)
			e.sink.ops = nil
			r := &fakeReader{ents: map[string][]billing.SinkEntitlement{"org_1": c.have}}
			rep, err := e.svc.ReconcileSink(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			e.dispatch()
			if got := e.sink.kinds(); got != c.want {
				t.Fatalf("ops = %q, want %q (report %+v)", got, c.want, rep)
			}
			if got := len(rep.Held) == 1; got != c.held {
				t.Fatalf("held = %v, want %v", rep.Held, c.held)
			}
			if wantFixed := 0; c.want != "" {
				wantFixed = 1
				if rep.Fixed != wantFixed {
					t.Fatalf("fixed = %d", rep.Fixed)
				}
			}
		})
	}
}

func TestReconcileSinkSkipsPending(t *testing.T) {
	e := newEnv(t)
	e.sink.fail = func(billing.Op) error { return errors.New("down") }
	e.send(billing.SubActive, "price_basic", 3) // 付ける操作が待ちのまま
	r := &fakeReader{}
	rep, err := e.svc.ReconcileSink(context.Background(), r)
	if err != nil || rep.Fixed != 0 || r.reads != 0 {
		t.Fatalf("report = %+v reads=%d err=%v", rep, r.reads, err)
	}
}
