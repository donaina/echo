// Package contract holds the tests that keep what crosses a service boundary
// in step with what the documentation says it is. They are fast and need no
// infrastructure: a contract is a document, and a document can be checked.
package contract

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/donaina/echo/internal/platform/events"
	"github.com/donaina/echo/internal/webhook"
)

const docsDir = "../../docs/reference"

// TestEmittedEventTypesAreCatalogued asserts every event the code emits is in
// the events document. A type that exists only in code is a consumer's
// surprise waiting to happen.
func TestEmittedEventTypesAreCatalogued(t *testing.T) {
	// The transfer service's terminal events, as written by its saga.
	emitted := []string{"transfer.completed", "transfer.failed"}

	doc, err := os.ReadFile(filepath.Join(docsDir, "events.md"))
	if err != nil {
		t.Fatalf("read events doc: %v", err)
	}
	for _, typ := range emitted {
		if !strings.Contains(string(doc), "`"+typ+"`") {
			t.Errorf("%s is emitted but not catalogued in events.md", typ)
		}
	}
}

// TestWebhookCatalogueIsASubsetOfTheCatalogue asserts a partner can only
// subscribe to events the platform documents.
func TestWebhookCatalogueIsASubsetOfTheCatalogue(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join(docsDir, "events.md"))
	if err != nil {
		t.Fatalf("read events doc: %v", err)
	}
	for _, typ := range webhook.Catalogued() {
		if !strings.Contains(string(doc), "`"+typ+"`") {
			t.Errorf("webhook catalogue offers %s, which events.md does not document", typ)
		}
	}
}

// TestEnvelopeMatchesItsSchema builds a real envelope and checks it against
// the checked-in schema: required fields present, types right, constants
// exact. It is the producer-side half of the contract.
func TestEnvelopeMatchesItsSchema(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "api", "schemas", "events", "transfer.completed.v1.json")
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	var schema struct {
		Required   []string       `json:"required"`
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("decode schema: %v", err)
	}

	env, err := events.New(events.Fact{
		Type: "transfer.completed", TenantID: "t_main", CorrelationID: "corr-1",
		CausationID: "01J-transfer", PartitionKey: "acct-1",
		Data: map[string]any{
			"transfer_id": "01J-transfer", "user_id": "01J-user",
			"from_account": "acct-1", "destination": "0123456789",
			"amount_minor": 250, "currency": "NGN",
		},
	})
	if err != nil {
		t.Fatalf("events.New: %v", err)
	}
	payload, _, err := env.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(payload, &doc); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	for _, field := range schema.Required {
		if _, ok := doc[field]; !ok {
			t.Errorf("envelope is missing required field %q", field)
		}
	}
	if doc["type"] != "transfer.completed" || doc["schema_ref"] != "payments.transfer.completed.v1" {
		t.Errorf("type/schema_ref = %v / %v", doc["type"], doc["schema_ref"])
	}

	data, ok := doc["data"].(map[string]any)
	if !ok {
		t.Fatal("data is not an object")
	}
	if _, ok := data["amount_minor"].(float64); !ok {
		t.Errorf("amount_minor is not a JSON number: %T", data["amount_minor"])
	}
	currency, _ := data["currency"].(string)
	if len(currency) != 3 || strings.ToUpper(currency) != currency {
		t.Errorf("currency %q is not an ISO 4217 code", currency)
	}
	for _, field := range []string{"transfer_id", "user_id", "from_account", "destination"} {
		if _, ok := data[field]; !ok {
			t.Errorf("data is missing %q, which the schema requires", field)
		}
	}
}
