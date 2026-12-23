package rail

import (
	"context"
	"path/filepath"
	"testing"
)

func TestCodeMappingNeverGuessesSuccess(t *testing.T) {
	cases := map[string]Status{
		"00": Applied,
		"09": Unknown, // in progress: not yet final
		"68": Unknown, // late response: it may have applied
		"51": Rejected,
		"52": Rejected,
		"94": Rejected, // duplicate: rejected here, probable-duplicate upstream
		"96": Unknown,
		"99": Unknown,
		"ZZ": Unknown, // unmapped is unknown, never rejected
		"":   Unknown,
	}
	for code, want := range cases {
		if got := Code(code); got != want {
			t.Errorf("Code(%q) = %v, want %v", code, got, want)
		}
	}
	if !IsProbableDuplicate("94") || IsProbableDuplicate("51") {
		t.Fatal("probable-duplicate classification is wrong")
	}
}

func TestSimulatorAppliesThenAnswers(t *testing.T) {
	sim := NewSimulator()
	ctx := context.Background()

	res, err := sim.Transfer(ctx, Request{InstructionID: "i-1", AmountMinor: 100})
	if err != nil || res.Status != Applied {
		t.Fatalf("Transfer = %+v, %v", res, err)
	}
	query, err := sim.StatusQuery(ctx, "s", "i-1")
	if err != nil || query.Status != Applied {
		t.Fatalf("StatusQuery = %+v, %v", query, err)
	}
	// A second Transfer for the same instruction is not a second movement.
	again, _ := sim.Transfer(ctx, Request{InstructionID: "i-1", AmountMinor: 100})
	if again.Status != Applied {
		t.Fatalf("second transfer = %+v", again)
	}
}

func TestSimulatorHangsThenApplied(t *testing.T) {
	sim := NewSimulator()
	ctx := context.Background()
	sim.Script("i-2", Unknown)

	res, _ := sim.Transfer(ctx, Request{InstructionID: "i-2"})
	if res.Status != Unknown {
		t.Fatalf("scripted result = %+v", res)
	}
	// The hang did not apply it, and enquiry says so rather than guessing.
	query, _ := sim.StatusQuery(ctx, "s", "i-2")
	if query.Status != Unknown {
		t.Fatalf("status after a hang = %+v", query)
	}

	// A fail-after-apply: the switch applied it, then timed out. Enquiry knows.
	sim.Script("i-3", Applied)
	_, _ = sim.Transfer(ctx, Request{InstructionID: "i-3"})
	sim.Script("i-3", Unknown) // the *next* call, had the platform retried, hangs
	query, _ = sim.StatusQuery(ctx, "s", "i-3")
	if query.Status != Applied {
		t.Fatalf("status after apply-then-hang = %+v", query)
	}
}

func TestNameEnquiryRefusesUnknownAccounts(t *testing.T) {
	sim := NewSimulator()
	if _, err := sim.NameEnquiry(context.Background(), "0123456789", "000"); err != nil {
		t.Fatalf("enquiry for a valid account: %v", err)
	}
	if _, err := sim.NameEnquiry(context.Background(), "0000000000", "000"); err == nil {
		t.Fatal("enquiry for an unknown account succeeded")
	}
}

// TestSimulatorRemembersAcrossARestart: what the switch did survives the crash
// of the service it is simulated in, and the account number picks the outcome.
func TestSimulatorRemembersAcrossARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "switch")
	ctx := context.Background()
	open := func() *Simulator {
		sim, err := OpenSimulator(path)
		if err != nil {
			t.Fatal(err)
		}
		return sim
	}
	sim := open()
	for _, c := range []struct {
		id, account  string
		answer, then Status
	}{
		{"paid", "0123456789", Applied, Applied},
		{"refused", "012345" + EndsRefused, Rejected, Rejected},
		{"lost", "012345" + EndsLostAnswer, Unknown, Applied},
		{"unexplained", "012345" + EndsUnexplained, Unknown, Unknown},
	} {
		got, err := sim.Transfer(ctx, Request{InstructionID: c.id, DestinationAccount: c.account})
		if err != nil || got.Status != c.answer {
			t.Errorf("%s: transfer = %v, %v; want %v", c.id, got.Status, err, c.answer)
		}
		for name, s := range map[string]*Simulator{"same": sim, "restarted": open()} {
			if q, err := s.StatusQuery(ctx, "", c.id); err != nil || q.Status != c.then {
				t.Errorf("%s: %s simulator says %v, %v; want %v", c.id, name, q.Status, err, c.then)
			}
		}
	}
	if q, _ := open().StatusQuery(ctx, "", "never sent"); q.Status != Unknown {
		t.Errorf("an instruction it never got = %v, want unknown", q.Status)
	}
}
