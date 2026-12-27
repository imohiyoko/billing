package iam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/imohiyoko/billing"
)

// fakeIAM は iam の利用権の管理 API のうち、シンクが使う部分だけを真似る。
type fakeIAM struct {
	mu     sync.Mutex
	ents   []*entitlement
	calls  []string
	bodies []map[string]int // set-seats の本文
	fail   int              // この HTTP ステータスで全部失敗させる
}

func (f *fakeIAM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer key" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if f.fail != 0 {
		w.WriteHeader(f.fail)
		return
	}
	writeErr := func(status int, code string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"code":%q}`, code)
	}
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/admin/orgs/"):
		org := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/admin/orgs/"), "/entitlements")
		out := []entitlement{}
		for _, e := range f.ents {
			if e.OrgID == org {
				out = append(out, *e)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"entitlements": out})
	case r.Method == http.MethodPost && path == "/v1/admin/entitlements":
		var e entitlement
		_ = json.NewDecoder(r.Body).Decode(&e)
		e.ID = fmt.Sprintf("ent_%d", len(f.ents)+1)
		e.Status = "active"
		if e.PayerOrgID == "" {
			e.PayerOrgID = e.OrgID
		}
		f.ents = append(f.ents, &e)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(e)
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/v1/admin/entitlements/"):
		id, verb, _ := strings.Cut(strings.TrimPrefix(path, "/v1/admin/entitlements/"), ":")
		var e *entitlement
		for _, x := range f.ents {
			if x.ID == id {
				e = x
			}
		}
		if e == nil {
			writeErr(http.StatusNotFound, "not_found")
			return
		}
		if e.Status == "ended" {
			writeErr(http.StatusConflict, "entitlement_ended")
			return
		}
		switch verb {
		case "suspend":
			var in struct{ Reason string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			e.Status = "suspended"
			e.Reason = in.Reason
		case "resume":
			e.Status = "active"
		case "end":
			e.Status = "ended"
		case "set-seats":
			var in map[string]int
			_ = json.NewDecoder(r.Body).Decode(&in)
			f.bodies = append(f.bodies, in)
			if n, ok := in["seats"]; ok {
				if n < 2 {
					writeErr(http.StatusConflict, "seats_exhausted")
					return
				}
				e.Seats = n
			}
			if n, ok := in["machine_seats"]; ok {
				e.MachineSeats = n
			}
		}
		_ = json.NewEncoder(w).Encode(e)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func setup(t *testing.T) (*fakeIAM, *Sink) {
	f := &fakeIAM{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, &Sink{BaseURL: srv.URL + "/", APIKey: "key", Client: srv.Client()}
}

func op(kind billing.OpKind, plan string, seats int) billing.Op {
	return billing.Op{Kind: kind, SourceRef: "stripe:sub_1", OrgID: "org_1", PayerOrgID: "org_pay", PlanID: plan,
		Seats: seats, Reason: billing.ReasonUnpaid}
}

func TestLifecycle(t *testing.T) {
	f, s := setup(t)
	ctx := context.Background()
	steps := []billing.Op{
		op(billing.OpGrant, "basic", 3),
		op(billing.OpGrant, "basic", 3), // 再送しても 2 つ目は付けない
		op(billing.OpSetSeats, "basic", 5),
		op(billing.OpSuspend, "basic", 0),
		op(billing.OpSuspend, "basic", 0),
		op(billing.OpResume, "basic", 0),
		op(billing.OpGrant, "pro", 5),
		op(billing.OpEnd, "basic", 0),
		op(billing.OpEnd, "basic", 0), // 終えたものは見つからないので何もしない
	}
	for i, o := range steps {
		if err := s.Apply(ctx, o); err != nil {
			t.Fatalf("step %d (%s): %v", i, o.Kind, err)
		}
	}
	if len(f.ents) != 2 {
		t.Fatalf("entitlements = %d", len(f.ents))
	}
	basic, pro := f.ents[0], f.ents[1]
	if basic.Status != "ended" || basic.Seats != 5 || basic.Source != "subscription" ||
		basic.SourceRef != "stripe:sub_1" || basic.PayerOrgID != "org_pay" {
		t.Errorf("basic = %+v", basic)
	}
	if pro.Status != "active" || pro.Seats != 5 {
		t.Errorf("pro = %+v", pro)
	}
}

func TestErrors(t *testing.T) {
	f, s := setup(t)
	ctx := context.Background()
	var perm *billing.PermanentError

	// 付ける前の操作はやり直す
	if err := s.Apply(ctx, op(billing.OpSuspend, "basic", 0)); err == nil || errors.As(err, &perm) {
		t.Fatalf("suspend before grant: %v", err)
	}
	if err := s.Apply(ctx, op(billing.OpGrant, "basic", 3)); err != nil {
		t.Fatal(err)
	}
	// シートが足りないのは人の判断が要る
	if err := s.Apply(ctx, op(billing.OpSetSeats, "basic", 1)); !errors.As(err, &perm) {
		t.Fatalf("seats_exhausted: %v", err)
	}
	// iam が落ちているのはやり直す
	f.fail = http.StatusServiceUnavailable
	if err := s.Apply(ctx, op(billing.OpResume, "basic", 0)); err == nil || errors.As(err, &perm) {
		t.Fatalf("503: %v", err)
	}
	f.fail = http.StatusForbidden
	if err := s.Apply(ctx, op(billing.OpResume, "basic", 0)); !errors.As(err, &perm) {
		t.Fatalf("403: %v", err)
	}
}

func TestEntitlements(t *testing.T) {
	f, s := setup(t)
	f.ents = []*entitlement{
		{ID: "ent_1", OrgID: "org_1", PlanID: "basic", Seats: 3, Source: "subscription", SourceRef: "stripe:sub_1", Status: "suspended"},
		{ID: "ent_2", OrgID: "org_1", PlanID: "trial", Source: "manual", Status: "active"},
		{ID: "ent_3", OrgID: "org_2", PlanID: "basic", Source: "subscription", SourceRef: "stripe:sub_2", Status: "active"},
	}
	got, err := s.Entitlements(context.Background(), "org_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (billing.SinkEntitlement{SourceRef: "stripe:sub_1", PlanID: "basic", Seats: 3, Status: billing.StatusSuspended}) {
		t.Fatalf("entitlements = %+v", got)
	}
}

func TestRespectsManualChanges(t *testing.T) {
	f, s := setup(t)
	ctx := context.Background()
	f.ents = []*entitlement{
		{ID: "ent_1", OrgID: "org_1", PlanID: "basic", Seats: 3, Source: "subscription", SourceRef: "stripe:sub_1", Status: "ended"},
		{ID: "ent_2", OrgID: "org_1", PlanID: "pro", Seats: 3, Source: "subscription", SourceRef: "stripe:sub_1",
			Status: "suspended", Reason: "abuse"},
	}
	for _, o := range []billing.Op{op(billing.OpSetSeats, "basic", 5), op(billing.OpSuspend, "basic", 0)} {
		if err := s.Apply(ctx, o); !errors.Is(err, ErrEndedOutside) {
			t.Fatalf("%s on an entitlement ended by hand: %v", o.Kind, err)
		}
		var perm *billing.PermanentError
		if !errors.As(s.Apply(ctx, o), &perm) {
			t.Fatalf("%s: not permanent", o.Kind)
		}
	}
	if err := s.Apply(ctx, op(billing.OpResume, "pro", 0)); !errors.Is(err, ErrSuspendedOutside) {
		t.Fatalf("resume of a manual suspension: %v", err)
	}
	if f.ents[1].Status != "suspended" {
		t.Fatal("manual suspension was lifted")
	}
	got, err := s.Entitlements(ctx, "org_1")
	if err != nil || got[1].SuspendReason != "abuse" {
		t.Fatalf("entitlements = %+v %v", got, err)
	}
}

// サービスアカウントの枠（iam の ADR 0147）：付けるときに machine_seats を送り、set-seats では変わった数だけを送る。
func TestMachineSeats(t *testing.T) {
	f, s := setup(t)
	ctx := context.Background()
	g := op(billing.OpGrant, "pro", 0)
	g.MachineSeats = 2
	if err := s.Apply(ctx, g); err != nil {
		t.Fatal(err)
	}
	if e := f.ents[0]; e.Seats != 0 || e.MachineSeats != 2 {
		t.Fatalf("granted = %+v", e)
	}
	set := op(billing.OpSetSeats, "pro", 0)
	set.MachineSeats = 0
	if err := s.Apply(ctx, set); err != nil {
		t.Fatal(err)
	}
	if len(f.bodies) != 1 || len(f.bodies[0]) != 1 || f.bodies[0]["machine_seats"] != 0 {
		t.Fatalf("set-seats bodies = %v", f.bodies)
	}
	// 変わっていなければ送らない。
	if err := s.Apply(ctx, set); err != nil {
		t.Fatal(err)
	}
	if len(f.bodies) != 1 {
		t.Fatalf("set-seats sent again: %v", f.bodies)
	}
	ents, err := s.Entitlements(ctx, "org_1")
	if err != nil || len(ents) != 1 || ents[0].MachineSeats != 0 {
		t.Fatalf("Entitlements = %+v, %v", ents, err)
	}
	set.MachineSeats = 3
	if err := s.Apply(ctx, set); err != nil {
		t.Fatal(err)
	}
	if ents, _ := s.Entitlements(ctx, "org_1"); ents[0].MachineSeats != 3 {
		t.Fatalf("Entitlements = %+v", ents)
	}
}
