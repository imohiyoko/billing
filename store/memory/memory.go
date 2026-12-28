// Package memory はメモリの中だけに持つ billing.Store。テストと試用のためのもので、再起動すると消える。
package memory

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/imohiyoko/billing"
)

type entry struct {
	op       billing.Op
	attempts int
	next     time.Time
	cause    string
}

// Store は billing.Store を満たす。
type Store struct {
	Now func() time.Time

	mu    sync.Mutex
	seen  map[string]bool
	subs  map[string]billing.Subscription
	custs map[string]bool
	refs  map[billing.ExternalRef]billing.Owner
	queue []*entry
	dead  []*entry
	seq   int64

	invoices map[string]billing.Invoice
	numbers  map[billing.InvoiceKind]int64

	meterSeen    map[[2]string]bool // (OrgID, EventID)
	meterEvents  []*meterEvent
	meterReports []*meterReport
	credits      map[string]*billing.CreditLot
	creditAt     map[string]time.Time // 取り消しの時刻
}

// New は空の Store を返す。
func New() *Store {
	return &Store{seen: map[string]bool{}, subs: map[string]billing.Subscription{}, custs: map[string]bool{},
		refs: map[billing.ExternalRef]billing.Owner{}, invoices: map[string]billing.Invoice{}, numbers: map[billing.InvoiceKind]int64{},
		meterSeen: map[[2]string]bool{}, credits: map[string]*billing.CreditLot{}, creditAt: map[string]time.Time{}}
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) Update(_ context.Context, eventID, subID string,
	fn func(billing.Subscription, bool) (billing.Subscription, []billing.Op, error)) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[eventID] {
		return true, nil
	}
	cur, found := s.subs[subID]
	next, ops, err := fn(cur, found)
	if err != nil {
		return false, err
	}
	s.seen[eventID] = true
	for _, r := range next.Refs {
		s.addRef(r, billing.Owner{Type: billing.OwnerSubscription, ID: subID})
	}
	if next.PayerOrgID != "" {
		s.custs[next.PayerOrgID] = true
		for _, r := range next.CustomerRefs {
			s.addRef(r, billing.Owner{Type: billing.OwnerCustomer, ID: next.PayerOrgID})
		}
	}
	next.Refs, next.CustomerRefs = nil, nil
	s.subs[subID] = next
	for _, op := range ops {
		s.seq++
		op.Seq = s.seq
		s.queue = append(s.queue, &entry{op: op})
	}
	return false, nil
}

func (s *Store) addRef(r billing.ExternalRef, o billing.Owner) {
	if _, taken := s.refs[r]; !taken {
		s.refs[r] = o
	}
}

func (s *Store) refsOf(o billing.Owner) []billing.ExternalRef {
	var out []billing.ExternalRef
	for r, owner := range s.refs {
		if owner == o {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.System != b.System {
			return a.System < b.System
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.ID < b.ID
	})
	return out
}

func (s *Store) Subscription(_ context.Context, subID string) (billing.Subscription, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[subID]
	if ok {
		sub.Refs = s.refsOf(billing.Owner{Type: billing.OwnerSubscription, ID: subID})
	}
	return sub, ok, nil
}

func (s *Store) Customer(_ context.Context, orgID string) (billing.Customer, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.custs[orgID] {
		return billing.Customer{}, false, nil
	}
	return billing.Customer{OrgID: orgID, Refs: s.refsOf(billing.Owner{Type: billing.OwnerCustomer, ID: orgID})}, true, nil
}

func (s *Store) FindRef(_ context.Context, ref billing.ExternalRef) (billing.Owner, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.refs[ref]
	return o, ok, nil
}

func (s *Store) Subscriptions(_ context.Context, after string, limit int) ([]billing.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []billing.Subscription
	for id, sub := range s.subs {
		if id > after {
			out = append(out, sub)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *Store) OrgSubscriptions(_ context.Context, orgID string) ([]billing.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []billing.Subscription
	for _, sub := range s.subs {
		if sub.OrgID == orgID {
			out = append(out, sub)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *Store) HasPending(_ context.Context, subID, dest string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.queue {
		if e.op.SourceRef == subID && e.op.Dest == dest {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) EndingBy(_ context.Context, t time.Time) ([]billing.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []billing.Subscription
	for _, sub := range s.subs {
		if sub.EndsAt != nil && !sub.EndsAt.After(t) && sub.Status != billing.StatusEnded {
			out = append(out, sub)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *Store) Pending(_ context.Context, limit int) ([]billing.Op, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out []billing.Op
	held := map[string]bool{}
	for _, e := range s.queue {
		if len(out) >= limit {
			break
		}
		// 同じ契約の前の操作が待ちなら、後ろの操作も出さない（順番を守る）
		if held[e.op.HoldKey()] {
			continue
		}
		if e.next.After(now) {
			held[e.op.HoldKey()] = true
			continue
		}
		out = append(out, e.op)
	}
	return out, nil
}

func (s *Store) find(seq int64) int {
	for i, e := range s.queue {
		if e.op.Seq == seq {
			return i
		}
	}
	return -1
}

func (s *Store) Done(_ context.Context, seq int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.find(seq); i >= 0 {
		s.queue = append(s.queue[:i], s.queue[i+1:]...)
	}
	return nil
}

func (s *Store) Retry(_ context.Context, seq int64, cause string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.find(seq); i >= 0 {
		e := s.queue[i]
		e.attempts++
		e.cause = cause
		e.next = s.now().Add(billing.Backoff(e.attempts))
	}
	return nil
}

func (s *Store) Dead(_ context.Context, seq int64, cause string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.find(seq); i >= 0 {
		e := s.queue[i]
		e.cause = cause
		s.dead = append(s.dead, e)
		s.queue = append(s.queue[:i], s.queue[i+1:]...)
	}
	return nil
}

// DeadOps は送り直さないことにした操作を返す（確認用）。
func (s *Store) DeadOps() []billing.Op {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]billing.Op, len(s.dead))
	for i, e := range s.dead {
		out[i] = e.op
	}
	return out
}
