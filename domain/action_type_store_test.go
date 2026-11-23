package domain

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func storeTestType() ActionType {
	return ActionType{
		ID: "expedite_order", Version: 1,
		IntendedOutcome: "the order ships by its promised date",
		Operations: []ActionOperation{{Name: "sale.order.write",
			ParameterSchema: json.RawMessage(`{"type":"object","properties":{"commitment_date":{"type":"string"}}}`)}},
		AffectedKinds:         []string{"order"},
		CostModel:             ActionCostModel{Basis: "fixed", Amount: 40, Currency: "EUR"},
		RequiredPermissions:   []string{"sales.order.edit"},
		ExpectedTransitions:   []ActionTransition{{Kind: "order", Property: "commitment_date", To: "requested"}},
		Cancellation:          "before dispatch: withdraw",
		RiskClass:             "moderate",
		HazardClass:           "none",
		ConfirmationPredicate: "order.commitment_date_matches",
		ConfirmationDeadline:  2 * time.Hour,
		ApprovalExpiry:        72 * time.Hour,
		EscalationWaits:       ActionEscalationWaits{Approver: 24 * time.Hour, Supervisor: 24 * time.Hour},
		Compensation:          "restore_commitment_date",
	}
}

// ENG-2609: the key the executor loads by splits back into id and version.
func TestParseActionTypeKey(t *testing.T) {
	id, v, err := ParseActionTypeKey("expedite_order@3")
	if err != nil || id != "expedite_order" || v != 3 {
		t.Fatalf("ParseActionTypeKey = %q %d %v", id, v, err)
	}
	if k := storeTestType().Key(); k != "expedite_order@1" {
		t.Fatalf("key = %q", k)
	}
	for _, bad := range []string{"", "expedite", "@1", "expedite@", "expedite@0", "expedite@-1", "expedite@x"} {
		if _, _, err := ParseActionTypeKey(bad); !errors.Is(err, ErrActionTypeInvalid) {
			t.Errorf("ParseActionTypeKey(%q) = %v, want ErrActionTypeInvalid", bad, err)
		}
	}
}

// ENG-2609: whitespace in a parameter schema is not a different body; any
// other change is.
func TestActionTypeBodyHash(t *testing.T) {
	a := storeTestType()
	spaced := storeTestType()
	spaced.Operations[0].ParameterSchema = json.RawMessage("{ \"type\": \"object\",\n \"properties\": {\"commitment_date\": {\"type\": \"string\"}} }")
	ha, err := a.BodyHash()
	if err != nil {
		t.Fatal(err)
	}
	if hs, _ := spaced.BodyHash(); hs != ha {
		t.Fatalf("a re-spaced schema hashes differently: %s vs %s", hs, ha)
	}
	changed := storeTestType()
	changed.RiskClass = "high"
	if hc, _ := changed.BodyHash(); hc == ha {
		t.Fatal("a changed risk class hashes the same")
	}
	bad := storeTestType()
	bad.Operations[0].ParameterSchema = json.RawMessage(`{not json`)
	if _, err := bad.BodyHash(); !errors.Is(err, ErrActionTypeInvalid) {
		t.Fatalf("an invalid schema: %v", err)
	}
	// The canonical body round-trips to the same hash.
	b, _ := a.CanonicalJSON()
	var back ActionType
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if hb, _ := back.BodyHash(); hb != ha {
		t.Fatal("the canonical body does not round-trip to the same hash")
	}
}
