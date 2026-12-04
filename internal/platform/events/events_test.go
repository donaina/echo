package events

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestNewAndMarshalRoundTrip(t *testing.T) {
	env, err := New(Fact{
		Type: "transfer.completed", TenantID: "t_main", CorrelationID: "corr-1",
		CausationID: "01J-transfer", PartitionKey: "acct-1",
		OccurredAt: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC),
		Data:       map[string]any{"amount_minor": 250},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if env.SchemaRef != "payments.transfer.completed.v1" {
		t.Fatalf("schema_ref = %q", env.SchemaRef)
	}
	if len(env.EventID) != 26 {
		t.Fatalf("event id %q is not a ULID", env.EventID)
	}

	payload, headers, err := env.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var parsed map[string]string
	if err := json.Unmarshal(headers, &parsed); err != nil {
		t.Fatalf("headers: %v", err)
	}
	if parsed["event_id"] != env.EventID || parsed["schema_ref"] != env.SchemaRef {
		t.Fatalf("headers = %v", parsed)
	}

	back, err := Parse(payload)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if back.EventID != env.EventID || back.Type != env.Type || back.TenantID != "t_main" {
		t.Fatalf("parsed = %+v", back)
	}
}

func TestNewRequiresTheSpine(t *testing.T) {
	if _, err := New(Fact{Type: "transfer.completed", TenantID: "t_main"}); err == nil {
		t.Fatal("missing correlation accepted")
	}
	if _, err := New(Fact{TenantID: "t_main", CorrelationID: "c"}); err == nil {
		t.Fatal("missing type accepted")
	}
}

func TestParseRefusesUnknownFields(t *testing.T) {
	_, err := Parse([]byte(`{"event_id":"x","type":"t","schema_ref":"s","surprise":1}`))
	if err == nil {
		t.Fatal("an unknown field was accepted")
	}
	if !strings.Contains(err.Error(), "decode") {
		t.Fatalf("error = %v", err)
	}
}

func TestSubjects(t *testing.T) {
	if got := Subject("transfer.completed"); got != "payments.transfer.completed" {
		t.Fatalf("Subject = %q", got)
	}
	if got := Domain("transfer.completed"); got != "transfer" {
		t.Fatalf("Domain = %q", got)
	}
	if got := Domain("wallet"); got != "wallet" {
		t.Fatalf("Domain with no dot = %q", got)
	}
}
