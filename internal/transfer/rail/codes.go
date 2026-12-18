package rail

import "strings"

// codes is the mapping table the stage requires: reviewed against the
// operator's specification and versioned here. An unmapped code is Unknown —
// misreading a success as a failure costs money; misreading a failure as
// unknown costs a query.
var codes = map[string]Status{
	// NIP success family
	"00": Applied, // approved or completed successfully
	// Not final. To confirm against the NIP specification: read as "request
	// in progress". Completing on it could pay out a transfer that then fails.
	"09": Unknown,
	// NIP refusal family
	"07": Rejected, // do not honour
	"12": Rejected, // invalid transaction
	"13": Rejected, // invalid amount
	"14": Rejected, // invalid account number
	"51": Rejected, // insufficient funds at the destination
	"52": Rejected, // no such account
	// To confirm against the NIP specification: read as "response received too
	// late". The switch may have applied it, so refunding on it could pay twice.
	"68": Unknown,
	"91": Rejected, // issuer inoperative
	"94": Rejected, // duplicate transaction (a probable duplicate: see below)
	// The switch did not answer in time.
	"96": Unknown, // system malfunction
	"99": Unknown, // timeout
}

// Code maps a rail response code to a status. An unknown code is Unknown.
func Code(code string) Status {
	status, ok := codes[strings.TrimSpace(code)]
	if !ok {
		return Unknown
	}
	return status
}

// IsProbableDuplicate reports whether a rejection actually means "we may have
// already applied this": the platform sends those to enquiry, never to failure.
func IsProbableDuplicate(code string) bool {
	return strings.TrimSpace(code) == "94"
}
