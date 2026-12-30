package memory

import (
	"crypto/rand"
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/imohiyoko/billing"
)

type meterEvent struct {
	billing.MeterEvent
	credit int64        // クレジットで払った単位数
	report *meterReport // まだまとめていなければ nil
}

type meterReport struct {
	billing.MeterReport
	state    billing.ReportState
	attempts int
	next     time.Time
	cause    string
}

func (s *Store) MeterSubscriptions(_ context.Context, f billing.MeterSubscriptionFilter) ([]billing.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []billing.Subscription
	for _, sub := range s.subs {
		if sub.Meter != "" && sub.Meter == f.Meter && (f.OrgID == "" || sub.OrgID == f.OrgID) &&
			(f.Provider == "" || sub.Provider == f.Provider) && (f.CustomerID == "" || sub.CustomerID == f.CustomerID) {
			out = append(out, sub)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *Store) AddMeterEvents(_ context.Context, evs []billing.MeterEvent) ([]billing.MeterEventResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]billing.MeterEventResult, len(evs))
	lots := make([]*billing.CreditLot, 0, len(s.credits))
	for _, l := range s.credits {
		lots = append(lots, l)
	}
	for i, e := range evs {
		k := [2]string{e.OrgID, e.EventID}
		if s.meterSeen[k] {
			continue
		}
		s.meterSeen[k] = true
		var credit int64
		for _, u := range billing.AllocateCredits(lots, e) {
			credit += u.Units
		}
		s.meterEvents = append(s.meterEvents, &meterEvent{MeterEvent: e, credit: credit})
		out[i] = billing.MeterEventResult{Added: true, CreditUnits: credit}
	}
	return out, nil
}

func (s *Store) BuildMeterReports(_ context.Context, before time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	type key struct {
		sub, meter string
		minute     int64
	}
	made := map[key]*meterReport{}
	for _, e := range s.meterEvents {
		if e.report != nil || !e.OccurredAt.Before(before) || e.SubscriptionID == "" || e.Units == e.credit {
			continue
		}
		k := key{e.SubscriptionID, e.Meter, e.OccurredAt.Truncate(time.Minute).Unix()}
		r := made[k]
		if r == nil {
			r = &meterReport{state: billing.ReportPending, next: s.now(), MeterReport: billing.MeterReport{
				// 決済サービスは同じ識別子の報告を黙って捨てる。起動し直しても前と重ならないように、でたらめな値にする
				ID: rand.Text(), SubscriptionID: e.SubscriptionID, Meter: e.Meter}}
			made[k] = r
			s.meterReports = append(s.meterReports, r)
		}
		r.Units += e.Units - e.credit
		if e.OccurredAt.After(r.OccurredAt) {
			r.OccurredAt = e.OccurredAt
		}
		e.report = r
	}
	return nil
}

func (s *Store) ClaimMeterReports(_ context.Context, lease time.Duration, limit int) ([]billing.MeterReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out []billing.MeterReport
	for _, r := range s.meterReports {
		if len(out) == limit {
			break
		}
		if r.state != billing.ReportPending || r.next.After(now) {
			continue
		}
		out = append(out, r.MeterReport)
		r.next = now.Add(lease)
		if r.MaybeSentAt == nil {
			r.MaybeSentAt = &now
		}
	}
	return out, nil
}

func (s *Store) SettleMeterReport(_ context.Context, id string, state billing.ReportState, maybeSentAt *time.Time, cause string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.meterReports {
		if r.ID == id {
			r.attempts++
			r.state, r.MaybeSentAt, r.cause, r.next = state, maybeSentAt, cause, s.now().Add(billing.Backoff(r.attempts))
			return nil
		}
	}
	return fmt.Errorf("memory: no meter report %s", id)
}

func (s *Store) MeterTotals(_ context.Context, f billing.MeterTotalFilter) ([]billing.MeterTotal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sums := map[[2]string]*billing.MeterTotal{}
	for _, e := range s.meterEvents {
		if e.OrgID != f.OrgID || e.OccurredAt.Before(f.From) || !e.OccurredAt.Before(f.To) {
			continue
		}
		k := [2]string{e.Meter, e.Operation}
		t := sums[k]
		if t == nil {
			t = &billing.MeterTotal{Meter: e.Meter, Operation: e.Operation}
			sums[k] = t
		}
		t.Quantity += e.Quantity
		t.Units += e.Units
		t.CreditUnits += e.credit
		if e.SubscriptionID == "" {
			t.UncoveredUnits += e.Units - e.credit
		}
		if e.report != nil {
			switch e.report.state {
			case billing.ReportSent:
				t.SentUnits += e.Units - e.credit
			case billing.ReportDead:
				t.DeadUnits += e.Units - e.credit
			}
		}
	}
	out := make([]billing.MeterTotal, 0, len(sums))
	for _, t := range sums {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Meter != out[j].Meter {
			return out[i].Meter < out[j].Meter
		}
		return out[i].Operation < out[j].Operation
	})
	return out, nil
}
