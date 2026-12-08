package posting

import (
	"context"
	"sync"
)

// Mock is the deterministic core the tests and the local stack use. It can be
// told to apply and then time out — the case the unknown outcome exists for —
// in which case Enquiry reports the truth the Post call never returned.
type Mock struct {
	mu       sync.Mutex
	scripted map[string][]Status // outcomes per reference, one per Post call
	enquiry  map[string]Status   // what Enquiry reports; default Unknown
	booked   map[string]Operation
}

// NewMock returns a Mock that posts everything.
func NewMock() *Mock {
	return &Mock{
		scripted: map[string][]Status{},
		enquiry:  map[string]Status{},
		booked:   map[string]Operation{},
	}
}

// Script queues outcomes for a reference's next Post calls. An outcome of
// Posted books the operation; Unknown does not, unless OnEnquiry says it did.
func (m *Mock) Script(reference string, outcomes ...Status) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scripted[reference] = append(m.scripted[reference], outcomes...)
}

// OnEnquiry sets what Enquiry reports for a reference.
func (m *Mock) OnEnquiry(reference string, status Status) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enquiry[reference] = status
}

// Booked reports whether the operation was applied, and its core reference.
func (m *Mock) Booked(reference string) (Operation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	op, ok := m.booked[reference]
	return op, ok
}

// Post applies or refuses per the script.
func (m *Mock) Post(_ context.Context, op Operation) (Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, booked := m.booked[op.ReferenceNumber]; booked {
		return Result{Status: Posted, CoreRef: "core-" + op.ReferenceNumber}, nil
	}
	status := Posted
	if queue := m.scripted[op.ReferenceNumber]; len(queue) > 0 {
		status = queue[0]
		m.scripted[op.ReferenceNumber] = queue[1:]
	}
	switch status {
	case Posted:
		m.booked[op.ReferenceNumber] = op
		return Result{Status: Posted, CoreRef: "core-" + op.ReferenceNumber}, nil
	case Rejected:
		return Result{Status: Rejected, Code: "ACCOUNT_BLOCKED", Detail: "the core refused the operation"}, nil
	default:
		return Result{Status: Unknown, Detail: "the core did not answer in time"}, nil
	}
}

// Enquire reports the scripted truth, or Unknown when nothing is scripted.
func (m *Mock) Enquire(_ context.Context, reference string) (Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, booked := m.booked[reference]; booked {
		return Result{Status: Posted, CoreRef: "core-" + reference}, nil
	}
	status, ok := m.enquiry[reference]
	if !ok {
		status = Unknown
	}
	if status == Posted {
		return Result{Status: Posted, CoreRef: "core-" + reference}, nil
	}
	if status == Rejected {
		return Result{Status: Rejected, Code: "REJECTED", Detail: "the core refused the operation"}, nil
	}
	return Result{Status: Unknown}, nil
}
