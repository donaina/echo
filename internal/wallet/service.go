package wallet

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/donaina/echo/internal/ledger"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/wallet/posting"
)

// Tenant is the single tenant this release serves (ADR 0007). When the
// gateway resolves a tenant from the authenticated principal, this becomes a
// parameter and the column is already there.
const Tenant = "t_main"

// Page sizes for entry listings.
const (
	DefaultPageSize = 20
	MaxPageSize     = 100
)

// Service validates requests and applies the wallet's rules. It knows nothing
// about HTTP, so every way into the service gets the same validation.
type Service struct {
	store *Store
	core  posting.Poster
}

// WithCore sets the core that settling a refused posting asks.
func (s *Service) WithCore(core posting.Poster) *Service {
	s.core = core
	return s
}

// NewService returns a Service over store.
func NewService(store *Store) *Service {
	return &Service{store: store}
}

// FundCommand credits a wallet.
type FundCommand struct {
	WalletID    string
	AmountMinor int64
	Currency    string
	SourceRef   string
	Reference   string
}

// WithdrawCommand debits a wallet.
type WithdrawCommand struct {
	WalletID       string
	AmountMinor    int64
	Currency       string
	DestinationRef string
	Reference      string
}

// TransferCommand moves money between two wallets.
type TransferCommand struct {
	FromAccount string
	ToAccount   string
	AmountMinor int64
	Currency    string
	Reference   string
}

// Fund credits a wallet from the settlement account.
func (s *Service) Fund(ctx context.Context, actor Actor, cmd FundCommand, correlationID string) (ledger.Transaction, error) {
	id, err := requireID("wallet_id", cmd.WalletID)
	if err != nil {
		return ledger.Transaction{}, err
	}
	if err := requireAmount(cmd.AmountMinor); err != nil {
		return ledger.Transaction{}, err
	}
	if err := requireCurrency(cmd.Currency); err != nil {
		return ledger.Transaction{}, err
	}
	return s.store.Fund(ctx, actor, id, ledger.AmountMinor(cmd.AmountMinor), cmd.Currency,
		strings.TrimSpace(cmd.SourceRef), strings.TrimSpace(cmd.Reference), correlationID)
}

// RailCreditCommand is an inbound rail payment: the switch credited us, and
// the money belongs in this wallet.
type RailCreditCommand struct {
	AccountID        string
	AmountMinor      int64
	Currency         string
	Instruction      string // the rail's instruction id, for the record
	Reference        string
	FallbackSuspense bool   // route to suspense when the destination cannot be credited
	ValueDate        string // YYYY-MM-DD the switch settles it on; empty for today
}

// CreditFromRail books an inbound rail credit. It is idempotent at the
// transport boundary on the rail instruction id, so a retried delivery credits
// once.
func (s *Service) CreditFromRail(ctx context.Context, actor Actor, cmd RailCreditCommand, correlationID string) (ledger.Transaction, error) {
	id, err := requireID("account_id", cmd.AccountID)
	if err != nil {
		return ledger.Transaction{}, err
	}
	if err := requireAmount(cmd.AmountMinor); err != nil {
		return ledger.Transaction{}, err
	}
	if err := requireCurrency(cmd.Currency); err != nil {
		return ledger.Transaction{}, err
	}
	if !actor.Has("wallet:internal") {
		return ledger.Transaction{}, apperr.New(apperr.Forbidden,
			"an inbound rail credit requires the transfer service")
	}
	var on time.Time
	if cmd.ValueDate != "" {
		if on, err = time.Parse(time.DateOnly, cmd.ValueDate); err != nil {
			return ledger.Transaction{}, validation("value_date", "must be YYYY-MM-DD")
		}
		// The switch's day starts before ours does in UTC.
		if on.After(time.Now().UTC().AddDate(0, 0, 1)) {
			return ledger.Transaction{}, validation("value_date", "must not be later than tomorrow")
		}
	}
	reference := strings.TrimSpace(cmd.Reference)
	if reference == "" {
		reference = cmd.Instruction
	}

	if cmd.FallbackSuspense {
		// An inbound to an unknown or frozen account lands in suspense, not in
		// the void: the money is visible and reconcilable.
		if _, err := s.store.Account(ctx, id); err != nil || !creditableAccount(ctx, s.store, id) {
			suspense, err := s.store.SystemAccount(ctx, Tenant, ledger.AccountSuspense, cmd.Currency)
			if err != nil {
				return ledger.Transaction{}, err
			}
			id = suspense.ID
		}
	}

	return s.store.CreditFromRail(ctx, actor, id, ledger.AmountMinor(cmd.AmountMinor),
		cmd.Currency, cmd.Instruction, reference, correlationID, on)
}

// creditableAccount reports whether a wallet can receive money.
func creditableAccount(ctx context.Context, store *Store, id string) bool {
	acc, err := store.Account(ctx, id)
	if err != nil {
		return false
	}
	return acc.Status != ledger.StatusClosed && acc.Status != ledger.StatusFrozen
}

// Withdraw debits a wallet into the settlement account.
func (s *Service) Withdraw(ctx context.Context, actor Actor, cmd WithdrawCommand, correlationID string) (ledger.Transaction, error) {
	id, err := requireID("wallet_id", cmd.WalletID)
	if err != nil {
		return ledger.Transaction{}, err
	}
	if err := requireAmount(cmd.AmountMinor); err != nil {
		return ledger.Transaction{}, err
	}
	if err := requireCurrency(cmd.Currency); err != nil {
		return ledger.Transaction{}, err
	}
	return s.store.Withdraw(ctx, actor, id, ledger.AmountMinor(cmd.AmountMinor), cmd.Currency,
		strings.TrimSpace(cmd.DestinationRef), strings.TrimSpace(cmd.Reference), correlationID)
}

// Transfer moves money between two wallets.
func (s *Service) Transfer(ctx context.Context, actor Actor, cmd TransferCommand, correlationID string) (ledger.Transaction, error) {
	from, err := requireID("from_account", cmd.FromAccount)
	if err != nil {
		return ledger.Transaction{}, err
	}
	to, err := requireID("to_account", cmd.ToAccount)
	if err != nil {
		return ledger.Transaction{}, err
	}
	if err := requireAmount(cmd.AmountMinor); err != nil {
		return ledger.Transaction{}, err
	}
	if err := requireCurrency(cmd.Currency); err != nil {
		return ledger.Transaction{}, err
	}
	return s.store.InternalTransfer(ctx, actor, from, to, ledger.AmountMinor(cmd.AmountMinor), cmd.Currency,
		strings.TrimSpace(cmd.Reference), correlationID)
}

// HoldCommand reserves money in a wallet.
type HoldCommand struct {
	HoldID      string
	AccountID   string
	AmountMinor int64
	Currency    string
	Reference   string
	TTL         time.Duration
}

// PlaceHold reserves money for a transfer that has not settled yet.
func (s *Service) PlaceHold(ctx context.Context, actor Actor, cmd HoldCommand) (ledger.Hold, error) {
	holdID, err := requireID("hold_id", cmd.HoldID)
	if err != nil {
		return ledger.Hold{}, err
	}
	accountID, err := requireID("account_id", cmd.AccountID)
	if err != nil {
		return ledger.Hold{}, err
	}
	if err := requireAmount(cmd.AmountMinor); err != nil {
		return ledger.Hold{}, err
	}
	if err := requireCurrency(cmd.Currency); err != nil {
		return ledger.Hold{}, err
	}
	ttl := cmd.TTL
	if ttl == 0 {
		ttl = 15 * time.Minute
	}
	if ttl < time.Second || ttl > 24*time.Hour {
		return ledger.Hold{}, validation("ttl_seconds", "must be between 1 second and 24 hours")
	}
	return s.store.PlaceHold(ctx, actor, holdID, accountID, ledger.AmountMinor(cmd.AmountMinor),
		cmd.Currency, strings.TrimSpace(cmd.Reference), ttl)
}

// CommitHold stops a hold expiring before its transfer is sent.
func (s *Service) CommitHold(ctx context.Context, actor Actor, holdID string) (ledger.Hold, error) {
	id, err := requireID("hold_id", holdID)
	if err != nil {
		return ledger.Hold{}, err
	}
	return s.store.CommitHold(ctx, actor, id)
}

// Capture turns a hold into money movement. valueDate is the YYYY-MM-DD
// business date it settles on, or empty for today.
func (s *Service) Capture(ctx context.Context, actor Actor, holdID, destination, valueDate string) (ledger.Hold, ledger.Transaction, error) {
	id, err := requireID("hold_id", holdID)
	if err != nil {
		return ledger.Hold{}, ledger.Transaction{}, err
	}
	if destination == "" {
		destination = string(ledger.AccountSettlement)
	}
	if destination != string(ledger.AccountSettlement) && destination != string(ledger.AccountRail) {
		return ledger.Hold{}, ledger.Transaction{}, validation("destination", "must be settlement or rail")
	}
	var on time.Time
	if valueDate != "" {
		if on, err = time.Parse(time.DateOnly, valueDate); err != nil {
			return ledger.Hold{}, ledger.Transaction{}, validation("value_date", "must be YYYY-MM-DD")
		}
		if on.After(time.Now().UTC()) {
			return ledger.Hold{}, ledger.Transaction{}, validation("value_date", "must not be in the future")
		}
	}
	return s.store.Capture(ctx, actor, id, destination, on)
}

// Release returns a reservation without moving money.
func (s *Service) Release(ctx context.Context, actor Actor, holdID string) (ledger.Hold, error) {
	id, err := requireID("hold_id", holdID)
	if err != nil {
		return ledger.Hold{}, err
	}
	return s.store.Release(ctx, actor, id)
}

// Reverse posts the equal-and-opposite transaction. Compensation uses it when
// a remote destination rejects a debit that has already been captured.
func (s *Service) Reverse(ctx context.Context, actor Actor, transactionID, reason, correlationID string) (ledger.Transaction, error) {
	id, err := requireID("transaction_id", transactionID)
	if err != nil {
		return ledger.Transaction{}, err
	}
	if strings.TrimSpace(reason) == "" {
		return ledger.Transaction{}, validation("reason", "must not be empty")
	}
	return s.store.Reverse(ctx, actor, id, correlationID, strings.TrimSpace(reason), time.Now().UTC())
}

// Mapping is an account's link to the core banking system.
type Mapping struct {
	PaymentsAccountID string
	CoreAccountRef    string
	CoreProduct       string
	Status            string
}

// SetMapping records the core account a payments account posts against. It is
// onboarding data, so it is an operator action.
func (s *Service) SetMapping(ctx context.Context, actor Actor, accountID, coreRef, product string) (Mapping, error) {
	id, err := requireID("account_id", accountID)
	if err != nil {
		return Mapping{}, err
	}
	if strings.TrimSpace(coreRef) == "" {
		return Mapping{}, validation("core_account_ref", "must not be empty")
	}
	if !actor.Has("wallet:write") {
		return Mapping{}, apperr.New(apperr.Forbidden, "mapping an account requires wallet:write")
	}
	acc, err := s.store.Account(ctx, id)
	if err != nil {
		return Mapping{}, err
	}
	if err := Authorize(actor, acc, NeedFund); err != nil {
		return Mapping{}, err
	}
	row, err := s.store.UpsertMapping(ctx, id, strings.TrimSpace(coreRef), strings.TrimSpace(product))
	if err != nil {
		return Mapping{}, err
	}
	return Mapping{
		PaymentsAccountID: row.PaymentsAccountID, CoreAccountRef: row.CoreAccountRef,
		CoreProduct: row.CoreProduct, Status: row.Status,
	}, nil
}

// PostingView is one posting as reconciliation reads it.
type PostingView struct {
	ID              string
	ReferenceNumber string
	TransactionID   string
	OperationType   string
	AccountID       string
	AmountMinor     int64
	Currency        string
	ValueDate       time.Time
	Status          string
	CoreRef         *string
}

// Postings returns the postings for a date range: the movement the core must
// have booked. Reconciliation reads this instead of the entries, because the
// posting is what the core was asked for.
func (s *Service) Postings(ctx context.Context, actor Actor, from, to time.Time, currency string) ([]PostingView, error) {
	if !actor.Has("wallet:read") {
		return nil, apperr.New(apperr.Forbidden, "reading postings requires wallet:read")
	}
	if !ledger.ValidCurrency(currency) {
		return nil, validation("currency", "must be a three-letter ISO 4217 code")
	}
	if to.Before(from) {
		return nil, validation("to", "must not be before from")
	}
	rows, err := s.store.PostingsBetween(ctx, from, to, currency)
	if err != nil {
		return nil, err
	}
	out := make([]PostingView, 0, len(rows))
	for _, p := range rows {
		out = append(out, PostingView(p))
	}
	return out, nil
}

// Wallet returns a customer wallet and its derived balances. A system account
// is not a wallet and does not exist to this service's callers.
func (s *Service) Wallet(ctx context.Context, actor Actor, id string) (WalletView, error) {
	id, err := requireID("wallet_id", id)
	if err != nil {
		return WalletView{}, err
	}
	w, err := s.store.Wallet(ctx, actor, id)
	if err != nil {
		return WalletView{}, err
	}
	if w.Account.Type != ledger.AccountWallet {
		return WalletView{}, apperr.New(apperr.AccountNotFound, "no wallet with that id")
	}
	return w, nil
}

// Entries returns one page of a wallet's entries, newest first.
func (s *Service) Entries(ctx context.Context, actor Actor, id, cursor string, limit int) (EntryPage, error) {
	if _, err := s.Wallet(ctx, actor, id); err != nil {
		return EntryPage{}, err
	}
	if limit == 0 {
		limit = DefaultPageSize
	}
	if limit < 1 || limit > MaxPageSize {
		return EntryPage{}, validation("limit",
			fmt.Sprintf("must be between 1 and %d", MaxPageSize))
	}
	return s.store.Entries(ctx, actor, id, cursor, limit)
}

func requireID(field, raw string) (string, error) {
	id, err := ulid.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", validation(field, "must be a ULID")
	}
	return id.String(), nil
}

func requireAmount(amount int64) error {
	if amount <= 0 {
		return validation("amount_minor", "must be a positive number of minor units")
	}
	return nil
}

func requireCurrency(currency string) error {
	if !ledger.ValidCurrency(currency) {
		return validation("currency", "must be a three-letter ISO 4217 code")
	}
	return nil
}

// CreateWallet opens a customer wallet owned by the caller, in one currency.
func (s *Service) CreateWallet(ctx context.Context, actor Actor, currency string) (ledger.Account, error) {
	if actor.Subject == "" {
		return ledger.Account{}, apperr.New(apperr.Forbidden,
			"only a user can open a wallet")
	}
	if !ledger.ValidCurrency(currency) {
		return ledger.Account{}, validation("currency",
			"must be a three-letter ISO 4217 code")
	}
	// We support a currency when there is a settlement account to fund it.
	if _, err := s.store.SystemAccount(ctx, Tenant, ledger.AccountSettlement, currency); err != nil {
		return ledger.Account{}, validation("currency", "unsupported currency")
	}
	owner := actor.Subject
	account, err := ledger.OpenAccount(ledger.NewAccount{
		TenantID: Tenant,
		OwnerRef: &owner,
		Type:     ledger.AccountWallet,
		Currency: currency,
	})
	if err != nil {
		return ledger.Account{}, err
	}
	created, err := s.store.CreateAccount(ctx, account)
	if err != nil {
		return ledger.Account{}, err
	}
	return created, nil
}

func validation(field, message string) error {
	return apperr.New(apperr.ValidationFailed, fmt.Sprintf("%s %s", field, message)).
		WithMeta("field", field)
}
