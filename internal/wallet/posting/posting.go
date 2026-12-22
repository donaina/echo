// Package posting is the contract between the payments ledger and the core
// banking system. It sends business operations — "a wallet was funded" — with
// a business-level split of entries, never general-ledger legs: the chart of
// accounts belongs to the institution (ADR 0006).
package posting

import (
	"context"
	"time"
)

// Status is the three-state answer every external money system gives.
type Status int

const (
	Posted Status = iota
	Rejected
	Unknown
)

func (s Status) String() string {
	switch s {
	case Posted:
		return "posted"
	case Rejected:
		return "rejected"
	default:
		return "unknown"
	}
}

// Leg is one side of the business split: a role the money moved between, not a
// ledger code.
type Leg struct {
	Role        string `json:"role"`      // customer, funding-source, ...
	Direction   string `json:"direction"` // debit or credit
	AmountMinor int64  `json:"amount_minor"`
}

// Operation is what the platform sends. It says what happened, for how much,
// and under which stable reference the core will book it.
type Operation struct {
	OperationID     string `json:"operation_id"`
	IdempotencyKey  string `json:"idempotency_key"`
	OperationType   string `json:"operation_type"`
	AccountRef      string `json:"account_ref"`
	CoreAccountRef  string `json:"core_account_ref"`
	AmountMinor     int64  `json:"amount_minor"`
	Currency        string `json:"currency"`
	ValueDate       string `json:"value_date"` // YYYY-MM-DD
	ReferenceNumber string `json:"reference_number"`
	Narration       string `json:"narration"`
	Entries         []Leg  `json:"entries"`

	// ReversesReference is the reference of the operation a reversal undoes.
	ReversesReference string `json:"reverses_reference,omitempty"`
}

// Result is the core's answer.
type Result struct {
	Status   Status
	CoreRef  string
	Code     string
	Detail   string
	BookedAt time.Time
}

// Poster is the core's edge. Post must be idempotent on the operation's
// idempotency key; Enquire is the only trusted source for an unknown outcome.
type Poster interface {
	Post(ctx context.Context, op Operation) (Result, error)
	Enquire(ctx context.Context, referenceNumber string) (Result, error)
}
