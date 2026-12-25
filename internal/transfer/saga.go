// Package transfer orchestrates a payment across the platform and a remote
// destination. It owns the saga's state and no balance: every movement in the
// ledger belongs to the wallet, and every call to the destination is
// idempotent by the saga id.
package transfer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/donaina/echo/internal/platform/caller"
)

// The states a saga moves through. Only completed and failed are terminal.
const (
	StateReceived  = "received"  // accepted; nothing held
	StateReserved  = "reserved"  // held; nothing can have been sent
	StateSending   = "sending"   // the hold is committed; it may have been sent
	StateResolving = "resolving" // it may have been applied; ask, never guess
	StateApplied   = "applied"   // the destination was paid; the capture is owed
	StateReleasing = "releasing" // it will not be applied; the release is owed
	StateCompleted = "completed"
	StateFailed    = "failed"

	// Only sagas that captured before they were sent (ADR 0011) are in these.
	// Such a saga has a CaptureTxID, and finishes the way it started.
	StateDebited      = "debited"
	StateCompensating = "compensating"
)

// Request is the original instruction, stored so a resume never depends on
// the caller still being there.
type Request struct {
	FromAccount string `json:"from_account"`
	Destination string `json:"destination"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	Reference   string `json:"reference"`
}

// Saga is one transfer and where it is.
type Saga struct {
	ID            string
	TenantID      string
	State         string
	Request       Request
	CreatedBy     string
	CorrelationID string
	HoldID        *string
	CaptureTxID   *string
	Attempts      int32
	NextAttemptAt time.Time
	LastError     *string
	RemoteRef     *string
	FailureReason *string
	ValueDate     time.Time // the business date it was applied on; zero until then
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// CreditStatus is the only honest answer a remote destination gives: it
// applied, it refused, or it did not say.
type CreditStatus int

const (
	Applied CreditStatus = iota
	Rejected
	Unknown
)

func (s CreditStatus) String() string {
	switch s {
	case Applied:
		return "applied"
	case Rejected:
		return "rejected"
	default:
		return "unknown"
	}
}

// CreditRequest is one remote credit.
type CreditRequest struct {
	Reference   string
	Source      string
	Destination string
	AmountMinor int64
	Currency    string
}

// CreditResult is what the destination said, and what it calls the transfer.
type CreditResult struct {
	Status    CreditStatus
	RemoteRef string
	Code      string
	Detail    string

	// ValueDate is the business date an applied transfer settles on. Zero
	// means the day the answer arrived.
	ValueDate time.Time
}

// ErrNotSent marks a Credit error from before anything could reach the
// destination. The step is safe to run again; every other error is Unknown.
var ErrNotSent = errors.New("not sent")

func notSent(err error) error { return fmt.Errorf("%w: %w", ErrNotSent, err) }

// Destination is the remote side of a transfer. Both methods must be safe to
// call more than once with the same reference. Credit may answer Rejected only
// when no attempt with that reference can have moved money.
type Destination interface {
	Credit(ctx context.Context, req CreditRequest) (CreditResult, error)
	Enquiry(ctx context.Context, reference string) (CreditResult, error)
}

// Screener is a destination that can refuse a transfer before any money
// moves. Screen returns a *Rejection to refuse; any other error is retried.
// It runs before the hold, and again if the hold is retried, so it must be
// safe to repeat.
type Screener interface {
	Screen(ctx context.Context, req CreditRequest) error
}

// Wallet is the part of the wallet service the saga needs. Every method is
// idempotent, which is what makes a retry safe.
type Wallet interface {
	Hold(ctx context.Context, holdID, accountID string, amount int64, currency, reference string, ttl time.Duration) error
	// Commit stops a hold expiring. A *Rejection means the transfer must not
	// be sent; captured means the hold was captured already.
	Commit(ctx context.Context, holdID string) (captured bool, err error)
	Capture(ctx context.Context, holdID, destination string, valueDate time.Time) (transactionID string, err error)
	Release(ctx context.Context, holdID string) error
	Reverse(ctx context.Context, transactionID, reason string) error
}

// Rejection is a definitive refusal from the wallet or the destination. It
// changes the saga's path; it is never retried.
type Rejection struct {
	Code   string
	Detail string
}

func (r *Rejection) Error() string {
	if r.Detail == "" {
		return r.Code
	}
	return r.Code + ": " + r.Detail
}

func asRejection(err error) (*Rejection, bool) {
	var r *Rejection
	if errors.As(err, &r) {
		return r, true
	}
	return nil, false
}

// Event is the terminal fact a saga emits, written to the outbox in the same
// transaction as the state change.
type Event struct {
	Type string
	Data map[string]any
}

// Orchestrator drives due sagas, each one step at a time and many at once, so
// a destination slow to answer for one does not hold up the rest. Any number
// can run: the claim and the conditional transitions keep them out of each
// other's way.
type Orchestrator struct {
	store       *Store
	wallet      Wallet
	destination Destination
	logger      *slog.Logger

	// Concurrency is how many sagas are stepped at once.
	Concurrency int
	// Lease is how long a claim keeps other workers away. No step outlives it.
	Lease time.Duration
	// Answer is how long the destination has to answer one call. It leaves
	// room in the lease to act on the answer, or on its absence.
	Answer  time.Duration
	Poll    time.Duration
	Backoff time.Duration
	HoldTTL time.Duration

	// CaptureTo is the system account a capture pays into: settlement for a
	// destination the core books, rail for one the switch carried.
	CaptureTo string

	wake chan struct{}
}

// NewOrchestrator returns an Orchestrator with sensible defaults.
func NewOrchestrator(store *Store, wallet Wallet, destination Destination, logger *slog.Logger) *Orchestrator {
	return &Orchestrator{
		store:       store,
		wallet:      wallet,
		destination: destination,
		logger:      logger,
		Concurrency: 32,
		Lease:       30 * time.Second,
		Answer:      20 * time.Second,
		Poll:        time.Second,
		Backoff:     time.Second,
		HoldTTL:     15 * time.Minute,
		CaptureTo:   "settlement",
		wake:        make(chan struct{}, 1),
	}
}

// Wake tells Run there is new work without waiting for the poll.
func (o *Orchestrator) Wake() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// Run claims and steps due sagas until ctx is canceled, then returns once the
// steps it started have finished. It claims only what it can start at once: a
// saga waiting for a free slot would be using up its lease.
func (o *Orchestrator) Run(ctx context.Context) {
	o.logger.Info("orchestrator started", "lease", o.Lease, "concurrency", o.Concurrency)
	var steps sync.WaitGroup
	defer steps.Wait()
	slots := make(chan struct{}, o.Concurrency)
	for ctx.Err() == nil {
		if free := cap(slots) - len(slots); free > 0 {
			batch, err := o.store.Claim(ctx, int32(free), o.Lease)
			if err != nil && ctx.Err() == nil {
				o.logger.Warn("claim sagas", "err", err)
			}
			for _, s := range batch {
				slots <- struct{}{}
				steps.Go(func() {
					o.step(ctx, s)
					<-slots
					o.Wake() // its next step is due, and so may another saga be
				})
			}
		}
		select {
		case <-ctx.Done():
		case <-o.wake:
		case <-time.After(o.Poll):
		}
	}
}

// RunOnce claims one batch, takes one step of each saga in it, and waits for
// them all.
func (o *Orchestrator) RunOnce(ctx context.Context) (int, error) {
	batch, err := o.store.Claim(ctx, int32(o.Concurrency), o.Lease)
	if err != nil {
		return 0, err
	}
	var steps sync.WaitGroup
	for _, s := range batch {
		steps.Go(func() { o.step(ctx, s) })
	}
	steps.Wait()
	return len(batch), nil
}

// step takes one step of a claimed saga. A step that has started finishes,
// even during shutdown, but never outlives its lease.
func (o *Orchestrator) step(ctx context.Context, s Saga) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.Lease)
	defer cancel()
	log := o.logger.With("transfer", s.ID, "state", s.State)
	// Every wallet call is made as the transfer service, acting for the user
	// who opened the saga. The wallet checks that subject against the
	// account's owner.
	ctx = caller.WithIdentity(ctx, caller.Identity{
		Subject: s.CreatedBy,
		Scopes:  []string{"wallet:internal"},
	})
	switch s.State {
	case StateReceived:
		o.reserve(ctx, log, s)
	case StateReserved:
		o.commit(ctx, log, s)
	case StateSending, StateDebited:
		o.credit(ctx, log, s)
	case StateApplied:
		o.capture(ctx, log, s)
	case StateReleasing:
		o.release(ctx, log, s)
	case StateCompensating:
		o.compensate(ctx, log, s)
	case StateResolving:
		o.resolve(ctx, log, s)
	}
}

func (o *Orchestrator) reserve(ctx context.Context, log *slog.Logger, s Saga) {
	if screener, ok := o.destination.(Screener); ok {
		answer, cancel := context.WithTimeout(ctx, o.Answer)
		defer cancel()
		if err := screener.Screen(answer, creditRequest(s)); err != nil {
			if rej, ok := asRejection(err); ok {
				o.fail(ctx, log, s, StateReceived, rej.Code)
				return
			}
			o.retry(ctx, log, s, err)
			return
		}
	}
	err := o.wallet.Hold(ctx, s.ID, s.Request.FromAccount, s.Request.AmountMinor,
		s.Request.Currency, s.Request.Reference, o.HoldTTL)
	if err != nil {
		if rej, ok := asRejection(err); ok {
			o.fail(ctx, log, s, StateReceived, rej.Code)
			return
		}
		o.retry(ctx, log, s, err)
		return
	}
	o.advance(ctx, log, s, StateReceived, StateReserved, nil, nil)
}

// commit makes the hold permanent, which is what allows the transfer to be
// sent. A refusal is final and safe: nothing is sent from reserved.
func (o *Orchestrator) commit(ctx context.Context, log *slog.Logger, s Saga) {
	captured, err := o.wallet.Commit(ctx, s.ID)
	if err != nil {
		if rej, ok := asRejection(err); ok {
			reason := rej.Code
			if reason == "conflict" {
				reason = "hold_expired"
			}
			o.giveBack(ctx, log, s, reason)
			return
		}
		o.retry(ctx, log, s, err)
		return
	}
	if !captured {
		o.advance(ctx, log, s, StateReserved, StateSending, nil, nil)
		return
	}
	// A worker from before ADR 0011 captured this hold and died before it
	// said so. Capturing again returns its transaction; finish its way.
	txID, err := o.wallet.Capture(ctx, s.ID, o.CaptureTo, time.Time{})
	if err != nil {
		o.retry(ctx, log, s, err)
		return
	}
	o.advance(ctx, log, s, StateReserved, StateDebited, nil, &txID)
}

func (o *Orchestrator) credit(ctx context.Context, log *slog.Logger, s Saga) {
	answer, cancel := context.WithTimeout(ctx, o.Answer)
	defer cancel()
	result, err := o.destination.Credit(answer, creditRequest(s))
	if errors.Is(err, ErrNotSent) {
		o.retry(ctx, log, s, err)
		return
	}
	if err != nil {
		// A transport error is Unknown, never Rejected (Article VII).
		log.WarnContext(ctx, "destination outcome unknown", "err", err)
		o.advance(ctx, log, s, s.State, StateResolving, nil, nil)
		return
	}
	switch result.Status {
	case Applied:
		o.applied(ctx, log, s, result)
	case Rejected:
		o.giveBack(ctx, log, s, "destination_rejected")
	default:
		o.advance(ctx, log, s, s.State, StateResolving, nil, nil)
	}
}

// applied records that the destination was paid. The capture is its own step,
// so nothing that happens to it can lose the answer.
func (o *Orchestrator) applied(ctx context.Context, log *slog.Logger, s Saga, result CreditResult) {
	if s.CaptureTxID != nil {
		o.complete(ctx, log, s, result.RemoteRef, *s.CaptureTxID)
		return
	}
	valueDate := result.ValueDate
	if valueDate.IsZero() {
		valueDate = time.Now().UTC()
	}
	if err := o.store.MarkApplied(ctx, s.ID, s.State, result.RemoteRef, valueDate); err != nil {
		o.recordFailure(ctx, log, "applied", err)
	}
}

// giveBack records that the transfer will not be applied, before the money is
// returned. Were it returned first, a worker that died in between would send
// a transfer nothing is held for.
func (o *Orchestrator) giveBack(ctx context.Context, log *slog.Logger, s Saga, reason string) {
	to := StateReleasing
	if s.CaptureTxID != nil {
		to = StateCompensating
	}
	if _, err := o.store.Advance(ctx, s.ID, s.State, to, nil, nil, &reason); err != nil {
		o.recordFailure(ctx, log, "give back", err)
	}
}

// capture debits the source for a transfer the destination applied. The money
// has left, so there is no path but success: even a refusal is retried, and
// SagaUncaptured is what tells someone.
func (o *Orchestrator) capture(ctx context.Context, log *slog.Logger, s Saga) {
	txID, err := o.wallet.Capture(ctx, s.ID, o.CaptureTo, s.ValueDate)
	if err != nil {
		log.ErrorContext(ctx, "applied transfer is not debited", "err", err)
		o.retry(ctx, log, s, err)
		return
	}
	var remoteRef string
	if s.RemoteRef != nil {
		remoteRef = *s.RemoteRef
	}
	o.complete(ctx, log, s, remoteRef, txID)
}

// release returns the reservation of a transfer that will not be applied. It
// is retried until it succeeds: a committed hold does not expire.
func (o *Orchestrator) release(ctx context.Context, log *slog.Logger, s Saga) {
	if err := o.wallet.Release(ctx, s.ID); err != nil {
		o.retry(ctx, log, s, err)
		return
	}
	reason := "destination_rejected"
	if s.FailureReason != nil {
		reason = *s.FailureReason
	}
	o.fail(ctx, log, s, StateReleasing, reason)
}

func creditRequest(s Saga) CreditRequest {
	return CreditRequest{
		Reference:   s.ID,
		Source:      s.Request.FromAccount,
		Destination: s.Request.Destination,
		AmountMinor: s.Request.AmountMinor,
		Currency:    s.Request.Currency,
	}
}

// compensate reverses the debit of a saga that captured first.
func (o *Orchestrator) compensate(ctx context.Context, log *slog.Logger, s Saga) {
	if s.CaptureTxID == nil {
		o.fail(ctx, log, s, StateCompensating, "no capture transaction to reverse")
		return
	}
	err := o.wallet.Reverse(ctx, *s.CaptureTxID, "destination rejected")
	if err != nil {
		if rej, ok := asRejection(err); ok {
			log.ErrorContext(ctx, "compensation failed", "code", rej.Code)
			o.fail(ctx, log, s, StateCompensating, "compensation_failed: "+rej.Code)
			return
		}
		o.retry(ctx, log, s, err)
		return
	}
	o.fail(ctx, log, s, StateCompensating, "destination_rejected")
}

func (o *Orchestrator) resolve(ctx context.Context, log *slog.Logger, s Saga) {
	answer, cancel := context.WithTimeout(ctx, o.Answer)
	defer cancel()
	result, err := o.destination.Enquiry(answer, s.ID)
	if err != nil {
		o.retry(ctx, log, s, err)
		return
	}
	switch result.Status {
	case Applied:
		o.applied(ctx, log, s, result)
	case Rejected:
		o.giveBack(ctx, log, s, "destination_rejected")
	default:
		// Still unknown. The hold stays: parked, not guessed.
		o.retry(ctx, log, s, errors.New("destination still says unknown"))
	}
}

func (o *Orchestrator) complete(ctx context.Context, log *slog.Logger, s Saga, remoteRef, captureTxID string) {
	event := Event{
		Type: "transfer.completed",
		Data: map[string]any{
			"transfer_id":  s.ID,
			"user_id":      s.CreatedBy,
			"from_account": s.Request.FromAccount,
			"destination":  s.Request.Destination,
			"amount_minor": s.Request.AmountMinor,
			"currency":     s.Request.Currency,
			"reference":    s.Request.Reference,
			"remote_ref":   remoteRef,
		},
	}
	if _, err := o.store.AdvanceWithEvent(ctx, s.ID, s.State, StateCompleted,
		&remoteRef, &captureTxID, nil, event); err != nil {
		o.recordFailure(ctx, log, "complete", err)
		return
	}
	log.InfoContext(ctx, "transfer completed")
}

func (o *Orchestrator) fail(ctx context.Context, log *slog.Logger, s Saga, from, reason string) {
	event := Event{
		Type: "transfer.failed",
		Data: map[string]any{
			"transfer_id":    s.ID,
			"user_id":        s.CreatedBy,
			"from_account":   s.Request.FromAccount,
			"destination":    s.Request.Destination,
			"amount_minor":   s.Request.AmountMinor,
			"currency":       s.Request.Currency,
			"reference":      s.Request.Reference,
			"failure_reason": reason,
		},
	}
	if _, err := o.store.AdvanceWithEvent(ctx, s.ID, from, StateFailed,
		nil, nil, &reason, event); err != nil {
		o.recordFailure(ctx, log, "fail", err)
		return
	}
	log.WarnContext(ctx, "transfer failed", "reason", reason)
}

func (o *Orchestrator) advance(ctx context.Context, log *slog.Logger, s Saga, from, to string, remoteRef, captureTxID *string) {
	if _, err := o.store.Advance(ctx, s.ID, from, to, remoteRef, captureTxID, nil); err != nil {
		o.recordFailure(ctx, log, "advance", err)
	}
}

func (o *Orchestrator) recordFailure(ctx context.Context, log *slog.Logger, step string, err error) {
	if errors.Is(err, ErrStale) {
		log.InfoContext(ctx, "saga moved on without us", "step", step)
		return
	}
	log.ErrorContext(ctx, "record step", "step", step, "err", err) // the lease expires: it runs again
}

func (o *Orchestrator) retry(ctx context.Context, log *slog.Logger, s Saga, cause error) {
	delay := o.backoff(s.Attempts)
	if err := o.store.Retry(ctx, s.ID, s.State, cause.Error(), delay); err != nil {
		log.ErrorContext(ctx, "schedule retry", "err", err)
	}
	log.WarnContext(ctx, "step failed, retrying", "attempt", s.Attempts+1, "in", delay, "err", cause)
}

// backoff doubles per attempt, up to a minute, with jitter.
func (o *Orchestrator) backoff(attempts int32) time.Duration {
	d := o.Backoff << min(attempts, 6)
	if d > time.Minute {
		d = time.Minute
	}
	return d/2 + rand.N(d/2+1)
}
