package rail

import (
	"context"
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
