package rail

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// Simulator is the rail before certification: deterministic, scriptable, and
// able to reproduce the cases that break systems — a hang after applying, a
// refusal after applying, and a duplicate delivery.
type Simulator struct {
	mu       sync.Mutex
	scripted map[string][]Status // outcomes per instruction id, one per Transfer call
	applied  map[string]Request
	queries  map[string]Status // what StatusQuery reports; default derives from applied
	journal  *os.File          // nil keeps everything in memory

	// Delay is how long the switch takes to answer, after it has acted.
	Delay time.Duration
}

// Account number endings that make an unscripted simulator misbehave, so a
// client outside the process can ask for each outcome.
const (
	EndsNoAccount   = "0000" // name enquiry finds nobody
	EndsRefused     = "0051" // the switch refuses the transfer
	EndsLostAnswer  = "0099" // applied, but the answer never arrives; the status query knows
	EndsUnexplained = "0098" // the switch can never say what happened
)

// NewSimulator returns a simulator that applies every instruction.
func NewSimulator() *Simulator {
	return &Simulator{
		scripted: map[string][]Status{},
		applied:  map[string]Request{},
		queries:  map[string]Status{},
	}
}

// OpenSimulator returns a simulator that remembers its answers in the file at
// path. A real switch does not forget a payment because its client crashed, and
// a simulator inside that client must not either.
func OpenSimulator(path string) (*Simulator, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("rail: open the simulator's journal: %w", err)
	}
	s := NewSimulator()
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		status, id, ok := strings.Cut(lines.Text(), " ")
		switch {
		case ok && status == "applied":
			s.applied[id] = Request{InstructionID: id}
		case ok && status == "rejected":
			s.queries[id] = Rejected
		}
	}
	if err := lines.Err(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("rail: read the simulator's journal: %w", err)
	}
	s.journal = f
	return s, nil
}

// remember writes an answer down before anyone hears it.
func (s *Simulator) remember(status, instructionID string) error {
	if s.journal == nil {
		return nil
	}
	_, err := fmt.Fprintf(s.journal, "%s %s\n", status, instructionID)
	return err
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

// NameEnquiry answers for any account except one ending in EndsNoAccount.
func (s *Simulator) NameEnquiry(_ context.Context, accountNumber, bankCode string) (Enquiry, error) {
	if strings.HasSuffix(accountNumber, EndsNoAccount) {
		return Enquiry{}, errors.New("rail: no such account")
	}
	return Enquiry{
		Ref:      "ne-" + bankCode + "-" + accountNumber,
		Name:     "ACCOUNT HOLDER " + accountNumber[len(accountNumber)-4:],
		BankCode: bankCode,
	}, nil
}

// Transfer applies or refuses per the script, then per the account number.
func (s *Simulator) Transfer(ctx context.Context, req Request) (Result, error) {
	result, err := s.transfer(req)
	if s.Delay > 0 {
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(s.Delay):
		}
	}
	return result, err
}

func (s *Simulator) transfer(req Request) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, done := s.applied[req.InstructionID]; done {
		return Result{Status: Applied, RailRef: "nip-" + req.InstructionID}, nil
	}
	status := Applied
	if queue := s.scripted[req.InstructionID]; len(queue) > 0 {
		status = queue[0]
		s.scripted[req.InstructionID] = queue[1:]
	} else {
		switch {
		case strings.HasSuffix(req.DestinationAccount, EndsRefused):
			if err := s.remember("rejected", req.InstructionID); err != nil {
				return Result{}, err
			}
			s.queries[req.InstructionID] = Rejected
			status = Rejected
		case strings.HasSuffix(req.DestinationAccount, EndsLostAnswer):
			if err := s.remember("applied", req.InstructionID); err != nil {
				return Result{}, err
			}
			s.applied[req.InstructionID] = req
			status = Unknown
		case strings.HasSuffix(req.DestinationAccount, EndsUnexplained):
			status = Unknown
		}
	}
	switch status {
	case Applied:
		if err := s.remember("applied", req.InstructionID); err != nil {
			return Result{}, err
		}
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
