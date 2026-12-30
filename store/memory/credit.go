package memory

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/imohiyoko/billing"
)

func (s *Store) GrantCredit(_ context.Context, lot billing.CreditLot, refs []billing.ExternalRef) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if lot.PayerOrgID != "" {
		s.custs[lot.PayerOrgID] = true
		for _, r := range refs {
			s.addRef(r, billing.Owner{Type: billing.OwnerCustomer, ID: lot.PayerOrgID})
		}
	}
	if cur := s.credits[lot.ID]; cur != nil {
		if lot.SubscriptionID == "" || lot.Units <= cur.Units {
			return false, nil
		}
		cur.Units = lot.Units
		return true, nil
	}
	lot.Used, lot.Revoked = 0, 0
	s.credits[lot.ID] = &lot
	return true, nil
}

func (s *Store) RevokeCredit(_ context.Context, lotID string, revoked int64, at time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.credits[lotID]
	if l == nil {
		return false, fmt.Errorf("memory: no credit %s", lotID)
	}
	if last := s.creditAt[lotID]; l.Revoked == revoked || at.Before(last) || at.Equal(last) && revoked < l.Revoked {
		return false, nil
	}
	l.Revoked, s.creditAt[lotID] = revoked, at
	return true, nil
}

func (s *Store) CreditLot(_ context.Context, id string) (billing.CreditLot, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.credits[id]; l != nil {
		return *l, true, nil
	}
	return billing.CreditLot{}, false, nil
}

func (s *Store) CreditLots(_ context.Context, orgID string, after time.Time) ([]billing.CreditLot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []billing.CreditLot
	for _, l := range s.credits {
		if l.OrgID == orgID && l.ExpiresAt.After(after) {
			out = append(out, *l)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ExpiresAt.Equal(out[j].ExpiresAt) {
			return out[i].ExpiresAt.Before(out[j].ExpiresAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}
