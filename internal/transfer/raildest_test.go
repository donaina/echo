package transfer

import (
	"testing"

	"github.com/donaina/echo/internal/transfer/rail"
)

// TestMapStatusTrustsTheCodeTable: the switch's code decides, through the
// table. A status the code does not back is unknown, never a refusal: a
// refusal is refunded, and a wrong one pays the customer twice.
func TestMapStatusTrustsTheCodeTable(t *testing.T) {
	cases := []struct {
		name   string
		result rail.Result
		want   CreditStatus
	}{
		{"applied with a reference", rail.Result{Status: rail.Applied, RailRef: "nip-1"}, Applied},
		{"applied and coded 00", rail.Result{Status: rail.Applied, Code: "00"}, Applied},
		{"refused and coded 51", rail.Result{Status: rail.Rejected, Code: "51"}, Rejected},
		{"refused with a padded code", rail.Result{Status: rail.Rejected, Code: " 52 "}, Rejected},
		{"duplicate", rail.Result{Status: rail.Rejected, Code: "94"}, Unknown},
		{"refused with an unmapped code", rail.Result{Status: rail.Rejected, Code: "ZZ"}, Unknown},
		{"refused with no code", rail.Result{Status: rail.Rejected}, Unknown},
		{"refused but coded success", rail.Result{Status: rail.Rejected, Code: "00"}, Unknown},
		{"applied with an unmapped code", rail.Result{Status: rail.Applied, Code: "ZZ"}, Unknown},
		{"applied but coded a refusal", rail.Result{Status: rail.Applied, Code: "51"}, Unknown},
		{"timed out", rail.Result{Status: rail.Unknown, Code: "99"}, Unknown},
		{"applied but coded in progress", rail.Result{Status: rail.Applied, Code: "09"}, Unknown},
		{"refused as a late response", rail.Result{Status: rail.Rejected, Code: "68"}, Unknown},
		{"unknown and coded in progress", rail.Result{Status: rail.Unknown, Code: "09"}, Unknown},
		{"unknown but coded success", rail.Result{Status: rail.Unknown, Code: "00"}, Unknown},
	}
	for _, c := range cases {
		if got := mapStatus(c.result); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
