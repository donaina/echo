//go:build integration

package recon_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
	"github.com/donaina/echo/internal/recon"
)

// failHistory makes every write of a break's history fail until restored.
func failHistory(t *testing.T, pool *pgxpool.Pool) (restore func()) {
	t.Helper()
	exec := func(sql string) {
		if _, err := pool.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`CREATE OR REPLACE FUNCTION refuse_history() RETURNS trigger LANGUAGE plpgsql AS
	      $$ BEGIN RAISE EXCEPTION 'history is unavailable'; END $$`)
	exec(`CREATE TRIGGER refuse_history BEFORE INSERT ON break_events
	      FOR EACH ROW EXECUTE FUNCTION refuse_history()`)
	return func() { exec(`DROP TRIGGER refuse_history ON break_events`) }
}

func openOne(t *testing.T, svc *recon.Service, store *recon.Store) recon.Break {
	t.Helper()
	ctx := context.Background()
	if _, err := svc.Run(ctx, recon.RunOptions{BusinessDate: day, Currency: "NGN"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	breaks, err := store.Breaks(ctx, "open", "", 10)
	if err != nil || len(breaks) != 1 {
		t.Fatalf("open breaks = %d, %v; want 1", len(breaks), err)
	}
	return breaks[0]
}

// TestABreakNeverChangesWithoutItsHistory: a break that moves while its history
// row is lost has no record of who moved it, and nothing ever writes it later.
func TestABreakNeverChangesWithoutItsHistory(t *testing.T) {
	svc, store, pool := setup(t, []recon.Payment{posting("ECHO-2", 2_000)}, nil)
	ctx := context.Background()
	evidence := map[string]any{"core_reference": "core-ECHO-2"}

	restore := failHistory(t, pool)
	if _, err := svc.Run(ctx, recon.RunOptions{BusinessDate: day, Currency: "NGN"}); err == nil {
		t.Fatal("a run that could not record its break succeeded")
	}
	if breaks, err := store.Breaks(ctx, "", "", 10); err != nil || len(breaks) != 0 {
		t.Fatalf("breaks without a history = %d, %v; want 0", len(breaks), err)
	}
	restore()

	b := openOne(t, svc, store)
	restore = failHistory(t, pool)
	if _, err := svc.Assign(ctx, b.ID, "operator-1", "ops-alice"); err == nil {
		t.Fatal("Assign succeeded without its history")
	}
	if got, _ := store.Break(ctx, b.ID); got.Status != "open" || got.AssignedTo != nil {
		t.Fatalf("after a failed assign the break is %s, assigned to %v", got.Status, got.AssignedTo)
	}
	if _, err := svc.Resolve(ctx, b.ID, "operator-1", "booked", evidence); err == nil {
		t.Fatal("Resolve succeeded without its history")
	}
	if got, _ := store.Break(ctx, b.ID); got.Status != "open" || got.ResolvedAt != nil {
		t.Fatalf("after a failed resolve the break is %s", got.Status)
	}
	restore()

	// The operator tries again, and it works.
	if _, err := svc.Assign(ctx, b.ID, "operator-1", "ops-alice"); err != nil {
		t.Fatalf("Assign again: %v", err)
	}
	if _, err := svc.Resolve(ctx, b.ID, "operator-1", "booked", evidence); err != nil {
		t.Fatalf("Resolve again: %v", err)
	}
}

// TestHistoryFollowsOnFromItself: when two operators act at once, each row
// starts from the status the row before it left.
func TestHistoryFollowsOnFromItself(t *testing.T) {
	svc, store, pool := setup(t, []recon.Payment{posting("ECHO-2", 2_000)}, nil)
	ctx := context.Background()

	for range 15 {
		b := openOne(t, svc, store)
		var wg sync.WaitGroup
		errs := make([]error, 3)
		for i, act := range []func() error{
			func() error { _, err := svc.Assign(ctx, b.ID, "operator-1", "ops-alice"); return err },
			func() error {
				_, err := svc.Resolve(ctx, b.ID, "operator-2", "booked", map[string]any{"ref": "x"})
				return err
			},
			func() error { return svc.Note(ctx, b.ID, "operator-3", "asked the core's team") },
		} {
			wg.Go(func() { errs[i] = act() })
		}
		wg.Wait()
		var e *apperr.Error
		if errs[0] != nil && (!errors.As(errs[0], &e) || e.Code != apperr.BreakInvalidTransition) {
			t.Fatalf("Assign: %v", errs[0])
		}
		if errs[1] != nil || errs[2] != nil {
			t.Fatalf("Resolve: %v; Note: %v", errs[1], errs[2])
		}

		rows, _ := pool.Query(ctx,
			`SELECT ARRAY[from_status, to_status] FROM break_events WHERE break_id = $1 ORDER BY at, id`, b.ID)
		history, err := pgx.CollectRows(rows, pgx.RowTo[[]string])
		if err != nil {
			t.Fatal(err)
		}
		status := ""
		for _, row := range history {
			if row[0] != status {
				t.Fatalf("history %q: a row starts from %q, but the break was %q", history, row[0], status)
			}
			status = row[1]
		}
		if status != "resolved" {
			t.Fatalf("history %q does not end resolved", history)
		}
	}
}

// TestBreakErrorsSayWhatWentWrong: a refusal names itself, and a fault of ours
// is never blamed on the request or shown to the caller.
func TestBreakErrorsSayWhatWentWrong(t *testing.T) {
	svc, store, pool := setup(t, []recon.Payment{posting("ECHO-2", 2_000)}, nil)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer := caller.NewSigner("gateway", priv, time.Minute)
	srv := httptest.NewServer(recon.NewHandler(svc, caller.NewVerifier(map[string]ed25519.PublicKey{"gateway": pub})))
	t.Cleanup(srv.Close)
	b := openOne(t, svc, store)

	call := func(method, path, body string, status int, code apperr.Code) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if err := signer.SetHeaders(req, caller.Identity{Subject: "operator-1", Scopes: []string{"recon:read", "recon:resolve"}}); err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var problem struct{ Code apperr.Code }
		_ = json.Unmarshal(raw, &problem)
		if resp.StatusCode != status || problem.Code != code {
			t.Errorf("%s = %d %s, want %d %q", path, resp.StatusCode, raw, status, code)
		}
		if strings.Contains(string(raw), "history is unavailable") {
			t.Errorf("%s shows the database's error: %s", path, raw)
		}
	}
	expect := func(id, action, body string, status int, code apperr.Code) {
		t.Helper()
		call(http.MethodPost, "/recon/breaks/"+id+"/"+action, body, status, code)
	}
	const assign, resolve = `{"assignee":"ops-alice"}`, `{"note":"booked","evidence":{"ref":"x"}}`

	call(http.MethodGet, "/recon/runs/nobody", "", 404, apperr.NotFound)
	call(http.MethodGet, "/recon/breaks/nobody", "", 404, apperr.BreakNotFound)
	expect("nobody", "assign", assign, 404, apperr.BreakNotFound)
	expect("nobody", "resolve", resolve, 404, apperr.BreakNotFound)
	expect("nobody", "note", `{"note":"x"}`, 404, apperr.BreakNotFound)
	expect(b.ID, "assign", `{}`, apperr.ValidationFailed.Status(), apperr.ValidationFailed)
	expect(b.ID, "resolve", `{"note":"booked"}`, apperr.ValidationFailed.Status(), apperr.ValidationFailed)

	restore := failHistory(t, pool)
	expect(b.ID, "assign", assign, 500, apperr.InternalError)
	expect(b.ID, "resolve", resolve, 500, apperr.InternalError)
	restore()

	expect(b.ID, "resolve", resolve, 200, "")
	expect(b.ID, "resolve", resolve, 409, apperr.BreakInvalidTransition)
	expect(b.ID, "assign", assign, 409, apperr.BreakInvalidTransition)
}
