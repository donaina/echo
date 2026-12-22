package recon

import (
	"context"
	"strings"
	"sync"
	"time"
)

// MockStatement stands in for a core in the local stack and in tests. It
// reports what the core booked, minus any reference it was told to drop
// and plus any booking it was told to invent — which is how a game day
// creates a real break without a real core.
type MockStatement struct {
	payments Payments

	mu       sync.Mutex
	dropped  []string
	invented []CoreEntry
}

// NewMockStatement returns a mock that mirrors the platform's postings.
func NewMockStatement(payments Payments) *MockStatement {
	return &MockStatement{payments: payments}
}

// Drop makes the core "lose" every reference containing one of these strings.
func (m *MockStatement) Drop(patterns ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropped = append(m.dropped, patterns...)
}

// Invent adds a booking the platform never made.
func (m *MockStatement) Invent(entries ...CoreEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.invented = append(m.invented, entries...)
}

// Day returns the mock statement for a date.
func (m *MockStatement) Day(ctx context.Context, day time.Time, currency string) ([]CoreEntry, error) {
	payments, err := m.payments.Between(ctx, day, day, currency)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]CoreEntry, 0, len(payments)+len(m.invented))
	for _, p := range payments {
		if p.Status != "posted" && p.Status != "resolved-posted" {
			continue
		}
		dropped := false
		for _, pattern := range m.dropped {
			if pattern != "" && strings.Contains(p.ReferenceNumber, pattern) {
				dropped = true
				break
			}
		}
		if dropped {
			continue
		}
		out = append(out, CoreEntry{
			ReferenceNumber: p.ReferenceNumber, AmountMinor: p.AmountMinor, Currency: p.Currency,
		})
	}
	return append(out, m.invented...), nil
}
