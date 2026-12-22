//go:build integration

package transfer_test

import (
	"context"
	stderrors "errors"
	"testing"

	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/transfer"
)

func operator() caller.Identity {
	return caller.Identity{Subject: "ops-user", Scopes: []string{"command:execute"}}
}

// TestDisputeRegistersOncePerCase: a command is idempotent beyond its key, the
// case reference makes it so, and the registration is attributed.
func TestDisputeRegistersOncePerCase(t *testing.T) {
	f := newFixture(t)
	svc := transfer.NewService(f.store, f.dest, nil)
	ctx := context.Background()

	first, err := svc.RegisterDispute(ctx, operator(), "CASE-1", "01J-user",
		"customer says they did not receive it", []string{"01J-tx-1"})
	if err != nil {
		t.Fatalf("RegisterDispute: %v", err)
	}
	second, err := svc.RegisterDispute(ctx, operator(), "CASE-1", "01J-user",
		"customer says they did not receive it", []string{"01J-tx-1"})
	if err != nil {
		t.Fatalf("second RegisterDispute: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("two cases for one reference: %s and %s", first.ID, second.ID)
	}

	var disputes, audits int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM disputes`).Scan(&disputes); err != nil {
		t.Fatalf("count disputes: %v", err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_log`).Scan(&audits); err != nil {
		t.Fatalf("count audits: %v", err)
	}
	if disputes != 1 || audits != 1 {
		t.Fatalf("disputes = %d, audits = %d; want one of each", disputes, audits)
	}
}

func TestDisputeNeedsTheCommandScope(t *testing.T) {
	f := newFixture(t)
	svc := transfer.NewService(f.store, f.dest, nil)
	_, err := svc.RegisterDispute(context.Background(),
		caller.Identity{Subject: "customer", Scopes: []string{"transfer:create"}},
		"CASE-2", "01J-user", "reason", []string{"01J-tx"})
	if err == nil {
		t.Fatal("a customer registered a dispute")
	}
	var typed interface{ Status() int }
	if !stderrors.As(err, &typed) || typed.Status() != 403 {
		t.Fatalf("error = %v, want a 403", err)
	}
}
