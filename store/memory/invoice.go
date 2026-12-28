package memory

import (
	"context"
	"sort"

	"github.com/imohiyoko/billing"
)

func (s *Store) UpdateInvoice(_ context.Context, id string, fn func(billing.Invoice, bool) ([]billing.Invoice, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, found := s.invoices[id]
	out, err := fn(cur, found)
	if err != nil {
		return err
	}
	for _, inv := range out {
		if inv.SelfIssued && inv.Number == "" {
			s.numbers[inv.Kind]++
			inv.Number = billing.InvoiceNumber(inv.Kind, s.numbers[inv.Kind])
		}
		s.invoices[inv.ID] = inv
	}
	return nil
}

func (s *Store) Invoice(_ context.Context, id string) (billing.Invoice, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.invoices[id]
	return inv, ok, nil
}

// newer は一覧で a が b より前に来るかを返す。
func newer(a, b billing.Invoice) bool {
	if !a.IssuedAt.Equal(b.IssuedAt) {
		return a.IssuedAt.After(b.IssuedAt)
	}
	return a.ID > b.ID
}

func (s *Store) Invoices(_ context.Context, f billing.InvoiceFilter) ([]billing.Invoice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	after, paged := billing.Invoice{}, f.After != ""
	if paged {
		var ok bool
		if after, ok = s.invoices[f.After]; !ok {
			return nil, nil
		}
	}
	var out []billing.Invoice
	for _, inv := range s.invoices {
		if f.PayerOrgID != "" && inv.PayerOrgID != f.PayerOrgID || !f.From.IsZero() && inv.IssuedAt.Before(f.From) ||
			!f.To.IsZero() && !inv.IssuedAt.Before(f.To) || paged && !newer(after, inv) {
			continue
		}
		out = append(out, inv)
	}
	sort.Slice(out, func(i, j int) bool { return newer(out[i], out[j]) })
	if len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}
