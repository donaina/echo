// Package rail is the platform's edge to the instant payments switch: name
// enquiry, an outbound transfer, and a status query. The switch answers in
// its own codes; this package turns them into applied, rejected or unknown,
// and an unmapped code is always unknown (Article VII).
package rail

import "context"

// Status is the switch's three-state answer.
type Status int

const (
	Applied Status = iota
	Rejected
	Unknown
)

func (s Status) String() string {
	switch s {
	case Applied:
		return "applied"
	case Rejected:
		return "rejected"
	default:
		return "unknown"
	}
}

// Enquiry is the answer to "who owns this account?". Ref is the switch's
// reference for that answer, which an outbound transfer names.
type Enquiry struct {
	Ref      string
	Name     string
	BankCode string
}

// Request is one outbound instruction. The instruction id is generated once
// and is what a status query names.
type Request struct {
	SessionID          string
	InstructionID      string
	SourceAccount      string
	DestinationAccount string
	DestinationBank    string
	AmountMinor        int64
	Currency           string
	Narration          string
	ReferenceNumber    string
	NameEnquiryRef     string
}

// Result is what the switch said, and what it calls the transfer.
type Result struct {
	Status  Status
	RailRef string
	Code    string
	Detail  string
}

// Rail is the switch's three operations.
type Rail interface {
	NameEnquiry(ctx context.Context, accountNumber, bankCode string) (Enquiry, error)
	Transfer(ctx context.Context, req Request) (Result, error)
	StatusQuery(ctx context.Context, sessionID, instructionID string) (Result, error)
}
