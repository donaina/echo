//go:build integration

package wallet_test

import (
	"github.com/donaina/echo/internal/ledger"
	"github.com/donaina/echo/internal/wallet"
)

// owner is the actor for a wallet's owner acting through the gateway.
func asOwner(acc ledger.Account) wallet.Actor {
	a := wallet.Actor{Service: "gateway", Scopes: []string{"wallet:read", "transfer:create"}}
	if acc.OwnerRef != nil {
		a.Subject = *acc.OwnerRef
	}
	return a
}

// operator funds wallets and reads any of them.
func operator() wallet.Actor {
	return wallet.Actor{
		Service: "gateway",
		Subject: "ops-user",
		Scopes:  []string{"wallet:read", "wallet:write", "transfer:create", "transfer:read"},
	}
}

// saga is the transfer service acting for the wallet's owner.
func saga(acc ledger.Account) wallet.Actor {
	a := wallet.Actor{Service: "transfer", Scopes: []string{"wallet:internal"}}
	if acc.OwnerRef != nil {
		a.Subject = *acc.OwnerRef
	}
	return a
}

// remedy is an operator compensating a transaction it did not originate.
func remedy() wallet.Actor {
	return wallet.Actor{
		Service: "ops",
		Subject: "operator-1",
		Scopes:  []string{"wallet:internal", "wallet:write"},
	}
}
