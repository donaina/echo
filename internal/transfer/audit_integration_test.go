//go:build integration

package transfer_test

import (
	"context"
	"testing"

	"github.com/donaina/echo/internal/transfer"
)

// TestDisputeWithoutItsAuditIsNotRegistered: the dispute and its audit row
// commit together, so a retry after a failed audit registers it properly.
func TestDisputeWithoutItsAuditIsNotRegistered(t *testing.T) {
	f := newFixture(t)
	svc := transfer.NewService(f.store, f.dest, nil)
	ctx := context.Background()
	exec := func(sql string) {
		if _, err := f.pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	count := func(sql string) (n int) {
		if err := f.pool.QueryRow(ctx, sql).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	register := func() error {
		_, err := svc.RegisterDispute(ctx, operator(), "CASE-9", "01J-user", "not received", []string{"01J-tx-9"})
		return err
	}

	exec(`ALTER TABLE audit_log ADD CONSTRAINT refuse_audit CHECK (false) NOT VALID`)
	if register() == nil {
		t.Error("a dispute was registered without its audit row")
	}
	exec(`ALTER TABLE audit_log DROP CONSTRAINT refuse_audit`)
	if err := register(); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if d, a := count(`SELECT count(*) FROM disputes`), count(`SELECT count(*) FROM audit_log`); d != 1 || a != 1 {
		t.Fatalf("disputes = %d, audit rows = %d; want 1 and 1", d, a)
	}
}
