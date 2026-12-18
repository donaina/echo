package rail

import (
	"context"
	"errors"
	"sync"
)

// Simulator is the rail before certification: deterministic, scriptable, and
// able to reproduce the cases that break systems — a hang after applying, a
// refusal after applying, and a duplicate delivery.
type Simulator struct {
	mu       sync.Mutex
	scripted map[string][]Status // outcomes per instruction id, one per Transfer call
	applied  map[string]Request
	queries  map[string]Status // what StatusQuery reports; default derives from applied
}

// NewSimulator returns a simulator that applies every instruction.
func NewSimulator() *Simulator {
	return &Simulator{
		scripted: map[string][]Status{},
		applied:  map[string]Request{},
		queries:  map[string]Status{},
	}
}

// Script queues the outcomes Transfer returns for an instruction, one per
// call. Once the queue is empty, Transfer applies.
func (s *Simulator) Script(instructionID string, outcomes ...Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scripted[instructionID] = append(s.scripted[instructionID], outcomes...)
}

// OnQuery overrides what StatusQuery reports for an instruction.
func (s *Simulator) OnQuery(instructionID string, status Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries[instructionID] = status
}

// Applied reports whether the instruction actually moved money.
func (s *Simulator) Applied(instructionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.applied[instructionID]
	return ok
}

// NameEnquiry answers for any account except one ending in 0000, which is the
// "no such account" case the tests use.
func (s *Simulator) NameEnquiry(_ context.Context, accountNumber, bankCode string) (Enquiry, error) {
	if len(accountNumber) >= 4 && accountNumber[len(accountNumber)-4:] == "0000" {
		return Enquiry{}, errors.New("rail: no such account")
	}
	return Enquiry{
		Ref:      "ne-" + bankCode + "-" + accountNumber,
		Name:     "ACCOUNT HOLDER " + accountNumber[len(accountNumber)-4:],
		BankCode: bankCode,
	}, nil
}

// Transfer applies or refuses per the script.
func (s *Simulator) Transfer(_ context.Context, req Request) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, done := s.applied[req.InstructionID]; done {
		return Result{Status: Applied, RailRef: "nip-" + req.InstructionID}, nil
	}
	status := Applied
	if queue := s.scripted[req.InstructionID]; len(queue) > 0 {
		status = queue[0]
		s.scripted[req.InstructionID] = queue[1:]
	}
	switch status {
	case Applied:
		s.applied[req.InstructionID] = req
		return Result{Status: Applied, RailRef: "nip-" + req.InstructionID}, nil
	case Rejected:
		return Result{Status: Rejected, Code: "51", Detail: "insufficient funds at the destination"}, nil
	default:
		return Result{Status: Unknown, Code: "99", Detail: "no response from the switch"}, nil
	}
}

// StatusQuery reports the scripted truth, or what was actually applied.
func (s *Simulator) StatusQuery(_ context.Context, _, instructionID string) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if status, ok := s.queries[instructionID]; ok {
		return result(instructionID, status), nil
	}
	if _, done := s.applied[instructionID]; done {
		return Result{Status: Applied, RailRef: "nip-" + instructionID}, nil
	}
	return Result{Status: Unknown, Code: "99", Detail: "still unknown"}, nil
}

func result(instructionID string, status Status) Result {
	switch status {
	case Applied:
		return Result{Status: Applied, RailRef: "nip-" + instructionID}
	case Rejected:
		return Result{Status: Rejected, Code: "52", Detail: "no such account"}
	}
	return Result{Status: Unknown, Code: "99"}
}
