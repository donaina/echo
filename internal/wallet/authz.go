package wallet

import (
	"github.com/donaina/echo/internal/ledger"
	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
)

// Actor is the verified caller of a wallet request.
type Actor struct {
	Service string
	Subject string
	Scopes  []string
}

// ActorFrom converts a verified caller identity.
func ActorFrom(id caller.Identity) Actor {
	return Actor{Service: id.Service, Subject: id.Subject, Scopes: id.Scopes}
}

// Has reports whether the actor holds scope.
func (a Actor) Has(scope string) bool {
	for _, s := range a.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// CreatedBy names the actor on anything that records one: the user when a
// user made the call, the service when a service did.
func (a Actor) CreatedBy() string {
	if a.Subject != "" {
		return a.Subject
	}
	return a.Service
}

// owns reports whether the actor is the account's owner. A system account has
// no owner and is owned by no user.
func (a Actor) owns(acc ledger.Account) bool {
	return acc.OwnerRef != nil && a.Subject != "" && *acc.OwnerRef == a.Subject
}

// Need is what the route is trying to do.
type Need int

const (
	// NeedRead is a wallet or entry read.
	NeedRead Need = iota
	// NeedFund credits a wallet. Only an operator does this.
	NeedFund
	// NeedWithdraw debits a wallet. Only its owner does this.
	NeedWithdraw
	// NeedTransfer debits the source of a transfer. Only its owner does this.
	NeedTransfer
	// NeedInternal is a hold, capture, release or reversal made by the
	// transfer service on behalf of the wallet's owner.
	NeedInternal
	// NeedReviewHold is the back office placing a hold to stop money while a
	// human decides. It is an operator command, not a saga step.
	NeedReviewHold
	// NeedRailCredit is an inbound rail payment. The switch names the
	// account, and money arriving from outside is always allowed to land;
	// the transfer service is the trusted party that says it arrived.
	NeedRailCredit
)

// Authorize decides whether the actor may do need against acc. It is called
// with the account row loaded — and, on a money path, loaded under the lock —
// so the decision cannot be made against stale ownership.
func Authorize(a Actor, acc ledger.Account, need Need) error {
	switch need {
	case NeedRead:
		if a.owns(acc) || a.Has("wallet:read") {
			return nil
		}
	case NeedFund:
		if a.Has("wallet:write") {
			return nil
		}
	case NeedWithdraw, NeedTransfer:
		if a.owns(acc) {
			return nil
		}
	case NeedReviewHold:
		if a.Has("command:execute") {
			return nil
		}
	case NeedRailCredit:
		if a.Has("wallet:internal") {
			return nil
		}
	case NeedInternal:
		if !a.Has("wallet:internal") {
			break
		}
		// The transfer service acts for a user. It may only touch that
		// user's wallets (or a system account, which has no owner).
		if acc.OwnerRef == nil || a.owns(acc) || a.Has("wallet:write") {
			return nil
		}
	}
	return apperr.New(apperr.Forbidden, "the caller may not do that to this account")
}
